package coredb

// migrate_ddl_test.go — 迁移脚本可读性自检（不触真库）。

import (
	"testing"
)

// TestAllDDLFilesReadableEveryFileMustExist 每个迁移文件都必须能被单独读取。
//
// 回归背景（v0.9.4）：存量库升级路径曾写
//   ddl.ReadFile("009_network_align.sql 010_platform_read.sql")
// ——把两个文件名拼成一个参数，embed.FS 找不到该文件，导致每次启动都报
// "file does not exist" 并中断升级分支（010 平台只读策略永远不执行）。
// 这里逐文件校验，任何拼接/笔误都会立刻失败。
func TestAllDDLFilesReadableEveryFileMustExist(t *testing.T) {
	files := []string{
		"001_schema.sql", "002_roles.sql", "003_images.sql",
		"004_worker_grants.sql", "005_console_settings.sql", "006_identity.sql",
		"007_api_keys.sql", "008_node_network.sql", "009_network_align.sql",
		"010_platform_read.sql",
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
