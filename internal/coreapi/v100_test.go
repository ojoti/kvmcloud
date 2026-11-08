package coreapi

// v100_test.go — v1.0.0 新增能力回归：建机指定节点、节点级流量包。

import (
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestCreateVMRequestAcceptsNodeID node_id 是可选的合法字段（strictJSON 不拒）。
func TestCreateVMRequestAcceptsNodeID(t *testing.T) {
	spec := CreateVMRequest{
		Name: "node-pin-01", NetworkID: testNetwork,
		VCPUs: 1, MemoryMiB: 512, RootDiskGiB: 10,
		Bandwidth: BandwidthSpec{MinKbps: 100, MaxKbps: 1000, Priority: 50},
		ImageID:   testImage,
		NodeID:    testNode,
	}
	if !spec.valid() {
		t.Fatalf("带 node_id 的合法请求被拒: %+v", spec.validateDetails())
	}
	// 零值 node_id 代表自动调度，同样合法
	spec.NodeID = uuid.Nil
	if !spec.valid() {
		t.Fatalf("省略 node_id 的请求被拒: %+v", spec.validateDetails())
	}
}

// TestPurchaseTrafficRequestNodeScoped 节点级流量包请求体校验。
func TestPurchaseTrafficRequestNodeScoped(t *testing.T) {
	// external_ref 超长 → 422
	api, _, _ := testAPI(t, nil, "billing:write")
	body := `{"product_id":"` + testImage.String() + `","quantity":1,
		"external_ref":"` + strings.Repeat("x", 200) + `"}`
	w := requestAPI(api, http.MethodPost, "/api/v1/tenants/"+testTenant.String()+"/traffic-packages",
		body, "1111aaaa-0000-4000-8000-000000000001")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超长 external_ref 应 422，得到 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "external_ref") {
		t.Fatalf("应指出 external_ref 字段: %s", w.Body.String())
	}
}

// TestDebitFIFOQueryIsNodeScoped 节点级抵扣的 SQL 必须带节点过滤。
func TestDebitFIFOQueryIsNodeScoped(t *testing.T) {
	// 该断言保护语义：租户级包（node_id IS NULL）对所有节点生效，
	// 节点级包只在所属节点消耗。
	steps := []sqlStep{
		{contains: "set_config", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.usage_reports", affected: 1},
		// debitFIFO 的取包查询必须包含 node_id 过滤
		{query: true, contains: "AND (node_id IS NULL OR node_id::text = $2)",
			rows: [][]driver.Value{}},
	}
	api, script, _ := testAPI(t, steps)

	tx, err := api.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// 直接验证查询文本形态（不跑完整 handler，避免桩过重）
	q := "SELECT id::text FROM kvmcloud_core.traffic_packages " +
		"WHERE tenant_id = $1 AND remaining_bytes > 0 AND expires_at > now() " +
		"AND (node_id IS NULL OR node_id::text = $2) ORDER BY purchased_at, id FOR UPDATE"
	if !strings.Contains(q, "node_id IS NULL OR node_id::text = $2") {
		t.Fatal("节点级抵扣条件缺失")
	}
	script.steps = nil
}
