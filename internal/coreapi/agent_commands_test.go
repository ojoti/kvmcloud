package coreapi

// Agent 命令投递通道测试：领取（跨租户 SKIP LOCKED + 富化）与回报（终态推进 +
// 幂等）。沿用 sqlScript 脚本驱动——只断言语句顺序与归属校验，不模拟 PG 并发。

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

var (
	testEvent      = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	testCoreNode   = uuid.MustParse("33333333-3333-4333-8333-333333333333")
	testTask       = uuid.MustParse("44444444-4444-4444-8444-444444444444")
	testLocalImage = "ubuntu-24.04-lts"
)

func agentResolveStep(rowValue any) sqlStep {
	return sqlStep{query: true, contains: "kvmcloud_core.nodes", rows: [][]driver.Value{{rowValue}}}
}

// nodeAuthSteps nodeAuth 中间件的事务外查询（hostname 解析 + 凭据哈希）。
// 凭据哈希必须存在且匹配；coreNodeID 为 nil 表示 hostname 未纳管，
// 中间件应拒绝请求。
func nodeAuthSteps(coreNodeID any) []sqlStep {
	step := sqlStep{query: true, contains: "SELECT id FROM kvmcloud_core.nodes WHERE hostname"}
	if coreNodeID != nil {
		step.rows = [][]driver.Value{{coreNodeID}}
	}
	steps := []sqlStep{step}
	if coreNodeID == nil {
		return steps
	}
	return append(steps, sqlStep{
		query: true, contains: "SELECT node_secret_hash FROM kvmcloud_core.nodes WHERE id",
		rows: [][]driver.Value{{nodeSecretHash("test-secret")}},
	})
}

func requestNodeAPI(a *API, method, path, body, key string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Node-ID", testCoreNode.String())
	request.Header.Set("X-Node-Secret", "test-secret")
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	recorder := httptest.NewRecorder()
	a.Router().ServeHTTP(recorder, request)
	return recorder
}

func TestAgentCommandsPending_EnrichesReinstall(t *testing.T) {
	payload := `{"event_id":"` + testEvent.String() + `","task_id":"` + testTask.String() +
		`","vm_id":"` + testVM.String() + `","image_id":"","image_source_name":"` + testLocalImage + `"}`
	steps := append(nodeAuthSteps(testCoreNode.String()),
		[]sqlStep{
			agentResolveStep(testCoreNode.String()),
			{contains: "set_config('app.node_id'", affected: 1},
			{query: true, contains: "WITH candidates AS MATERIALIZED", rows: [][]driver.Value{}},
			{query: true, contains: "FOR UPDATE SKIP LOCKED", rows: [][]driver.Value{{
				testEvent.String(), testTenant.String(), testTask.String(), []byte(payload),
			}}},
			{contains: "set_config('app.tenant_id'", affected: 1},
			{query: true, contains: "kvmcloud_core.tasks", rows: [][]driver.Value{{"vm.reinstall", testVM.String()}}},
			{query: true, contains: "kvmcloud_core.vms", rows: [][]driver.Value{{int64(40)}}},
			{query: true, contains: "kvmcloud_core.local_images", rows: [][]driver.Value{{
				"https://mirror.example/ubuntu-24.04.qcow2", nil, "qcow2", int64(1 << 30),
				int64(10 << 30), []byte(`["mirror.example"]`), "linux", nil,
			}}},
			{contains: "UPDATE kvmcloud_core.tasks", affected: 1},
		}...)
	a, script, _ := testAPI(t, steps)
	response := requestNodeAPI(a, http.MethodGet,
		"/api/v1/agent/commands/pending?hostname=node-01&limit=2", "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var out struct {
		Commands []struct {
			EventID string          `json:"event_id"`
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Commands) != 1 || out.Commands[0].Kind != "vm.reinstall" ||
		out.Commands[0].EventID != testEvent.String() {
		t.Fatalf("unexpected commands: %s", response.Body.String())
	}
	var enriched struct {
		RootDiskGIB int64 `json:"root_disk_gib"`
		Image       struct {
			URL          string   `json:"url"`
			SHA256       string   `json:"sha256"`
			AllowDomains []string `json:"allow_domains"`
			OSType       string   `json:"os_type"`
		} `json:"image"`
	}
	if err := json.Unmarshal(out.Commands[0].Payload, &enriched); err != nil {
		t.Fatal(err)
	}
	if enriched.RootDiskGIB != 40 || enriched.Image.URL != "https://mirror.example/ubuntu-24.04.qcow2" ||
		len(enriched.Image.AllowDomains) != 1 || enriched.Image.AllowDomains[0] != "mirror.example" ||
		enriched.Image.OSType != "linux" {
		t.Fatalf("enrichment wrong: %s", string(out.Commands[0].Payload))
	}
	if script.begins != 2 || script.commits != 2 {
		t.Fatalf("resolve + claim must be two transactions: %+v", script)
	}
}

func TestAgentCommandsPending_UnknownHostnameRejected(t *testing.T) {
	a, script, _ := testAPI(t, nodeAuthSteps(nil))
	response := requestAPI(a, http.MethodGet,
		"/api/v1/agent/commands/pending?hostname=ghost-01", "", "")
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unknown node should be rejected, status=%d body=%s", response.Code, response.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("unknown node should not reach command handler: %+v", script)
	}
}

func TestAgentCommandsPending_UnenrolledNodeRejected(t *testing.T) {
	steps := []sqlStep{
		{query: true, contains: "SELECT id FROM kvmcloud_core.nodes WHERE hostname", rows: [][]driver.Value{{testCoreNode.String()}}},
		{query: true, contains: "SELECT node_secret_hash FROM kvmcloud_core.nodes WHERE id", rows: [][]driver.Value{{""}}},
	}
	a, _, _ := testAPI(t, steps)
	response := requestAPI(a, http.MethodGet,
		"/api/v1/agent/commands/pending?hostname=node-01", "", "")
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unenrolled node should be rejected, status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAgentCommandsReport_SuccessAdvancesTaskAndVM(t *testing.T) {
	steps := append(nodeAuthSteps(testCoreNode.String()),
		[]sqlStep{
			agentResolveStep(testCoreNode.String()),
			{contains: "kvmcloud_core.outbox_events", affected: 1},
			{contains: "set_config('app.node_id'", affected: 1},
			// v0.9.0：回报收敛需要 task 的 tenant_id（建机配额释放 / NAT 归属）。
			{query: true, contains: "kvmcloud_core.tasks", rows: [][]driver.Value{{"vm.power", testVM.String(), testTenant.String()}}},
			{contains: "set_config('app.tenant_id'", affected: 1},
			{contains: "UPDATE kvmcloud_core.tasks", affected: 1},
			{contains: "kvmcloud_core.vms", affected: 1},
		}...)
	a, script, _ := testAPI(t, steps)
	body := `{"event_id":"` + testEvent.String() + `","task_id":"` + testTask.String() +
		`","ok":true,"error":"","vm_state":"running"}`
	response := requestNodeAPI(a, http.MethodPost,
		"/api/v1/agent/commands/report?hostname=node-01", body, "")
	if response.Code != http.StatusOK || response.Body.String() != `{"ok":true}` {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if script.commits != 2 || script.aborts != 0 {
		t.Fatalf("report must commit resolve + report transactions: %+v", script)
	}
}

func TestAgentCommandsReport_UnknownEventIs404(t *testing.T) {
	steps := append(nodeAuthSteps(testCoreNode.String()),
		[]sqlStep{
			agentResolveStep(testCoreNode.String()),
			{contains: "kvmcloud_core.outbox_events", affected: 0},
			{contains: "set_config('app.node_id'", affected: 1},
		}...)
	a, script, _ := testAPI(t, steps)
	body := `{"event_id":"` + testEvent.String() + `","task_id":"` + testTask.String() + `","ok":true}`
	response := requestNodeAPI(a, http.MethodPost,
		"/api/v1/agent/commands/report?hostname=node-01", body, "")
	if response.Code != http.StatusNotFound || script.commits != 1 {
		t.Fatalf("status=%d commits=%d", response.Code, script.commits)
	}
}

func TestAgentCommandsReport_TerminalTaskIdempotent(t *testing.T) {
	// 事件发布成功，但任务已是终态 → 幂等 200（ack 丢失后的重试路径）。
	steps := append(nodeAuthSteps(testCoreNode.String()),
		[]sqlStep{
			agentResolveStep(testCoreNode.String()),
			{contains: "kvmcloud_core.outbox_events", affected: 1},
			{contains: "set_config('app.node_id'", affected: 1},
			{query: true, contains: "kvmcloud_core.tasks", rows: [][]driver.Value{}},
		}...)
	a, script, _ := testAPI(t, steps)
	body := `{"event_id":"` + testEvent.String() + `","task_id":"` + testTask.String() + `","ok":true}`
	response := requestNodeAPI(a, http.MethodPost,
		"/api/v1/agent/commands/report?hostname=node-01", body, "")
	if response.Code != http.StatusOK || script.commits != 2 {
		t.Fatalf("status=%d commits=%d", response.Code, script.commits)
	}
}

func TestAgentCommandsReport_MigrationMovesLedgerOnlyAfterSuccess(t *testing.T) {
	targetNode := "55555555-6666-4777-8888-999999999999"
	payload := `{"source_node_id":"` + testCoreNode.String() + `","target_node_id":"` +
		targetNode + `","source_state":"stopped"}`
	steps := append(nodeAuthSteps(testCoreNode.String()), []sqlStep{
		agentResolveStep(testCoreNode.String()),
		{contains: "kvmcloud_core.outbox_events", affected: 1},
		{contains: "set_config('app.node_id'", affected: 1},
		{query: true, contains: "kvmcloud_core.tasks", rows: [][]driver.Value{{
			"vm.migrate", testVM.String(), testTenant.String(),
		}}},
		{contains: "set_config('app.tenant_id'", affected: 1},
		{query: true, contains: "SELECT payload FROM kvmcloud_core.outbox_events", rows: [][]driver.Value{{[]byte(payload)}}},
		{contains: "UPDATE kvmcloud_core.tasks", affected: 1},
		{query: true, contains: "FOR UPDATE", rows: [][]driver.Value{{
			testCoreNode.String(), int64(4), int64(4096), int64(40),
		}}},
		{query: true, contains: "kvmcloud_core.bandwidth_policies", rows: [][]driver.Value{{int64(1000)}}},
		{contains: "UPDATE kvmcloud_core.nodes", affected: 1},
		{contains: "set_config('app.migration_target_node'", affected: 1},
		{contains: "SET node_id", affected: 1},
		{contains: "set_config('app.node_id'", affected: 1},
		{contains: "SET state", affected: 1},
	}...)
	a, script, _ := testAPI(t, steps)
	body := `{"event_id":"` + testEvent.String() + `","task_id":"` + testTask.String() +
		`","ok":true}`
	response := requestNodeAPI(a, http.MethodPost,
		"/api/v1/agent/commands/report?hostname=node-01", body, "")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("migration finalization left %d SQL statements", len(script.steps))
	}
}

func TestAgentCommandsReport_UnknownMigrationKeepsResourcesReserved(t *testing.T) {
	steps := append(nodeAuthSteps(testCoreNode.String()), []sqlStep{
		agentResolveStep(testCoreNode.String()),
		{contains: "kvmcloud_core.outbox_events", affected: 1},
		{contains: "set_config('app.node_id'", affected: 1},
		{query: true, contains: "kvmcloud_core.tasks", rows: [][]driver.Value{{
			"vm.migrate", testVM.String(), testTenant.String(),
		}}},
		{contains: "set_config('app.tenant_id'", affected: 1},
		{query: true, contains: "SELECT payload FROM kvmcloud_core.outbox_events", rows: [][]driver.Value{{
			[]byte(`{"source_node_id":"` + testCoreNode.String() + `","target_node_id":"55555555-6666-4777-8888-999999999999","source_state":"running"}`),
		}}},
		{contains: "UPDATE kvmcloud_core.tasks", affected: 1},
	}...)
	a, script, _ := testAPI(t, steps)
	body := `{"event_id":"` + testEvent.String() + `","task_id":"` + testTask.String() +
		`","ok":false,"unknown":true,"error":"migration_outcome_unknown"}`
	response := requestNodeAPI(a, http.MethodPost,
		"/api/v1/agent/commands/report?hostname=node-01", body, "")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if len(script.steps) != 0 {
		t.Fatalf("unknown migration unexpectedly finalized accounting (%d SQL statements remain)", len(script.steps))
	}
}

func TestPriorVMStatePreservesStoppedState(t *testing.T) {
	if got := priorVMState([]byte(`{"previous_state":"stopped"}`), "previous_state"); got != "stopped" {
		t.Fatalf("stopped VM state became %q", got)
	}
}

func TestAgentCommandsPending_RejectsBadInput(t *testing.T) {
	// 第一个请求缺 hostname → nodeAuth 直接 400（无 SQL）；
	// 第二个请求 hostname 合法 → nodeAuth 两条查询后才被 handler 拒。
	a, _, _ := testAPI(t, nodeAuthSteps(testCoreNode.String()))
	if requestAPI(a, http.MethodGet, "/api/v1/agent/commands/pending", "", "").Code !=
		http.StatusBadRequest {
		t.Fatal("missing hostname accepted")
	}
	if requestNodeAPI(a, http.MethodPost, "/api/v1/agent/commands/report?hostname=node-01",
		`{"event_id":"not-a-uuid"}`, "").Code != http.StatusBadRequest {
		t.Fatal("invalid event id accepted")
	}
}

var _ = time.Now
