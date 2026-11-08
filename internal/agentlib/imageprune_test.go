package agentlib

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneAbnormalImages(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	write := func(name string, size int, age time.Duration) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}

	okImage := write("1b9f3a2c-0000-4000-8000-000000000001.qcow2", 3<<20, 0)
	// 大镜像必须保留：清理策略不设上限，体积本身永远不是删除理由。
	// 这里只造 64MiB（前一版用 3GiB 稀疏文件，在磁盘紧张的 Windows 上会让
	// TempDir 清理失败——测的是"体积不构成删除理由"，不需要真的很大）。
	bigImage := createSparse(t, dir, "1b9f3a2c-0000-4000-8000-000000000009.qcow2", 64<<20)
	tooSmall := write("1b9f3a2c-0000-4000-8000-000000000002.qcow2", 4096, 0)
	empty := write("1b9f3a2c-0000-4000-8000-000000000003.qcow2", 0, 0)
	freshPartial := write("1b9f3a2c-0000-4000-8000-000000000004.qcow2.partial", 2<<20, time.Hour)
	stalePartial := write("1b9f3a2c-0000-4000-8000-000000000005.qcow2.partial", 2<<20, 96*time.Hour)
	other := write("notes.txt", 10, 0)

	report, err := PruneAbnormalImages(dir, now)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}

	removed := map[string]string{}
	for _, f := range report.Removed {
		removed[f.Name] = f.Reason
	}
	wantRemoved := map[string]string{
		filepath.Base(tooSmall):   "too_small",
		filepath.Base(empty):      "empty_file",
		filepath.Base(stalePartial): "stale_partial",
	}
	for name, reason := range wantRemoved {
		if removed[name] != reason {
			t.Errorf("want %s removed as %q, got %q (all: %v)", name, reason, removed[name], removed)
		}
	}
	for _, p := range []string{okImage, bigImage, freshPartial, other} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should be kept: %v", filepath.Base(p), err)
		}
	}
	if report.ReclaimedBytes != int64(4096+0+2<<20) {
		t.Errorf("reclaimed = %d, want %d", report.ReclaimedBytes, int64(4096+2<<20))
	}
}

func TestPruneRejectsUnsafeDir(t *testing.T) {
	// 会删文件的函数：根目录/相对路径/过浅路径必须直接拒绝
	for _, dir := range []string{"/", "", ".", "relative/path", "/var", "/tmp", "/usr"} {
		if _, err := PruneAbnormalImages(dir, time.Now()); err == nil {
			t.Errorf("PruneAbnormalImages(%q) should be refused", dir)
		}
	}
}

func TestPruneAbnormalImagesMissingDir(t *testing.T) {
	report, err := PruneAbnormalImages(filepath.Join(t.TempDir(), "nope"), time.Now())
	if err != nil {
		t.Fatalf("missing dir should be a no-op, got %v", err)
	}
	if !report.Empty() {
		t.Fatalf("expected empty report, got %+v", report)
	}
}

func TestPruneAbnormalImagesSkipsSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "real.qcow2")
	if err := os.WriteFile(outside, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "11111111-1111-4111-8111-111111111111.qcow2")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := PruneAbnormalImages(dir, time.Now()); err != nil {
		t.Fatalf("prune: %v", err)
	}
	// 符号链接本身不能被删，目标文件更不能被删
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("symlink should be kept: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("symlink target must never be removed: %v", err)
	}
}

func TestImagePoolUsage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.qcow2"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.qcow2"), make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	files, bytes, err := ImagePoolUsage(dir)
	if err != nil {
		t.Fatal(err)
	}
	if files != 2 || bytes != 300 {
		t.Fatalf("usage = %d files / %d bytes, want 2/300", files, bytes)
	}
}

// createSparse 造一个指定大小的稀疏文件（不实际占用磁盘，便于测试"大镜像保留"）。
func createSparse(t *testing.T, dir, name string, size int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}
