package coreapi

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const restoreIdempotencyKey = "33333333-4444-4555-8666-777777777777"

func restoreSteps(purgeAfter time.Time) []sqlStep {
	return []sqlStep{
		{contains: "set_config", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.idempotency_keys", affected: 1},
		{query: true, contains: "FOR UPDATE", rows: [][]driver.Value{{"deleted", "node-1", purgeAfter, "stopped"}}},
		{contains: "UPDATE kvmcloud_core.vms", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.tasks", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.outbox_events", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.audit_logs", affected: 1},
		{contains: "UPDATE kvmcloud_core.idempotency_keys", affected: 1},
	}
}

func TestRestoreVMEntersRestoringUntilAgentConfirms(t *testing.T) {
	steps := restoreSteps(testNow.Add(time.Hour))
	steps[5].check = func(args []driver.NamedValue) {
		var payload struct {
			Target string `json:"restore_target"`
		}
		if json.Unmarshal([]byte(args[5].Value.(string)), &payload) != nil || payload.Target != "stopped" {
			t.Errorf("stopped VM must not be booted on restore: %v", args)
		}
	}
	a, script, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(a, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/restore", `{}`, restoreIdempotencyKey)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"state":"restoring"`) {
		t.Fatalf("restore should stay in progress until agent acknowledgement: %d %s", w.Code, w.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("unconsumed SQL steps: %+v", script.steps)
	}
}

func TestRestoreVMRejectsExpiredRetention(t *testing.T) {
	steps := restoreSteps(testNow)[:3]
	a, script, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(a, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/restore", `{}`, restoreIdempotencyKey)
	if w.Code != http.StatusConflict || script.aborts != 1 {
		t.Fatalf("restore at expiry should roll back: %d %s", w.Code, w.Body.String())
	}
}

func TestRestoreVMRejectsExpiryAtDatabaseGuard(t *testing.T) {
	steps := restoreSteps(testNow.Add(time.Minute))[:4]
	steps[3].contains = "purge_after > now()"
	steps[3].affected = 0
	a, script, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(a, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/restore", `{}`, restoreIdempotencyKey)
	if w.Code != http.StatusConflict {
		t.Fatalf("expired restore should conflict, got %d %s", w.Code, w.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("expired restore must not enqueue an agent task: %+v", script.steps)
	}
}

func TestExpiredPurgeSchedulerIsNodeScopedAndAtomic(t *testing.T) {
	for _, required := range []string{
		"v.node_id = $1", "v.state = 'deleted'", "v.purge_after <= now()",
		"t.kind = 'vm.purge' AND t.state = 'failed'", "t.updated_at > now() - interval '5 minutes'",
		"FOR UPDATE OF v SKIP LOCKED", "SET state = 'purging'",
		"INSERT INTO kvmcloud_core.tasks", "INSERT INTO kvmcloud_core.outbox_events",
	} {
		if !strings.Contains(enqueueExpiredVMPurgesSQL, required) {
			t.Errorf("purge scheduler missing guard %q", required)
		}
	}
}

func TestListVMsDefaultExcludesRecycledAndDeleted(t *testing.T) {
	a, _, _ := testAPI(t, []sqlStep{
		{contains: "set_config", affected: 1},
		{query: true, contains: "v.state NOT IN ($2,$3)", check: func(args []driver.NamedValue) {
			if len(args) != 3 || args[0].Value != testTenant.String() || args[1].Value != "deleted" || args[2].Value != "recycled" {
				t.Errorf("wrong default VM filter: %v", args)
			}
		}},
	}, "vms:read")
	w := requestAPI(a, http.MethodGet, "/api/v1/vms", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list status %d: %s", w.Code, w.Body.String())
	}
}

func TestVMRestoreCapabilityMatchesListAndDetail(t *testing.T) {
	future := testNow.Add(time.Hour)
	for _, tc := range []struct {
		name, state string
		deadline    driver.Value
		restore     bool
	}{
		{"retained", "deleted", future, true},
		{"at deadline", "deleted", testNow, false},
		{"expired", "deleted", testNow.Add(-time.Hour), false},
		{"missing", "deleted", nil, false},
		{"recycling", "recycling", future, false},
		{"purging", "purging", future, false},
		{"purged", "recycled", future, false},
		{"restoring", "restoring", future, false},
		{"running", "running", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := testVM.String()
			base := []driver.Value{id, "web-01", tc.state, int64(2), int64(2048), int64(40), testCoreNode.String(), "linux"}
			a, _, _ := testAPI(t, []sqlStep{
				{contains: "set_config", affected: 1},
				{query: true, contains: "v.tenant_id = $1 AND v.state = $2", rows: [][]driver.Value{
					append(base, testNow, testNow, tc.deadline, "10.0.0.10", "52:54:00:00:00:01"),
				}, check: func(args []driver.NamedValue) {
					if len(args) != 2 || args[0].Value != testTenant.String() || args[1].Value != tc.state {
						t.Errorf("unexpected state filter: %v", args)
					}
				}},
				{contains: "set_config", affected: 1},
				{query: true, contains: "purge_after", rows: [][]driver.Value{
					append(base, nil, "running", testNow, tc.deadline, testNow, int64(2), int64(1)),
				}},
				{query: true, contains: "vm_nics"},
				{query: true, contains: "kvmcloud_core.tasks"},
			}, "vms:read")
			type vm struct {
				PurgeAfter   *time.Time      `json:"purge_after"`
				Capabilities map[string]bool `json:"capabilities"`
			}
			var list struct{ Items []vm }
			var detail vm
			w := requestAPI(a, http.MethodGet, "/api/v1/vms?state="+tc.state, "", "")
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Items) != 1 {
				t.Fatalf("list: %d %s", w.Code, w.Body.String())
			}
			w = requestAPI(a, http.MethodGet, "/api/v1/vms/"+id, "", "")
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &detail) != nil {
				t.Fatalf("detail: %d %s", w.Code, w.Body.String())
			}
			for _, item := range []vm{list.Items[0], detail} {
				if allowed, ok := item.Capabilities["restore"]; !ok || allowed != tc.restore {
					t.Errorf("restore capability mismatch: %+v", item)
				}
				if (item.PurgeAfter == nil) != (tc.deadline == nil) || (item.PurgeAfter != nil && *item.PurgeAfter != tc.deadline) {
					t.Errorf("wrong deadline: %v, want %v", item.PurgeAfter, tc.deadline)
				}
			}
		})
	}
}

func TestDeleteVMOnlyTreatsRepeatedDeletionAsSuccess(t *testing.T) {
	for _, state := range []string{"deleted", "recycling", "purging", "recycled", "restoring", "migrating", "creating", "resizing"} {
		t.Run(state, func(t *testing.T) {
			a, script, _ := testAPI(t, []sqlStep{
				{contains: "set_config", affected: 1},
				{query: true, contains: "FOR UPDATE", rows: [][]driver.Value{{testCoreNode.String(), state}}},
			}, "vms:write")
			w := requestAPI(a, http.MethodDelete, "/api/v1/vms/"+testVM.String(), "", "")
			switch state {
			case "deleted", "recycling", "purging", "recycled":
				if w.Code != http.StatusNoContent || script.commits != 1 {
					t.Errorf("repeated delete: %d %s", w.Code, w.Body.String())
				}
			default:
				if w.Code != http.StatusConflict || script.aborts != 1 {
					t.Errorf("busy VM: %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
