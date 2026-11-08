package coreapi

// imagesync_test.go — 镜像源目录同步 worker 的纯函数与流程回归（v0.9.6）。

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"
)

// TestParseDirectoryLinks 目录解析：只收同主机/同前缀的镜像后缀链接。
func TestParseDirectoryLinks(t *testing.T) {
	base := "https://mirrors.example.com/ubuntu-releases/"
	body := `<html><head><title>Index of /ubuntu-releases/</title></head><body>
<a href="../">Parent</a>
<a href="22.04/">22.04/</a>
<a href="ubuntu-22.04.5-live-server-amd64.iso">ubuntu-22.04.5-live-server-amd64.iso</a>
<a href="ubuntu-22.04.5-live-server-arm64.iso">ubuntu-22.04.5-live-server-arm64.iso</a>
<a href="SHA256SUMS">SHA256SUMS</a>
<a href="https://evil.com/x.iso">abs</a>
<a href="/other/path/x.qcow2">cross-prefix</a>
</body></html>`
	files, _ := parseDirectoryLinks(base, body)
	names := map[string]bool{}
	for _, l := range files {
		names[l.Name] = true
		if !strings.HasPrefix(l.URL, base) {
			t.Errorf("链接越出目录前缀: %s", l.URL)
		}
		if !imageExtRe.MatchString(strings.ToLower(l.Name)) {
			t.Errorf("非镜像后缀混入: %s", l.Name)
		}
	}
	if !names["ubuntu-22.04.5-live-server-amd64.iso"] || !names["ubuntu-22.04.5-live-server-arm64.iso"] {
		t.Fatalf("镜像链接缺失: %v", names)
	}
	if names["SHA256SUMS"] || names["22.04"] {
		t.Fatalf("父目录/非镜像混入: %v", names)
	}
}

// TestParseDirectoryLinksTwoLevel 根页只有版本子目录 → dirs 非空、files 空。
func TestParseDirectoryLinksTwoLevel(t *testing.T) {
	base := "https://releases.ubuntu.com/"
	body := `<a href="noble/">noble/</a><a href="jammy/">jammy/</a><a href="index.html">idx</a>`
	files, dirs := parseDirectoryLinks(base, body)
	if len(files) != 0 {
		t.Fatalf("根页不应有镜像: %v", files)
	}
	if len(dirs) != 2 {
		t.Fatalf("子目录数 %d", len(dirs))
	}
	for _, d := range dirs {
		if !strings.HasPrefix(d.URL, base) || !strings.HasSuffix(d.URL, "/") {
			t.Fatalf("子目录 URL 异常: %s", d.URL)
		}
	}
}

// TestImageVersionFromName 版本提取。
func TestImageVersionFromName(t *testing.T) {
	if v := imageVersionFromName("ubuntu-22.04.5-live-server-amd64.iso"); v != "22.04.5" {
		t.Fatalf("version = %q", v)
	}
	if v := imageVersionFromName("win2022-20260101.qcow2"); v != "20260101" {
		t.Fatalf("version = %q", v)
	}
	if imageVersionFromName("no-version") == "" {
		t.Fatal("缺省版本不应为空")
	}
}

// TestImageSyncWorkerIdleRound 无事件时零写入。
func TestImageSyncWorkerIdleRound(t *testing.T) {
	steps := []sqlStep{
		{contains: "set_config", affected: 1},
		{query: true, contains: "UPDATE kvmcloud_core.outbox_events", rows: [][]driver.Value{}},
	}
	api, script, _ := testAPI(t, steps)
	if err := api.runImageSyncOnce(context.Background(), discardLogger{}); err != nil {
		t.Fatalf("idle round: %v", err)
	}
	if len(script.steps) != 0 {
		t.Fatalf("空闲轮仍有未消费步骤: %d", len(script.steps))
	}
}

// TestImageSyncWorkerClaimAndFinish 全链一轮：claim → source 不存在 → failed 收敛。
func TestImageSyncWorkerClaimAndFinish(t *testing.T) {
	steps := []sqlStep{
		{contains: "set_config", affected: 1}, // runOnce: node GUC
		{query: true, contains: "UPDATE kvmcloud_core.outbox_events", rows: [][]driver.Value{{
			"aaa00000-0000-4000-8000-000000000001", testTenant.String(),
			"bbb00000-0000-4000-8000-000000000002", []byte(`{"source_id":"ccc00000-0000-4000-8000-000000000003"}`),
		}}},
		// syncImageSource：先绑定租户 GUC（RLS 需要），再查源 → 不存在 → 失败
		{contains: "set_config", affected: 1},
		{query: true, contains: "FROM kvmcloud_core.image_sources", rows: [][]driver.Value{}},
		// finish: node GUC + publish + tenant GUC + task failed
		{contains: "set_config", affected: 1},
		{contains: "UPDATE kvmcloud_core.outbox_events SET published_at", affected: 1},
		{contains: "set_config", affected: 1},
		{contains: "UPDATE kvmcloud_core.tasks", affected: 1},
	}
	api, script, _ := testAPI(t, steps)
	if err := api.runImageSyncOnce(context.Background(), discardLogger{}); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if len(script.steps) != 0 {
		t.Fatalf("仍有 %d 条语句未消费", len(script.steps))
	}
}

// TestSyncImageSourceAllowlistEnforced 目录拉取的 allowlist/DNS 闸门。
func TestSyncImageSourceAllowlistEnforced(t *testing.T) {
	api, _, _ := testAPI(t, nil)
	if _, err := api.fetchDirectory(context.Background(),
		"https://not-allowed.example.com/dir/", []string{"mirrors.example.com"}); err == nil {
		t.Fatal("allowlist 外主机应被拒绝")
	}
}

// TestSyncEndpointRequiresImagesWrite 同步端点的鉴权。
func TestSyncEndpointRequiresImagesWrite(t *testing.T) {
	api, _, _ := testAPI(t, nil, "images:read") // 缺 images:write
	w := requestAPI(api, http.MethodPost, "/api/v1/image-sources/"+testImage.String()+"/sync",
		"{}", "99990000-0000-4000-8000-000000000001")
	if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
		t.Fatalf("缺 images:write 应 403/404，得到 %d: %s", w.Code, w.Body.String())
	}
}

// TestParseChecksums SHA256SUMS 解析（GNU 格式：hash + 空格 + name，可带 * 前缀）。
func TestParseChecksums(t *testing.T) {
	body := "0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9  ubuntu-24.04.iso\n" +
		"1111222233334444555566667777888899990000111122223333444455556666 *win.qcow2\n" +
		"bad-line-without-hash\n"
	sums := parseChecksums(body)
	if got := sums["ubuntu-24.04.iso"]; got != "0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9" {
		t.Fatalf("普通行解析失败: %q", got)
	}
	if got := sums["win.qcow2"]; got == "" {
		t.Fatal("星号前缀行解析失败")
	}
	if len(sums) != 2 {
		t.Fatalf("应只解析出 2 行有效摘要，得到 %d", len(sums))
	}
}

// TestSyncImageSourceRejectsUnknownSource source 查不到 → 明确失败（不静默）。
func TestSyncImageSourceRejectsUnknownSource(t *testing.T) {
	steps := []sqlStep{
		{contains: "set_config", affected: 1}, // 绑定 app.tenant_id（RLS）
		{query: true, contains: "FROM kvmcloud_core.image_sources", rows: [][]driver.Value{}},
	}
	api, script, _ := testAPI(t, steps)
	err := api.syncImageSource(context.Background(), testTenant.String(),
		"ccc00000-0000-4000-8000-000000000003")
	if err == nil || !strings.Contains(err.Error(), "source lookup") {
		t.Fatalf("未知 source 应报 lookup 失败: %v", err)
	}
	script.steps = nil
}

// discardLogger slog 接口的最小桩（finishImageSyncTask 只用 Warn/Info）。
type discardLogger struct{}

func (discardLogger) Warn(string, ...any) {}
func (discardLogger) Info(string, ...any) {}
