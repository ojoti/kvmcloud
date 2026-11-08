package agentlib

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type imagePipelineTestRunner struct {
	calls []string
	image []byte
	// format 下载文件的真实格式（模拟 qemu-img info 的返回）；空 = raw。
	format string
}

func (r *imagePipelineTestRunner) Run(name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if name == "curl" {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--output" {
				return "", os.WriteFile(args[i+1], r.image, 0o600)
			}
		}
	}
	// Prepare 会用 qemu-img info 探测真实格式（决定是否转换）
	if name == "qemu-img" && len(args) > 0 && args[0] == "info" {
		f := r.format
		if f == "" {
			f = "raw"
		}
		return `{"format":"` + f + `","virtual-size":1073741824}`, nil
	}
	if name == "timeout" && len(args) >= 4 && args[2] == "qemu-img" && args[3] == "convert" {
		return "", os.WriteFile(args[len(args)-1], []byte("converted"), 0o600)
	}
	return "", nil
}

func publicDNS(_ context.Context, _ string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
}

func testImageSpec() ImagePullSpec {
	return ImagePullSpec{
		Name: "ubuntu-24.04-lts", Version: "1", Format: "qcow2",
		DownloadURL: "https://mirrors.example.com/ubuntu.qcow2",
		SizeLimit:   1073741824, AllowDomains: []string{"mirrors.example.com"},
	}
}

func TestImagePipelineRejectsBadURL(t *testing.T) {
	ip := &ImagePipeline{R: &imagePipelineTestRunner{}, LookupIPAddr: publicDNS}
	spec := testImageSpec()
	spec.DownloadURL = "http://127.0.0.1/evil.qcow2"
	if _, err := ip.Prepare(spec); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected scheme rejection, got %v", err)
	}
	spec.DownloadURL = "https://evil.example.com/x.qcow2"
	if _, err := ip.Prepare(spec); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected allowlist rejection, got %v", err)
	}
}

func TestImagePipelineRejectsPrivateDNSResult(t *testing.T) {
	ip := &ImagePipeline{
		R: &imagePipelineTestRunner{},
		LookupIPAddr: func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		},
	}
	if _, err := ip.Prepare(testImageSpec()); err == nil || !strings.Contains(err.Error(), "非公网") {
		t.Fatalf("expected private DNS result rejection, got %v", err)
	}
}

func TestImagePipelineRejectsPathTraversal(t *testing.T) {
	ip := &ImagePipeline{R: &imagePipelineTestRunner{}, LookupIPAddr: publicDNS}
	spec := testImageSpec()
	spec.Name = "../etc/shadow"
	if _, err := ip.Prepare(spec); err == nil || !strings.Contains(err.Error(), "规范名") {
		t.Fatalf("expected name rejection, got %v", err)
	}
}

func TestImagePipelineRequiresChecksum(t *testing.T) {
	runner := &imagePipelineTestRunner{image: []byte("image")}
	ip := &ImagePipeline{R: runner, DataDir: t.TempDir(), LookupIPAddr: publicDNS}
	if _, err := ip.Prepare(testImageSpec()); err == nil || !strings.Contains(err.Error(), "缺少可信 SHA256") {
		t.Fatalf("expected missing checksum rejection, got %v", err)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, "qemu-img convert") {
			t.Fatal("image without a trusted checksum must not be converted")
		}
	}
}

func TestImagePipelineWhitelistedCommandSequence(t *testing.T) {
	image := []byte("image")
	digest := sha256.Sum256(image)
	spec := testImageSpec()
	spec.SHA256 = hex.EncodeToString(digest[:])
	runner := &imagePipelineTestRunner{image: image}
	dir := t.TempDir()
	ip := &ImagePipeline{R: runner, DataDir: dir, LookupIPAddr: publicDNS}
	if _, err := ip.Prepare(spec); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	joined := strings.Join(runner.calls, "\n")
	for _, want := range []string{
		"curl --fail --silent --show-error --proto =https --proto-redir =https --resolve mirrors.example.com:443:1.1.1.1",
		"--max-filesize 1073741824",
		"qemu-img convert -f raw -O qcow2",
		"qemu-img check",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing command %q in:\n%s", want, joined)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, spec.Name+".qcow2")); err != nil {
		t.Fatalf("converted image missing: %v", err)
	}
}

func TestImagePipelineUsesLocalImageIDForArtifactName(t *testing.T) {
	image := []byte("image")
	digest := sha256.Sum256(image)
	spec := testImageSpec()
	spec.LocalImageID = uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa").String()
	spec.SHA256 = hex.EncodeToString(digest[:])
	runner := &imagePipelineTestRunner{image: image}
	dir := t.TempDir()
	ip := &ImagePipeline{R: runner, DataDir: dir, LookupIPAddr: publicDNS}

	path, err := ip.Prepare(spec)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	want := filepath.Join(dir, spec.LocalImageID+".qcow2")
	if path != want {
		t.Fatalf("artifact path = %q, want %q", path, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("local image artifact missing: %v", err)
	}
}

// TestDetectInsecureRedirect HTTP 跳转必须被识别为不可下载（安全 + 可诊断）。
func TestDetectInsecureRedirect(t *testing.T) {
	// httptest 提供 http:// 地址；detectInsecureRedirect 用 HEAD 探测第一跳。
	var got *httptest.Server
	got = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://iso-osm.example.com/ubuntu.iso", http.StatusFound)
	}))
	defer got.Close()
	// 直接构造 spec（跳过 checkURL 的 https 校验，单测只验探测逻辑）
	ip := &ImagePipeline{}
	err := ip.detectInsecureRedirect(ImagePullSpec{DownloadURL: got.URL + "/x.iso"})
	if err == nil {
		t.Fatal("http 重定向应被识别")
	}
	if !strings.Contains(err.Error(), "非 HTTPS") {
		t.Fatalf("错误信息应说明降级原因: %v", err)
	}
}

// TestDetectInsecureRedirectNoRedirect 无重定向直接通过。
func TestDetectInsecureRedirectNoRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	ip := &ImagePipeline{}
	if err := ip.detectInsecureRedirect(ImagePullSpec{DownloadURL: srv.URL + "/x.iso"}); err != nil {
		t.Fatalf("无重定向不应报错: %v", err)
	}
}
