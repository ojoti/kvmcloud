package coreapi

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestSnapshotEnrichmentResolvesOnlyManagedRootVolumes(t *testing.T) {
	const volume = "452c258f-55f5-44dd-a83d-238015aa1a19"
	const snapshot = "1d88f518-bd08-427f-95ae-16ba358f6deb"
	for _, tc := range []struct{ role, ref, wantVM string }{
		{"root", volume, testVM.String()},
		{"data", "/pool/data.qcow2", ""},
	} {
		t.Run(tc.role, func(t *testing.T) {
			a, _, _ := testAPI(t, []sqlStep{{
				query: true, contains: "WHERE id = $1 AND node_id = $2 AND tenant_id = $3",
				rows: [][]driver.Value{{"qcow2", tc.ref, tc.role, testVM.String()}},
				check: func(args []driver.NamedValue) {
					if args[0].Value != volume || args[1].Value != testCoreNode.String() || args[2].Value != testTenant.String() {
						t.Errorf("unexpected volume lookup: %v", args)
					}
				},
			}})
			tx, err := a.commandDB().Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			payload := []byte(`{"volume_id":"` + volume + `","snapshot_id":"` + snapshot + `","action":"delete"}`)
			out, err := a.enrichCommandPayload(context.Background(), tx, "volume.snapshot",
				testTenant.String(), testCoreNode, uuid.Nil, payload)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]string
			if err = json.Unmarshal(out, &fields); err != nil || fields["root_vm_id"] != tc.wantVM ||
				fields["volume_ref"] != tc.ref || fields["snapshot_name"] != snapshot || fields["action"] != "delete" {
				t.Fatalf("unexpected snapshot command: %s, %v", out, err)
			}
		})
	}
}

func TestSnapshotReportOnlyUpdatesCommandTarget(t *testing.T) {
	const volume = "452c258f-55f5-44dd-a83d-238015aa1a19"
	const snapshot = "1d88f518-bd08-427f-95ae-16ba358f6deb"
	for _, tc := range []struct {
		name, action, from, to string
		ok, stale              bool
	}{
		{"created", "", "creating", "available", true, false},
		{"deleted", "delete", "deleting", "deleted", true, false},
		{"create failed", "", "creating", "error", false, false},
		{"delete failed", "delete", "deleting", "error", false, false},
		{"stale create", "", "creating", "available", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]string{"volume_id": volume, "snapshot_id": snapshot, "action": tc.action})
			if err != nil {
				t.Fatal(err)
			}
			affected := int64(1)
			if tc.stale {
				affected = 0
			}
			a, script, _ := testAPI(t, []sqlStep{
				{contains: "UPDATE kvmcloud_core.outbox_events", affected: 1},
				{contains: "set_config('app.node_id'"},
				{query: true, contains: "FROM kvmcloud_core.tasks", rows: [][]driver.Value{{"volume.snapshot", "", testTenant.String()}}},
				{contains: "set_config('app.tenant_id'"},
				{query: true, contains: "SELECT payload FROM kvmcloud_core.outbox_events", rows: [][]driver.Value{{payload}}},
				{contains: "UPDATE kvmcloud_core.tasks", affected: 1},
				{contains: "UPDATE kvmcloud_core.volume_snapshots SET state = $1 WHERE id = $2 AND state = $3 AND tenant_id = $4 AND volume_id = $5",
					affected: affected, check: func(args []driver.NamedValue) {
						if len(args) != 5 || args[0].Value != tc.to || args[1].Value != snapshot || args[2].Value != tc.from ||
							args[3].Value != testTenant.String() || args[4].Value != volume {
							t.Errorf("unexpected snapshot transition: %v", args)
						}
					}},
			})
			err = a.AgentCommandReport(context.Background(), testCoreNode, testEvent, testTask, tc.ok, false, "", "")
			if tc.stale {
				if err == nil || script.aborts != 1 || script.commits != 0 {
					t.Fatalf("stale report must roll back: %v %+v", err, script)
				}
			} else if err != nil || script.commits != 1 {
				t.Fatalf("report failed: %v %+v", err, script)
			}
		})
	}
}

func snapshotQuotaSteps(volumeCount, tenantCount int64) []sqlStep {
	return []sqlStep{
		{contains: "set_config", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.idempotency_keys", affected: 1},
		{query: true, contains: "FOR NO KEY UPDATE", rows: [][]driver.Value{{testTenant.String()}}},
		{query: true, contains: "FOR UPDATE OF m"},
		{query: true, contains: "FROM kvmcloud_core.volumes", rows: [][]driver.Value{{"node-01", "qcow2", "available", nil}}},
		{query: true, contains: "COUNT(*) FILTER", rows: [][]driver.Value{{volumeCount, tenantCount}}},
	}
}

func TestManagedSnapshotsRequireStoppedVMAndBlockVMTasks(t *testing.T) {
	const volume = "452c258f-55f5-44dd-a83d-238015aa1a19"
	const snapshot = "1d88f518-bd08-427f-95ae-16ba358f6deb"
	for _, tc := range []struct {
		name, method string
		stopped      bool
	}{
		{"create stopped", http.MethodPost, true},
		{"create running", http.MethodPost, false},
		{"delete stopped", http.MethodDelete, true},
		{"delete running", http.MethodDelete, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, body := "/api/v1/volumes/"+volume+"/snapshots", `{"name":"before"}`
			steps := snapshotQuotaSteps(0, 0)[:3]
			if tc.method == http.MethodDelete {
				path, body = "/api/v1/snapshots/"+snapshot, ""
				steps[2] = sqlStep{query: true, contains: "SELECT state, volume_id FROM kvmcloud_core.volume_snapshots", rows: [][]driver.Value{{"available", volume}}}
			}
			lockVM := sqlStep{query: true, contains: "FOR UPDATE OF m", check: func(args []driver.NamedValue) {
				if len(args) != 3 || args[0].Value != volume || args[1].Value != testTenant.String() || args[2].Value != "stopped" {
					t.Errorf("incorrect VM lock: %v", args)
				}
			}}
			if tc.stopped {
				lockVM.rows = [][]driver.Value{{testVM.String(), testCoreNode.String()}}
			}
			steps = append(steps, lockVM, sqlStep{query: true, contains: "FOR UPDATE",
				rows: [][]driver.Value{{testCoreNode.String(), "qcow2", "available", testVM.String()}}})
			if tc.stopped {
				if tc.method == http.MethodPost {
					steps = append(steps, snapshotQuotaSteps(0, 0)[5],
						sqlStep{contains: "INSERT INTO kvmcloud_core.volume_snapshots", affected: 1})
				} else {
					steps = append(steps, sqlStep{contains: "UPDATE kvmcloud_core.volume_snapshots", affected: 1})
				}
				steps = append(steps, sqlStep{contains: "INSERT INTO kvmcloud_core.tasks", affected: 1, check: func(args []driver.NamedValue) {
					if len(args) != 6 || args[2].Value != volume || args[5].Value != testVM.String() {
						t.Errorf("snapshot task must hold both resources: %v", args)
					}
				}}, sqlStep{contains: "INSERT INTO kvmcloud_core.outbox_events", affected: 1},
					sqlStep{contains: "INSERT INTO kvmcloud_core.audit_logs", affected: 1},
					sqlStep{contains: "UPDATE kvmcloud_core.idempotency_keys", affected: 1})
			}
			a, script, _ := testAPI(t, steps, "volumes:write")
			w := requestAPI(a, tc.method, path, body, "root-snapshot-guard-001")
			if tc.stopped {
				if w.Code != http.StatusAccepted || script.commits != 1 {
					t.Fatalf("expected accepted task: %d %s", w.Code, w.Body.String())
				}
			} else if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "vm_not_stopped") || script.aborts != 1 {
				t.Fatalf("running VM should reject before enqueue: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestDeleteSnapshotRechecksTargetAfterWaitingForLocks(t *testing.T) {
	const volume = "452c258f-55f5-44dd-a83d-238015aa1a19"
	const snapshot = "1d88f518-bd08-427f-95ae-16ba358f6deb"
	for _, tc := range []struct {
		name, node, code string
	}{
		{"volume moved", "another-node", "vm_not_stopped"},
		{"snapshot changed", testCoreNode.String(), "snapshot_state_conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append(snapshotQuotaSteps(0, 0)[:2],
				sqlStep{query: true, contains: "SELECT state, volume_id", rows: [][]driver.Value{{"error", volume}}},
				sqlStep{query: true, contains: "FOR UPDATE OF m", rows: [][]driver.Value{{testVM.String(), testCoreNode.String()}}},
				sqlStep{query: true, contains: "FOR UPDATE", rows: [][]driver.Value{{tc.node, "qcow2", "available", testVM.String()}}})
			if tc.node == testCoreNode.String() {
				steps = append(steps, sqlStep{
					contains: "WHERE id = $2 AND state = $3 AND tenant_id = $4 AND volume_id = $5",
					check: func(args []driver.NamedValue) {
						if len(args) != 5 || args[0].Value != "deleting" || args[1].Value != snapshot ||
							args[2].Value != "error" || args[3].Value != testTenant.String() || args[4].Value != volume {
							t.Errorf("incorrect snapshot target: %v", args)
						}
					},
				})
			}
			a, script, _ := testAPI(t, steps, "volumes:write")
			w := requestAPI(a, http.MethodDelete, "/api/v1/snapshots/"+snapshot, "", "delete-snapshot-stale-001")
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), tc.code) ||
				script.aborts != 1 || script.commits != 0 {
				t.Fatalf("expected rollback: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestCreateSnapshotRejectsQuotaExceeded(t *testing.T) {
	tests := []struct {
		name         string
		volumeCount  int64
		tenantCount  int64
	}{
		{name: "volume limit", volumeCount: maxSnapshotsPerVolume, tenantCount: maxSnapshotsPerVolume},
		{name: "tenant limit", volumeCount: 0, tenantCount: maxSnapshotsPerTenant},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api, script, _ := testAPI(t, snapshotQuotaSteps(tt.volumeCount, tt.tenantCount), "volumes:write")
			response := requestAPI(api, http.MethodPost,
				"/api/v1/volumes/"+testVM.String()+"/snapshots",
				`{"name":"before-upgrade"}`, "snapshot-quota-test-001")
			if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "snapshot_quota_exceeded") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if script.commits != 0 || script.aborts != 1 {
				t.Fatalf("quota rejection must roll back: %+v", script)
			}
		})
	}
}
