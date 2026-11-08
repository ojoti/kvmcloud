package coreapi

import (
	"database/sql/driver"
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
		{query: true, contains: "FOR UPDATE", rows: [][]driver.Value{{"deleted", "node-1", purgeAfter}}},
		{contains: "UPDATE kvmcloud_core.vms", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.tasks", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.outbox_events", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.audit_logs", affected: 1},
		{contains: "UPDATE kvmcloud_core.idempotency_keys", affected: 1},
	}
}

func TestRestoreVMEntersRestoringUntilAgentConfirms(t *testing.T) {
	a, script, _ := testAPI(t, restoreSteps(time.Now().Add(time.Hour)), "vms:write")
	w := requestAPI(a, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/restore", `{}`, restoreIdempotencyKey)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"state":"restoring"`) {
		t.Fatalf("restore should stay in progress until agent acknowledgement: %d %s", w.Code, w.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("unconsumed SQL steps: %+v", script.steps)
	}
}

func TestRestoreVMRejectsExpiredRetention(t *testing.T) {
	steps := restoreSteps(time.Now().Add(-time.Minute))[:4]
	// purge_after 已过期：恢复 UPDATE 的守卫命中 0 行（409 的来源）。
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
		"FOR UPDATE OF v SKIP LOCKED", "SET state = 'purging'",
		"INSERT INTO kvmcloud_core.tasks", "INSERT INTO kvmcloud_core.outbox_events",
	} {
		if !strings.Contains(enqueueExpiredVMPurgesSQL, required) {
			t.Errorf("purge scheduler missing guard %q", required)
		}
	}
}

func TestRestoreCapabilityIsOnlyAdvertisedForDeletedVMs(t *testing.T) {
	for _, state := range []string{"creating", "running", "recycling", "restoring", "purging", "recycled", "error"} {
		if vmCapabilities(state)["restore"] != false {
			t.Errorf("restore should be hidden for state %q", state)
		}
	}
	if vmCapabilities("deleted")["restore"] != true {
		t.Fatal("restore should be available for a deleted VM during its grace period")
	}
}
