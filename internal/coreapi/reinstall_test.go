package coreapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestReinstallSelectsNodeImageAndProtectsRootSnapshots(t *testing.T) {
	byName := `{"image_source_name":"` + testLocalImage + `"}`
	byID := `{"image_id":"` + testImage.String() + `"}`
	for _, tc := range []struct {
		name, body, code string
		local, catalog   bool
	}{
		{"snapshots block replacement", byName, "root_snapshots_exist", false, false},
		{"missing on node", byName, "image_not_found_or_not_ready", false, false},
		{"named image", byName, "", true, false},
		{"local UUID", byID, "", true, false},
		{"catalog UUID", byID, "", false, true},
		{"too large", byID, "image_not_found_or_too_large", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []sqlStep{
				{contains: "set_config", affected: 1},
				{contains: "INSERT INTO kvmcloud_core.idempotency_keys", affected: 1},
				{query: true, contains: "FOR UPDATE", rows: [][]driver.Value{{"stopped", testCoreNode.String(), int64(40)}}},
				{query: true, contains: "d.backend_ref = d.id::text AND d.state <> $5 AND s.state <> $6"},
			}
			status := http.StatusNotFound
			if tc.code == "root_snapshots_exist" {
				status = http.StatusConflict
				steps[3].rows = [][]driver.Value{{testTask.String()}}
			} else {
				local := sqlStep{query: true, contains: "i.size_bytes IS NOT NULL AND i.storage_ref IS NOT NULL",
					check: func(args []driver.NamedValue) {
						if len(args) != 4 || args[0].Value != testCoreNode.String() || args[1].Value != "available" ||
							args[2].Value != testTenant.String() {
							t.Errorf("wrong image scope: %v", args)
						}
					}}
				if tc.local {
					local.rows = [][]driver.Value{{testImage.String(), testLocalImage}}
				}
				steps = append(steps, local)
				if !tc.local && tc.body == byID {
					catalog := sqlStep{query: true, contains: "min_disk_gib <= $4", check: func(args []driver.NamedValue) {
						if args[3].Value != int64(40) {
							t.Errorf("wrong disk size: %v", args)
						}
					}}
					if tc.catalog {
						catalog.rows = [][]driver.Value{{testImage.String()}}
					}
					steps = append(steps, catalog)
				}
			}
			if tc.code == "" {
				status = http.StatusAccepted
				steps = append(steps,
					sqlStep{contains: "SET desired_version = desired_version + 1 WHERE", affected: 1},
					sqlStep{contains: "INSERT INTO kvmcloud_core.tasks", affected: 1},
					sqlStep{contains: "INSERT INTO kvmcloud_core.outbox_events", affected: 1, check: func(args []driver.NamedValue) {
						var cmd reinstallCommand
						if err := json.Unmarshal([]byte(args[5].Value.(string)), &cmd); err != nil || cmd.VMID != testVM {
							t.Fatalf("invalid reinstall command: %+v, %v", cmd, err)
						}
						if tc.local && (cmd.LocalImageID != testImage.String() || cmd.ImageSourceName != testLocalImage || cmd.ImageID != "") {
							t.Errorf("local image not pinned: %+v", cmd)
						}
						if tc.catalog && (cmd.ImageID != testImage.String() || cmd.LocalImageID != "" || cmd.ImageSourceName != "") {
							t.Errorf("wrong catalog image: %+v", cmd)
						}
					}},
					sqlStep{contains: "INSERT INTO kvmcloud_core.audit_logs", affected: 1},
					sqlStep{contains: "UPDATE kvmcloud_core.idempotency_keys", affected: 1})
			}
			a, script, _ := testAPI(t, steps, "vms:write")
			w := requestAPI(a, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/reinstall", tc.body, "reinstall-target-001")
			if w.Code != status || !strings.Contains(w.Body.String(), tc.code) || (script.commits == 1) != (tc.code == "") {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestReinstallPinnedImageNeverFallsBackByName(t *testing.T) {
	pool := "images/" + testImage.String() + ".qcow2"
	payload, _ := json.Marshal(reinstallCommand{VMID: testVM, LocalImageID: testImage.String(), ImageSourceName: testLocalImage})
	for _, available := range []bool{true, false} {
		step := sqlStep{query: true, contains: "WHERE id = $1 AND name = $2 AND node_id = $3 AND pull_state = $4",
			check: func(args []driver.NamedValue) {
				if len(args) != 5 || args[0].Value != testImage.String() || args[1].Value != testLocalImage ||
					args[2].Value != testCoreNode.String() || args[3].Value != "available" || args[4].Value != testTenant.String() {
					t.Errorf("invalid artifact lookup: %v", args)
				}
			}}
		if available {
			step.rows = [][]driver.Value{{pool, "linux"}}
		}
		a, _, _ := testAPI(t, []sqlStep{step})
		tx, err := a.commandDB().Begin()
		if err != nil {
			t.Fatal(err)
		}
		out, err := a.enrichReinstallPayload(context.Background(), tx, payload,
			sql.NullInt64{Valid: true, Int64: 40}, testTenant.String(), testCoreNode)
		tx.Rollback()
		var cmd struct {
			Image *imageRef `json:"image"`
			Disk  int64     `json:"root_disk_gib"`
		}
		if err != nil || json.Unmarshal(out, &cmd) != nil || available != (cmd.Image != nil) {
			t.Fatalf("unexpected payload %s: %v", out, err)
		}
		if available && (cmd.Disk != 40 || cmd.Image.PoolRef != pool || cmd.Image.URL != "") {
			t.Fatalf("wrong node artifact: %s", out)
		}
	}
}

func TestReinstallReportOnlyWritesInstalledImageOnSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, source, state string
		ok, reject          bool
	}{
		{"local", testLocalImage, "stopped", true, false},
		{"catalog", "", "stopped", true, false},
		{"failed", testLocalImage, "", false, false},
		{"unexpected state", testLocalImage, "running", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, _ := json.Marshal(reinstallCommand{VMID: testVM, ImageID: testImage.String(), ImageSourceName: tc.source})
			steps := []sqlStep{
				{contains: "UPDATE kvmcloud_core.outbox_events", affected: 1},
				{contains: "set_config('app.node_id'"},
				{query: true, contains: "FROM kvmcloud_core.tasks", rows: [][]driver.Value{{"vm.reinstall", testVM.String(), testTenant.String()}}},
				{contains: "set_config('app.tenant_id'"},
				{query: true, contains: "SELECT payload FROM kvmcloud_core.outbox_events", rows: [][]driver.Value{{payload}}},
				{contains: "UPDATE kvmcloud_core.tasks", affected: 1},
			}
			if tc.ok && !tc.reject {
				steps = append(steps, sqlStep{contains: "observed_version = desired_version", affected: 1,
					check: func(args []driver.NamedValue) {
						var wantID any
						if tc.source == "" {
							wantID = testImage.String()
						}
						if len(args) != 6 || args[0].Value != wantID || args[1].Value != nullableText(tc.source) ||
							args[2].Value != testVM.String() || args[3].Value != testCoreNode.String() ||
							args[4].Value != "stopped" || args[5].Value != testTenant.String() {
							t.Errorf("incorrect installed image: %v", args)
						}
					}})
			}
			a, script, _ := testAPI(t, steps)
			err := a.AgentCommandReport(context.Background(), testCoreNode, testEvent, testTask, tc.ok, false, "", tc.state)
			if (err != nil) != tc.reject || (script.commits == 1) == tc.reject {
				t.Fatalf("unexpected acknowledgement: %v, %d commits", err, script.commits)
			}
		})
	}
}
