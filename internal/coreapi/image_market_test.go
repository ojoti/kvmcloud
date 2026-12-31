package coreapi

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestSourceConfiguration(t *testing.T) {
	const address = "https://mirror.example.com:9443/ubuntu/24.04/"
	src := CreateImageSourceRequest{Name: "my-mirror", Kind: "domestic", BaseURL: address,
		DomainAllowlist: []string{"mirror.example.com"}, EgressBytesLimit: 1}
	if !src.valid() {
		t.Fatal("versioned HTTPS directory rejected")
	}
	for _, domains := range [][]string{nil, {"other.example.com"}, {"mirror.example.com", "bad..com"}} {
		src.DomainAllowlist = domains
		if src.valid() {
			t.Errorf("invalid domains accepted: %v", domains)
		}
	}
	path := "/api/v1/image-sources/" + testImage.String()
	reader, _, _ := testAPI(t, nil, "images:read")
	if w := requestAPI(reader, http.MethodGet, path, "", ""); w.Code != 403 {
		t.Fatalf("read-only source config: %d", w.Code)
	}
	api, _, _ := testAPI(t, []sqlStep{
		{contains: "set_config"},
		{query: true, contains: "tenant_id =", rows: [][]driver.Value{{"my-mirror", "custom", address, "{mirror.example.com}", int64(30), int64(0), "notes"}},
			check: func(args []driver.NamedValue) {
				if args[1].Value != testTenant.String() {
					t.Fatal("configuration not scoped to tenant")
				}
			}},
		{contains: "set_config"},
		{query: true, contains: "SELECT base_url", rows: [][]driver.Value{{address}}},
		{contains: "set_config"},
		{query: true, contains: "SELECT base_url", rows: [][]driver.Value{{address}}},
		{contains: "egress_bytes_limit =", affected: 1, check: func(args []driver.NamedValue) {
			if args[0].Value != int64(0) || args[3].Value != int64(2048) || args[4].Value != "" {
				t.Errorf("unexpected update parameters: %v", args)
			}
		}},
		{contains: "set_config"},
		{query: true, contains: "tenant_id ="},
	}, "images:write")
	if w := requestAPI(api, http.MethodGet, path, "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), address) {
		t.Fatalf("read source: %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{`{"egress_bytes_limit":0}`, `{"domain_allowlist":["wrong.example.com"]}`} {
		if w := requestAPI(api, http.MethodPut, path, body, uuid.NewString()); w.Code != 422 {
			t.Fatalf("bad config accepted: %d %s", w.Code, w.Body.String())
		}
	}
	body := `{"priority":0,"domain_allowlist":["mirror.example.com"],"egress_bytes_limit":2048,"description":""}`
	if w := requestAPI(api, http.MethodPut, path, body, uuid.NewString()); w.Code != 204 {
		t.Fatalf("update source: %d %s", w.Code, w.Body.String())
	}
	if w := requestAPI(api, http.MethodGet, path, "", ""); w.Code != 404 {
		t.Fatalf("unowned source: %d", w.Code)
	}
}

func TestSourceSyncReusesActiveTask(t *testing.T) {
	for _, existing := range []bool{true, false} {
		lookup := sqlStep{query: true, contains: "safe_result->>'image_source_id'", check: func(args []driver.NamedValue) {
			if args[0].Value != testTenant.String() || args[1].Value != testImage.String() {
				t.Errorf("task lookup scope: %v", args)
			}
		}}
		if existing {
			lookup.rows = [][]driver.Value{{testActor.String(), "running"}}
		}
		steps := []sqlStep{
			{contains: "set_config"},
			{query: true, contains: "image_sources", rows: [][]driver.Value{{testImage.String()}}},
			{contains: "pg_advisory_xact_lock"}, lookup,
		}
		if !existing {
			steps = append(steps, sqlStep{contains: "INSERT INTO kvmcloud_core.tasks"},
				sqlStep{contains: "INSERT INTO kvmcloud_core.outbox_events"})
		}
		api, _, _ := testAPI(t, steps, "images:write")
		w := requestAPI(api, http.MethodPost, "/api/v1/image-sources/"+testImage.String()+"/sync", "{}", uuid.NewString())
		if w.Code != 202 || (strings.Contains(w.Body.String(), testActor.String()) != existing) ||
			(strings.Contains(w.Body.String(), "running") != existing) {
			t.Fatalf("reuse=%v: %d %s", existing, w.Code, w.Body.String())
		}
	}
}

func TestMarketCatalog(t *testing.T) {
	sha := strings.Repeat("b", 64)
	steps := []sqlStep{
		{contains: "set_config"},
		{query: true, contains: "max(r.last_seen_at)", rows: [][]driver.Value{{
			testCluster.String(), "mirror", "domestic", "active", int64(0), testNow, "notes", true,
			int64(12), int64(8), testActor.String(), "failed", "image_sync_empty", testNow,
		}}},
		{contains: "set_config"},
		{query: true, contains: "LIMIT 12 OFFSET 12", rows: [][]driver.Value{{
			testImage.String(), "debian", "12", "x86_64", "qcow2", nil, sha, testCluster.String(), "mirror", int64(13),
		}}},
		{contains: "set_config"},
		{query: true, contains: "ORDER BY updated_at DESC", rows: [][]driver.Value{{
			testVM.String(), "debian", "linux", "failed", nil, testNode.String(), testImage.String(),
			testCluster.String(), "image_not_available", testNow, false,
		}}},
	}
	api, _, _ := testAPI(t, steps, "images:read")
	for _, tc := range []struct {
		path   string
		fields map[string]any
	}{
		{"image-sources", map[string]any{"platform": true, "priority": float64(0), "last_synced_at": "2026-10-30T12:00:00Z",
			"image_count": float64(12), "checksum_count": float64(8), "sync_task_id": testActor.String(),
			"sync_state": "failed", "sync_error_code": "image_sync_empty"}},
		{"remote-images?limit=12&offset=12&q=deb", map[string]any{"source_id": testCluster.String(), "source_name": "mirror", "sha256": sha}},
		{"local-images?state=failed", map[string]any{"node_id": testNode.String(), "remote_image_id": testImage.String(),
			"error_code": "image_not_available", "updated_at": "2026-10-30T12:00:00Z"}},
	} {
		w := requestAPI(api, http.MethodGet, "/api/v1/"+tc.path, "", "")
		var result struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != 1 {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
		for k, v := range tc.fields {
			if got := result.Items[0][k]; got != v {
				t.Errorf("%s: %s=%v, want %v", tc.path, k, got, v)
			}
		}
		if strings.HasPrefix(tc.path, "remote-images") && result.Total != 13 {
			t.Errorf("total=%d", result.Total)
		}
		for _, key := range []string{"storage_ref", "download_url", "base_url", "domain_allowlist"} {
			if _, ok := result.Items[0][key]; ok {
				t.Errorf("unexpected field: %s", key)
			}
		}
	}
}

func TestMarketCatalogEmptyPageKeepsFilteredCount(t *testing.T) {
	api, _, _ := testAPI(t, []sqlStep{
		{contains: "set_config"},
		{query: true, contains: "LIMIT 12 OFFSET 24"},
		{query: true, contains: "SELECT count(*) FROM kvmcloud_core.remote_images", rows: [][]driver.Value{{int64(10)}},
			check: func(args []driver.NamedValue) {
				if len(args) != 2 || args[1].Value != "debian" {
					t.Errorf("missing search filter: %v", args)
				}
			}},
	}, "images:read")
	w := requestAPI(api, http.MethodGet, "/api/v1/remote-images?limit=12&offset=24&q=debian", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total":10`) {
		t.Fatalf("unexpected empty page: %d %s", w.Code, w.Body.String())
	}
}

func TestMarketCatalogFilters(t *testing.T) {
	sqlText, args, err := remoteImagesQuery(testTenant, testCluster.String(), "", "aarch64", "iso", "custom_%").Column("r.id").ToSql()
	if err != nil || !strings.Contains(sqlText, "(s.tenant_id IS NULL OR s.tenant_id = $1) AND s.state = 'active'") ||
		!strings.Contains(sqlText, "strpos(") || strings.Contains(sqlText, "custom_%") ||
		len(args) != 5 || args[2] != "custom_%" {
		t.Fatalf("unexpected catalog query: %s, %v, %v", sqlText, args, err)
	}
	api, _, _ := testAPI(t, nil, "images:read")
	for _, query := range []string{"limit=0", "limit=9999", "offset=-1", "source_id=bad"} {
		w := requestAPI(api, http.MethodGet, "/api/v1/remote-images?"+query, "", "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", query, w.Code, w.Body.String())
		}
	}
}

func TestMarketPullGuardsAndRetry(t *testing.T) {
	remote := func(sha any) sqlStep {
		return sqlStep{query: true, contains: "s.state =", rows: [][]driver.Value{{
			testImage.String(), testCluster.String(), "debian", sha,
		}}, check: func(args []driver.NamedValue) {
			if args[1].Value != "active" {
				t.Errorf("expected active image source, got %v", args)
			}
		}}
	}
	node := sqlStep{query: true, contains: "FOR UPDATE SKIP LOCKED", rows: [][]driver.Value{{testNode.String()}}}
	local := func(id, os string) sqlStep {
		return sqlStep{query: true, contains: "remote_image_id, os_type", rows: [][]driver.Value{{testVM.String(), id, os}}}
	}
	valid := remote(strings.Repeat("a", 64))
	for _, tc := range []struct {
		name  string
		want  string
		code  int
		steps []sqlStep
	}{
		{"source disabled", "remote_image_not_found", 404, []sqlStep{{query: true, contains: "s.state ="}}},
		{"no checksum", "image_checksum_missing", 409, []sqlStep{remote(nil)}},
		{"same name different version", "image_name_conflict", 409, []sqlStep{valid, node, local(testVM.String(), "linux")}},
		{"different OS", "image_name_conflict", 409, []sqlStep{valid, node, local(testImage.String(), "windows")}},
		{"existing task", testActor.String(), 202, []sqlStep{
			valid, node, local(testImage.String(), "linux"),
			{query: true, contains: "safe_result->>'local_image_id'", rows: [][]driver.Value{{testActor.String()}}},
		}},
		{"retry", "task_id", 202, []sqlStep{
			valid, node, {query: true, contains: "remote_image_id, os_type"},
			{query: true, contains: "LIMIT 1 FOR UPDATE", rows: [][]driver.Value{{testVM.String()}},
				check: func(args []driver.NamedValue) {
					if args[0].Value != testNode.String() {
						t.Errorf("retry not scoped to target node: %v", args)
					}
				}},
			{contains: "UPDATE kvmcloud_core.local_images SET pull_state", affected: 1},
			{contains: "INSERT INTO kvmcloud_core.tasks", affected: 1},
			{contains: "INSERT INTO kvmcloud_core.outbox_events", affected: 1, check: func(args []driver.NamedValue) {
				if args[3].Value != testNode.String() || !strings.Contains(args[5].Value.(string), testVM.String()) {
					t.Errorf("retry routed to wrong node or image: %v", args)
				}
			}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, script, _ := testAPI(t, append([]sqlStep{{contains: "set_config"}}, tc.steps...), "images:write")
			body, _ := json.Marshal(PullLocalImageRequest{RemoteImageID: testImage, NodeID: testNode, OSType: "linux"})
			w := requestAPI(api, http.MethodPost, "/api/v1/local-images/pull", string(body), uuid.NewString())
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.want) || (script.commits == 1) != (tc.code == 202) {
				t.Fatalf("got %d %s, commits=%d", w.Code, w.Body.String(), script.commits)
			}
		})
	}
}

func TestCreateVMByNamePrefersLocalImageWithoutExplicitNode(t *testing.T) {
	steps := append(preflight()[:4],
		sqlStep{query: true, contains: "FOR SHARE OF i", rows: [][]driver.Value{{"images/" + testImage.String() + ".qcow2", testNode.String()}},
			check: func(args []driver.NamedValue) {
				for _, arg := range args {
					if arg.Value == uuid.Nil.String() {
						t.Fatal("automatic scheduling must not filter on the zero node UUID")
					}
				}
			}},
		sqlStep{contains: "UPDATE kvmcloud_core.tenant_quotas", affected: 0})
	api, _, _ := testAPI(t, steps, "vms:write")
	r := vmRequest()
	r.ImageID, r.ImageSourceName = uuid.Nil, "debian"
	body, _ := json.Marshal(r)
	w := requestAPI(api, http.MethodPost, "/api/v1/vms", string(body), uuid.NewString())
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "quota_exceeded") {
		t.Fatalf("did not hit local image and proceed to quota check: %d %s", w.Code, w.Body.String())
	}
}
