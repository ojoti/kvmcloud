package coredb

// migrate_ddl_test.go — 迁移脚本可读性自检（不触真库）。

import (
	"os"
	"strings"
	"testing"
)

// TestAllDDLFilesReadableEveryFileMustExist 每个迁移文件都必须能被单独读取。
//
// 回归背景（v0.9.4）：存量库升级路径曾写
//
//	ddl.ReadFile("009_network_align.sql 010_platform_read.sql")
//
// ——把两个文件名拼成一个参数，embed.FS 找不到该文件，导致每次启动都报
// "file does not exist" 并中断升级分支（010 平台只读策略永远不执行）。
// 这里逐文件校验，任何拼接/笔误都会立刻失败。
func TestAllDDLFilesReadableEveryFileMustExist(t *testing.T) {
	files := []string{
		"001_schema.sql", "002_roles.sql", "003_images.sql",
		"004_worker_grants.sql", "005_console_settings.sql", "006_identity.sql",
		"007_api_keys.sql", "008_node_network.sql", "009_network_align.sql",
		"010_platform_read.sql", "011_node_credentials.sql",
		"012_topup_integrity.sql", "013_recycle_purge.sql",
		"014_node_local_images.sql",
	}
	for _, f := range files {
		b, err := ddl.ReadFile(f)
		if err != nil {
			t.Errorf("migration file not readable: %s: %v", f, err)
			continue
		}
		if len(b) == 0 {
			t.Errorf("migration file is empty: %s", f)
		}
	}
}

// TestDDLFileNamesContainNoSpaces 防止再次把多个文件名拼进一个参数。
func TestDDLFileNamesContainNoSpaces(t *testing.T) {
	entries, err := ddl.ReadDir(".")
	if err != nil {
		t.Fatalf("read ddl dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		for _, r := range name {
			if r == ' ' || r == '\t' {
				t.Errorf("migration file name contains whitespace: %q", name)
			}
		}
	}
}

// TestEmbedCoversAllDiskMigrations embed FS 必须包含磁盘上的全部迁移文件。
//
// 回归背景（v0.9.6）：新增 012_topup_integrity.sql 时改了 ReadFile 调用
// 却漏改 //go:embed 指令 —— 编译通过、本地单测全绿（embed FS 里没有该文件，
// 硬编码列表测试也发现不了"磁盘上有但 embed 没有"），部署后存量升级路径
// 报 "file does not exist"，迁移失败但被降级挂载掩盖（core_api 仍 mounted）。
// 这里以磁盘目录为基准对比 embed FS，任何遗漏立刻失败。
func TestEmbedCoversAllDiskMigrations(t *testing.T) {
	disk, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	want := map[string]bool{}
	for _, e := range disk {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			want[e.Name()] = true
		}
	}
	if len(want) == 0 {
		// 独立编译的测试二进制（go test -c 后拷走运行）不在包目录内，
		// 没有磁盘基准 —— 本检查由仓库内 `go test ./internal/coredb/` 强制执行。
		t.Skip("not running from package dir (compiled binary); disk baseline unavailable")
	}
	embedded, err := ddl.ReadDir(".")
	if err != nil {
		t.Fatalf("read embed fs: %v", err)
	}
	got := map[string]bool{}
	for _, e := range embedded {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			got[e.Name()] = true
		}
	}
	for name := range want {
		if !got[name] {
			t.Errorf("迁移文件 %s 在磁盘上但不在 //go:embed 指令里 —— 部署后 ReadFile 会报 file does not exist", name)
		}
	}
	for name := range got {
		if !want[name] {
			t.Errorf("embed FS 里的 %s 不在磁盘上（陈旧产物？）", name)
		}
	}
}

func TestRecyclePurgeMigrationIsOneTimeAndNodeScoped(t *testing.T) {
	sqlText, err := ddl.ReadFile("013_recycle_purge.sql")
	if err != nil {
		t.Fatal(err)
	}
	script := string(sqlText)
	for _, required := range []string{
		"migration.013_recycle_purge",
		"CREATE POLICY command_worker_node_scope",
		"AS RESTRICTIVE FOR ALL TO kvmcloud_core_command_worker",
		"node_id = nullif(current_setting('app.node_id', true), '')::uuid",
		"command_worker_node_public_ips",
		"command_worker_node_vm_nics",
		"command_worker_node_port_forwardings",
	} {
		if !strings.Contains(script, required) {
			t.Errorf("recycle purge migration missing %q", required)
		}
	}
	if strings.Contains(script, "OR tenant_id = nullif(current_setting('app.tenant_id'") {
		t.Fatal("worker VM scope must not permit tenant-only access")
	}
}
