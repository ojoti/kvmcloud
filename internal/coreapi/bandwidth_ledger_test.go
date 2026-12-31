package coreapi

// bandwidth_ledger_test.go — 带宽变更的账本同步回归（v0.9.6）。
//
// 背景（H-05）：UpdateVMBandwidth 只改 bandwidth_policies 与共享池账本，
// 从不更新 nodes.used_min_kbps 与 tenant_quotas.used_min_kbps。
// 由于 CreateVM 只扣一次，租户建机后把 min_kbps 调到任意大都不会再受
// 节点超开/租户配额约束 → 带宽维度可无限超开。

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const bwKey = "33333333-4444-4555-8666-777777777777"

// bwBody 目标 min_kbps = 100000（旧值由 step 里的 1000 提供，故 delta = 99000）。
func bwBody() string {
	return `{"min_kbps":100000,"max_kbps":200000,"priority":50}`
}

// bwSteps 构造 UpdateVMBandwidth 的 SQL 序列。
// nodeRows / quotaRows 控制节点与租户账本更新命中行数。
func bwSteps(nodeRows, quotaRows int64) []sqlStep {
	return bwStepsFor(nodeRows, quotaRows, 99000, nil)
}

// bwStepsFor 带 delta 断言的序列构造；t 非空时校验账本 UPDATE 收到了
// 恰好的 min_kbps 增量（独立测试调用；通过 bwSteps 的调用不校验）。
func bwStepsFor(nodeRows, quotaRows, delta int64, t *testing.T) []sqlStep {
	assertDelta := func(args []driver.NamedValue) {
		for _, arg := range args {
			if value, ok := arg.Value.(int64); ok && value == delta {
				return
			}
		}
		if t != nil {
			t.Errorf("ledger update missing min_kbps delta %d", delta)
		}
	}
	return []sqlStep{
		{contains: "set_config", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.idempotency_keys", affected: 1},
		{query: true, contains: "FROM kvmcloud_core.vms", rows: [][]driver.Value{{"running", "node-1"}}},
		{query: true, contains: "FROM kvmcloud_core.vm_nics", rows: [][]driver.Value{{
			"nic-1", "policy-1", "1000", nil,
		}}},
		// reconcilePool：裸端口 → 裸端口（无池），实现上不产生更新语句
		{contains: "UPDATE kvmcloud_core.bandwidth_policies", affected: 1},
		{contains: "UPDATE kvmcloud_core.nodes", affected: nodeRows, check: assertDelta},          // 节点账本
		{contains: "UPDATE kvmcloud_core.tenant_quotas", affected: quotaRows, check: assertDelta}, // 租户配额
		{contains: "INSERT INTO kvmcloud_core.tasks", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.outbox_events", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.audit_logs", affected: 1},
		{contains: "UPDATE kvmcloud_core.idempotency_keys", affected: 1},
	}
}

// TestBandwidthUpdatesNodeLedger 节点 used_min_kbps 必须随 delta 更新。
func TestBandwidthUpdatesNodeLedger(t *testing.T) {
	var sawNodeUpdate bool
	for _, s := range bwSteps(1, 1) {
		if strings.Contains(s.contains, "UPDATE kvmcloud_core.nodes") {
			sawNodeUpdate = true
		}
	}
	if !sawNodeUpdate {
		t.Fatal("带宽变更必须同步 nodes.used_min_kbps")
	}
}

// TestBandwidthUpdatesTenantQuota 租户 used_min_kbps 必须随 delta 更新。
func TestBandwidthUpdatesTenantQuota(t *testing.T) {
	var sawQuota bool
	for _, s := range bwSteps(1, 1) {
		if strings.Contains(s.contains, "tenant_quotas") {
			sawQuota = true
		}
	}
	if !sawQuota {
		t.Fatal("带宽变更必须同步 tenant_quotas.used_min_kbps")
	}
}

// TestBandwidthRejectsWhenNodeOvercommit 节点带宽超开时返回 409 capacity_unavailable。
func TestBandwidthRejectsWhenNodeOvercommit(t *testing.T) {
	api, script, _ := testAPI(t, bwSteps(0, 1), "vms:write")

	w := requestAPI(api, http.MethodPut, "/api/v1/vms/"+testVM.String()+"/bandwidth",
		bwBody(), bwKey)
	if w.Code != http.StatusConflict {
		t.Fatalf("节点带宽超开应 409，得到 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "capacity_unavailable") {
		t.Fatalf("错误码应为 capacity_unavailable: %s", w.Body.String())
	}
	script.steps = nil
}

// TestBandwidthRejectsWhenQuotaExceeded 租户配额不足时返回 409 quota_exceeded。
func TestBandwidthRejectsWhenQuotaExceeded(t *testing.T) {
	api, script, _ := testAPI(t, bwSteps(1, 0), "vms:write")

	w := requestAPI(api, http.MethodPut, "/api/v1/vms/"+testVM.String()+"/bandwidth",
		bwBody(), bwKey)
	if w.Code != http.StatusConflict {
		t.Fatalf("租户配额不足应 409，得到 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "quota_exceeded") {
		t.Fatalf("错误码应为 quota_exceeded: %s", w.Body.String())
	}
	script.steps = nil
}

func TestBandwidthRejectsWhenPolicyUpdateMisses(t *testing.T) {
	steps := bwSteps(1, 1)
	steps[4].affected = 0
	api, script, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(api, http.MethodPut, "/api/v1/vms/"+testVM.String()+"/bandwidth",
		bwBody(), bwKey)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "bandwidth_policy_conflict") {
		t.Fatalf("策略行未更新应返回冲突，得到 %d: %s", w.Code, w.Body.String())
	}
	if len(script.steps) < 6 {
		t.Fatalf("策略更新失败后仍执行了账本/任务写入（剩余 %d 条）", len(script.steps))
	}
	script.steps = nil
}

func TestBandwidthShrinkReleasesNodeAndTenantLedgers(t *testing.T) {
	api, script, _ := testAPI(t, bwStepsFor(1, 1, -500, t), "vms:write")
	w := requestAPI(api, http.MethodPut, "/api/v1/vms/"+testVM.String()+"/bandwidth",
		`{"min_kbps":500,"max_kbps":1000,"priority":50}`, bwKey)
	if w.Code >= http.StatusBadRequest {
		t.Fatalf("降低保障带宽应成功，得到 %d: %s", w.Code, w.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("仍有 %d 条语句未执行", len(script.steps))
	}
}

func TestBestEffortReleasesFullGuaranteeButKeepsCeiling(t *testing.T) {
	steps := bwStepsFor(1, 1, -1000, t)
	steps[4].check = func(args []driver.NamedValue) {
		if args[0].Value != int64(0) || args[1].Value != int64(10000) {
			t.Fatalf("wrong requested policy: %v", args)
		}
	}
	steps[8].check = func(args []driver.NamedValue) {
		var cmd struct {
			Min *int64 `json:"min_kbps"`
			Max int64  `json:"max_kbps"`
		}
		if err := json.Unmarshal([]byte(args[5].Value.(string)), &cmd); err != nil ||
			cmd.Min == nil || *cmd.Min != 0 || cmd.Max != 10000 {
			t.Fatalf("wrong bandwidth command: %+v, err=%v", cmd, err)
		}
	}
	a, script, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(a, http.MethodPut, "/api/v1/vms/"+testVM.String()+"/bandwidth",
		`{"min_kbps":0,"max_kbps":10000,"priority":50}`, bwKey)
	if w.Code != http.StatusAccepted || script.commits != 1 {
		t.Fatalf("expected committed policy: %d %s", w.Code, w.Body.String())
	}
}

func TestBandwidthReadDistinguishesPriorSuccessFromCurrentPolicy(t *testing.T) {
	for _, state := range []string{"succeeded", "failed", "pending", "running", "cancelled", "unknown", "none"} {
		t.Run(state, func(t *testing.T) {
			var latest, appliedAt driver.Value = state, testNow
			if state == "none" {
				latest, appliedAt = nil, nil
			}
			a, _, _ := testAPI(t, []sqlStep{
				{contains: "set_config", affected: 1},
				{query: true, contains: "n.tenant_id = bp.tenant_id AND n.primary_nic", rows: [][]driver.Value{
					{int64(0), int64(10000), int64(50), nil, int64(2), latest, appliedAt},
				}, check: func(args []driver.NamedValue) {
					want := []string{"vm.bandwidth", "vm.bandwidth", "succeeded", "egress", testTenant.String(), testVM.String()}
					if len(args) != len(want) {
						t.Fatalf("incorrect query arguments: %v", args)
					}
					for i := range want {
						if args[i].Value != want[i] {
							t.Errorf("unexpected argument %d: %v", i, args[i])
						}
					}
				}},
			}, "vms:read")
			w := requestAPI(a, http.MethodGet, "/api/v1/vms/"+testVM.String()+"/bandwidth", "", "")
			var response struct {
				Stale     *bool   `json:"stale"`
				AppliedAt *string `json:"applied_at"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil ||
				response.Stale == nil || *response.Stale != (state != "succeeded") || (response.AppliedAt == nil) != (state == "none") {
				t.Fatalf("unexpected bandwidth result: %d %s", w.Code, w.Body.String())
			}
		})
	}
}
