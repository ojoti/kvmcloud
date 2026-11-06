package main

// resolveUIPrefix 单测：生成/持久化/沿用/显式 off 四态。

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveUIPrefix(t *testing.T) {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// 显式配置：原样透传（格式校验在 api 层）。
	t.Setenv("CONTROL_UI_PREFIX", "/my-secret-path")
	if got := resolveUIPrefix(log); got != "/my-secret-path" {
		t.Fatalf("explicit prefix: got %q", got)
	}

	// off：关闭隐身。
	t.Setenv("CONTROL_UI_PREFIX", "off")
	if got := resolveUIPrefix(log); got != "" {
		t.Fatalf("off mode: got %q want empty", got)
	}

	// 自动生成：/kc-<8hex>，持久化 0600，重启沿用。
	os.Unsetenv("CONTROL_UI_PREFIX")
	dir := t.TempDir()
	t.Setenv("KVCLOUD_DATA_DIR", dir)
	p1 := resolveUIPrefix(log)
	if !strings.HasPrefix(p1, "/kc-") || len(p1) != len("/kc-")+8 {
		t.Fatalf("generated prefix shape: %q", p1)
	}
	info, err := os.Stat(filepath.Join(dir, "control-ui-path"))
	if err != nil {
		t.Fatalf("not persisted: %v", err)
	}
	// Windows/Temp 目录不支持 POSIX 位（umask 展开后恒为 0666 类），生产目标为 Linux。
	if runtime.GOOS == "linux" && info.Mode().Perm() != 0o600 {
		t.Fatalf("persisted mode: %v", info.Mode().Perm())
	}
	if p2 := resolveUIPrefix(log); p2 != p1 {
		t.Fatalf("not stable across boots: %q vs %q", p1, p2)
	}

	// 持久化文件损坏 → 重新生成（可用性优先）。
	if err := os.WriteFile(filepath.Join(dir, "control-ui-path"), []byte("garbage\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p3 := resolveUIPrefix(log)
	if p3 == "garbage" || !strings.HasPrefix(p3, "/kc-") {
		t.Fatalf("corrupt file handling: %q", p3)
	}
}
