package agentlib

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestImagePipelineSkipsConvertForQcow2Source 下载文件本身已是 qcow2 时不得再包一层。
//
// 真实事故（v1.1.1）：Ubuntu cloud image 的 *.img 内容是 qcow2，源站列表却标 raw。
// 按 raw 转换会把整个 qcow2 文件当成裸盘再包一层 → 虚拟盘里没有文件系统，
// 域能启动但永远拿不到 IP。这里锁定"探测到 qcow2 就跳过转换"的行为。
func TestImagePipelineSkipsConvertForQcow2Source(t *testing.T) {
	image := []byte("QFI\xfb pretend qcow2")
	spec := testImageSpec()
	spec.Format = "raw" // 源站声明错误：实际是 qcow2
	spec.SHA256 = sha256Hex(image)
	runner := &imagePipelineTestRunner{image: image, format: "qcow2"}
	dir := t.TempDir()
	ip := &ImagePipeline{R: runner, DataDir: dir, LookupIPAddr: publicDNS}

	path, err := ip.Prepare(spec)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	joined := strings.Join(runner.calls, "\n")
	if strings.Contains(joined, "qemu-img convert") {
		t.Fatalf("已是 qcow2 不应再转换:\n%s", joined)
	}
	// 内容必须原样保留（不是被包了一层的产物）
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(image) {
		t.Fatalf("artifact content changed: %q", got)
	}
	// 不应残留 .partial
	if _, err := os.Stat(path + partialSuffix); err == nil {
		t.Fatal(".partial 应已清理")
	}
}

// TestImagePipelineArtifactNameUsesLocalImageID 命名规则回归。
func TestImagePipelineArtifactNameUsesLocalImageID(t *testing.T) {
	image := []byte("x")
	spec := testImageSpec()
	spec.LocalImageID = uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb").String()
	spec.SHA256 = sha256Hex(image)
	runner := &imagePipelineTestRunner{image: image, format: "qcow2"}
	dir := t.TempDir()
	ip := &ImagePipeline{R: runner, DataDir: dir, LookupIPAddr: publicDNS}
	path, err := ip.Prepare(spec)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	want := filepath.Join(dir, spec.LocalImageID+".qcow2")
	if path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
}
