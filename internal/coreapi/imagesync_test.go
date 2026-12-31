package coreapi

// imagesync_test.go — 镜像源目录同步 worker 的纯函数与流程回归（v0.9.6）。

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestSyncImageDirectory(t *testing.T) {
	const root = "https://mirror.example/cloud/"
	const image = "Rocky-9-GenericCloud.latest.x86_64.qcow2"
	sha := strings.Repeat("a", 64)
	dir := map[string]string{
		root:                   `<a href="9/">9</a><a href="10/">10</a>`,
		root + "10/":           `<a href="ubuntu-24.04-server-cloudimg-arm64.img">arm</a>`,
		root + "9/":            `<a href="` + image + `">cloud</a><a href="missing.raw">missing</a>`,
		root + "10/SHA256SUMS": sha + " *ubuntu-24.04-server-cloudimg-arm64.img",
		root + "9/CHECKSUM":    "SHA256 (" + image + ") = " + sha,
	}
	fetch := func(address string) (string, error) {
		if body, ok := dir[address]; ok {
			return body, nil
		}
		return "", errors.New("not found")
	}
	write := func(name, version, arch, format, address string, sum any) sqlStep {
		return sqlStep{contains: "sha256 = EXCLUDED.sha256", affected: 1, check: func(args []driver.NamedValue) {
			for i, want := range []any{testImage.String(), name, version, arch, format, address, sum} {
				if args[i].Value != want {
					t.Errorf("column %d: got %v, want %v", i, args[i].Value, want)
				}
			}
		}}
	}
	api, script, _ := testAPI(t, []sqlStep{
		{contains: "set_config"},
		write("ubuntu-24.04-server-cloudimg-arm64.img", "24.04", "aarch64", "qcow2", root+"10/ubuntu-24.04-server-cloudimg-arm64.img", sha),
		write(image, "latest", "x86_64", "qcow2", root+"9/"+image, sha),
		write("missing.raw", "latest", "x86_64", "raw", root+"9/missing.raw", nil),
	})
	result, err := api.syncImageDirectory(context.Background(), testTenant.String(), testImage.String(), root, fetch)
	if err != nil || result.Images != 3 || result.Checksums != 2 || script.commits != 1 {
		t.Fatalf("unexpected sync: %+v, %v", result, err)
	}
	dir[root] = `<a href="unsupported-s390x.img">unsupported</a>`
	_, err = api.syncImageDirectory(context.Background(), testTenant.String(), testImage.String(), root, fetch)
	if !errors.Is(err, errSyncEmpty) || script.commits != 1 {
		t.Fatalf("unexpected empty directory: %v", err)
	}
}

func TestCloudSourceListing(t *testing.T) {
	body := `<A HREF='ubuntu-24.04-server-cloudimg-amd64.img'>amd64</A>
	<a href=ubuntu-24.04-server-cloudimg-arm64.img>arm</a>
	<a href="ubuntu-24.04-server-cloudimg-amd64.img">duplicate</a>
	<a href="ubuntu-24.04-server-cloudimg-riscv64.img">unsupported arch</a>
	<a href="image.qcow2.xz">compressed</a><a href="bad+name.img">unsupported name</a>
	<a href="CHECKSUM">checksum</a><a href="file.iso?sort=1">query</a>
	<a href="file.iso#123">fragment</a><a href="8/">8</a>
	<a href="named/">alias</a><a href="9.9/">9</a><a href="10.2/">10</a>`
	files, dirs := parseDirectoryLinks("https://mirror.example/releases/", body)
	if len(files) != 2 || imageFormatFromName(files[0].Name) != "qcow2" || !strings.Contains(files[1].Name, "arm64") {
		t.Fatalf("unexpected cloud files: %+v", files)
	}
	if len(dirs) != 4 || dirs[0].Name != "10.2" || dirs[1].Name != "9.9" || dirs[3].Name != "named" {
		t.Fatalf("unexpected release ordering: %+v", dirs)
	}
	if imageVersionFromName("Rocky-9-GenericCloud.latest.x86_64.qcow2") != "latest" {
		t.Fatal("rolling images need a stable version")
	}
}

func TestRockyChecksums(t *testing.T) {
	sha := strings.Repeat("A", 64)
	sums := parseChecksums("# file size\r\nSHA256 (Rocky-9-GenericCloud.latest.x86_64.qcow2) = " + sha +
		"\r\n" + sha + "  ./ubuntu.img\r\nSHA256 (a.iso) = abc\nSHA256 (path/b.iso) = " + sha +
		"\nSHA512 (c.iso) = " + sha + "\n")
	if len(sums) != 2 || sums["rocky-9-genericcloud.latest.x86_64.qcow2"] != strings.ToLower(sha) ||
		sums["ubuntu.img"] != strings.ToLower(sha) {
		t.Fatalf("unexpected digest list: %v", sums)
	}
	if parseChecksums(sha + "  image.iso\n" + strings.Repeat("b", 64) + "  image.iso")["image.iso"] != "" {
		t.Fatal("conflicting digests must not permit a download")
	}
}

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
	body := `<a href="noble/">noble/</a><a href="22.04/">22.04/</a><a href="index.html">idx</a>`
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

func TestAttachChecksumsOncePerDirectory(t *testing.T) {
	files := []dirLink{
		{Name: "ONE.iso", URL: "https://mirror.example/1/ONE.iso"},
		{Name: "two.iso", URL: "https://mirror.example/1/two.iso"},
		{Name: "one.iso", URL: "https://mirror.example/2/one.iso"},
		{Name: "two.iso", URL: "https://mirror.example/2/two.iso"},
	}
	calls := 0
	attachChecksums(files, func(dir string) map[string]string {
		calls++
		if dir == "https://mirror.example/1/" {
			return map[string]string{"one.iso": strings.Repeat("a", 64)}
		}
		return nil
	})
	if calls != 2 || files[0].SHA256 != strings.Repeat("a", 64) ||
		files[1].SHA256 != "" || files[2].SHA256 != "" || files[3].SHA256 != "" {
		t.Fatalf("calls=%d files=%+v", calls, files)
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
		{contains: "UPDATE kvmcloud_core.tasks", affected: 1, check: func(args []driver.NamedValue) {
			var result syncResult
			if json.Unmarshal(args[2].Value.([]byte), &result) != nil || result.SourceID != "ccc00000-0000-4000-8000-000000000003" ||
				args[1].Value != "failed" || args[3].Value != "image_source_not_found" || strings.Contains(result.Summary, "sql:") {
				t.Errorf("unexpected result: %+v, %v", result, args)
			}
		}},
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
	_, err := api.syncImageSource(context.Background(), testTenant.String(),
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
