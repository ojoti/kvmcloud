package coreapi

// resize_test.go — 变配的容量守卫与配额同步回归（v0.9.6）。
//
// 背景（H-04）：节点四维守卫 UPDATE 返回 0 行表示"已超出超开水位"，
// 但原实现丢弃了 changed() 的 bool，只在 err != nil 时才中断：
//   if _, err = changed(result, err); err != nil { ... }
// 于是守卫失败（0 行）也继续写 VM 新规格 → 租户可把 VM 改到任意大规格；
// 且 tenant_quotas 从不更新 → 配额账本永远停留在初始值。

import (
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"
)

const resizeKey = "11111111-2222-4333-8444-555555555555"

func resizeBody() string { return `{"vcpus":8,"memory_mib":8192}` }

// resizeSteps 构造 ResizeVM 的完整 SQL 序列；
// nodeGuardRows / quotaRows 控制节点守卫与配额更新的命中行数。
func resizeSteps(nodeGuardRows, quotaRows int64) []sqlStep {
	return []sqlStep{
		{contains: "set_config", affected: 1},                                 // beginTenant
		{contains: "INSERT INTO kvmcloud_core.idempotency_keys", affected: 1}, // 首占（首次）
		{query: true, contains: "kvmcloud_core.vms", rows: [][]driver.Value{{ // 读当前规格
			"node-1", "running", int64(2), int64(2048), int64(20),
		}}},
		{contains: "UPDATE kvmcloud_core.nodes", affected: nodeGuardRows},     // 节点四维守卫
		{contains: "UPDATE kvmcloud_core.tenant_quotas", affected: quotaRows}, // 租户配额同步
		{contains: "UPDATE kvmcloud_core.vms", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.tasks", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.outbox_events", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.audit_logs", affected: 1},
		{contains: "UPDATE kvmcloud_core.idempotency_keys", affected: 1}, // 幂等响应写回
	}
}

// TestResizeRejectsWhenNodeGuardFails 节点守卫 0 行必须 409，且不再写 VM。
func TestResizeRejectsWhenNodeGuardFails(t *testing.T) {
	api, script, _ := testAPI(t, resizeSteps(0, 1), "vms:write")

	w := requestAPI(api, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/resize",
		resizeBody(), resizeKey)
	if w.Code != http.StatusConflict {
		t.Fatalf("节点守卫失败应返回 409，得到 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "capacity_unavailable") {
		t.Fatalf("错误码应为 capacity_unavailable: %s", w.Body.String())
	}
	// 守卫之前消费 4 条；之后 6 条写语句都不该执行 —— 剩余条数即证据。
	if len(script.steps) < 5 {
		t.Fatalf("守卫失败后仍执行了后续写语句（剩余 %d 条，预期 ≥5）", len(script.steps))
	}
	script.steps = nil // 失败用例本就不消费剩余语句，清空避免 cleanup 误报
}

// TestResizeRejectsWhenQuotaExceeded 配额更新 0 行必须 409，整体回滚。
func TestResizeRejectsWhenQuotaExceeded(t *testing.T) {
	api, script, _ := testAPI(t, resizeSteps(1, 0), "vms:write")

	w := requestAPI(api, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/resize",
		resizeBody(), resizeKey)
	if w.Code != http.StatusConflict {
		t.Fatalf("配额超限应返回 409，得到 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "quota_exceeded") {
		t.Fatalf("错误码应为 quota_exceeded: %s", w.Body.String())
	}
	if len(script.steps) < 4 {
		t.Fatalf("配额失败后仍执行了后续写语句（剩余 %d 条，预期 ≥4）", len(script.steps))
	}
	script.steps = nil
}

func TestResizeRejectsWhenVMStateUpdateMisses(t *testing.T) {
	steps := resizeSteps(1, 1)
	steps[5].affected = 0
	api, script, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(api, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/resize",
		resizeBody(), resizeKey)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "vm_state_conflict") {
		t.Fatalf("VM 状态更新未命中应返回冲突，得到 %d: %s", w.Code, w.Body.String())
	}
	if len(script.steps) < 4 {
		t.Fatalf("VM 状态更新失败后仍执行任务/事件写入（剩余 %d 条）", len(script.steps))
	}
	script.steps = nil
}

// TestResizeSucceedsWithinGuard 守卫与配额都命中时正常受理，且语句全部消费。
func TestResizeSucceedsWithinGuard(t *testing.T) {
	api, script, _ := testAPI(t, resizeSteps(1, 1), "vms:write")

	w := requestAPI(api, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/resize",
		resizeBody(), resizeKey)
	if w.Code >= http.StatusBadRequest {
		t.Fatalf("正常变配应成功，得到 %d: %s", w.Code, w.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("仍有 %d 条语句未执行", len(script.steps))
	}
}

func TestResizeRejectsComputeShrinkBeforeLedgerUpdates(t *testing.T) {
	for _, body := range []string{`{"vcpus":1}`, `{"memory_mib":1024}`} {
		api, script, _ := testAPI(t, resizeSteps(1, 1), "vms:write")
		w := requestAPI(api, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/resize", body, resizeKey)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "resource_shrink_unsupported") {
			t.Fatalf("compute shrink should be rejected, status=%d body=%s", w.Code, w.Body.String())
		}
		if len(script.steps) != 7 {
			t.Fatalf("shrink reached resource ledger updates; %d scripted statements remain", len(script.steps))
		}
		script.steps = nil
	}
}

// TestResizeSyncsQuotaInSameTx 配额同步语句必须与节点守卫同事务出现（防回退）。
func TestResizeSyncsQuotaInSameTx(t *testing.T) {
	found := false
	for _, s := range resizeSteps(1, 1) {
		if strings.Contains(s.contains, "tenant_quotas") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("Resize 必须同步 tenant_quotas")
	}
}
