package agentlib

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scriptRunner 按调用序返回预设输出/错误（virsh domstate/dumpxml 等有状态查询）。
// 注意：FakeRunner/scriptRunner 不产生真实文件副作用；文件系统断言所需的
// disk.qcow2 由测试预先放置（模拟既有 VM 状态）。
type scriptRunner struct {
	calls []string
	outs  map[string]string // "virsh domstate kvmcloud-x" → 输出
	errs  map[string]error
}

func (s *scriptRunner) Run(name string, args ...string) (string, error) {
	joined := name + " " + strings.Join(args, " ")
	s.calls = append(s.calls, joined)
	if err, ok := s.errs[joined]; ok {
		return "", err
	}
	// curl --output <dst>：写出固定内容（配合 fixture 的 SHA256 断言）。
	if name == "curl" {
		for i, a := range args {
			if a == "--output" && i+1 < len(args) {
				if werr := os.WriteFile(args[i+1], []byte(fakeImageBytes), 0o644); werr != nil {
					return "", werr
				}
			}
		}
	}
	return s.outs[joined], nil
}

// fakeImageBytes 假镜像内容（下载桩写出；fixture 的 SHA256 与之对应）。
var fakeImageBytes = []byte("fake-image-bytes-for-tests")

func (s *scriptRunner) count(prefix string) int {
	n := 0
	for _, c := range s.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (s *scriptRunner) has(exact string) bool {
	for _, c := range s.calls {
		if c == exact {
			return true
		}
	}
	return false
}

func reinstallFixture(t *testing.T) (Provisioner, *ImagePipeline, *scriptRunner, ReinstallSpec, string) {
	t.Helper()
	dir := t.TempDir()
	vmDir := filepath.Join(dir, "vms", "aaaa-bbbb")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 既有 VM 状态：旧系统盘存在（脚本 runner 不会替实现创建它）。
	if err := os.WriteFile(filepath.Join(vmDir, "disk.qcow2"), []byte("old-disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &scriptRunner{outs: map[string]string{"virsh domstate kvmcloud-aaaa-bbbb": "shut off"}}
	p := &Provisioner{R: fake, DataDir: dir}
	// DNS 桩：下载主机校验（M-09）会真实解析 allowlist 域名，测试注入公网结果。
	img := &ImagePipeline{R: fake, DataDir: filepath.Join(dir, "images"), LookupIPAddr: publicDNS}
	spec := ReinstallSpec{
		VMID: "aaaa-bbbb",
		Image: ReinstallImageSource{
			URL: "https://mirror.example/images/ubuntu.qcow2", Format: "qcow2", OSType: "linux",
			AllowDomains: []string{"mirror.example"}, Ready: true,
			SHA256: fmt.Sprintf("%x", sha256.Sum256(fakeImageBytes)),
		},
		RootDiskGIB: 20,
	}
	return *p, img, fake, spec, dir
}

// 验收：完整重装链 = domstate → dumpxml → undefine → 镜像管道 → 换盘 → define；
// 成功后备份清理、无 start 调用（域保持 stopped）。
func TestReinstall_HappyPath(t *testing.T) {
	p, img, fake, spec, dir := reinstallFixture(t)
	if err := p.Reinstall(spec, img); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vms", "aaaa-bbbb", "domain.xml")); err != nil {
		t.Fatal("domain.xml not saved")
	}
	if _, err := os.Stat(filepath.Join(dir, "vms", "aaaa-bbbb", "disk.qcow2.bak")); err == nil {
		t.Fatal("backup not cleaned up")
	}
	if fake.count("virsh start") != 0 {
		t.Fatal("reinstall must leave domain stopped")
	}
	if !fake.has("virsh undefine kvmcloud-aaaa-bbbb") {
		t.Fatal("undefine missing")
	}
	if !fake.has("virsh define " + filepath.Join(dir, "vms", "aaaa-bbbb", "domain.xml")) {
		t.Fatal("re-define missing")
	}
}

// 验收：运行中拒绝重装（fencing 前置），且不产生任何写副作用。
func TestReinstall_RefusesRunning(t *testing.T) {
	p, img, fake, spec, _ := reinstallFixture(t)
	fake.outs["virsh domstate kvmcloud-aaaa-bbbb"] = "running"
	if err := p.Reinstall(spec, img); err == nil {
		t.Fatal("want error for running domain")
	}
	if fake.count("virsh undefine") != 0 || fake.count("qemu-img") != 0 {
		t.Fatalf("side effects on refused reinstall: %v", fake.calls)
	}
}

// 验收：undefine 后换盘失败 → 备份盘原路恢复 + 域定义恢复。
func TestReinstall_RestoresOnFailure(t *testing.T) {
	p, img, fake, spec, dir := reinstallFixture(t)
	fake.errs = map[string]error{
		"qemu-img create -f qcow2 -F qcow2 -b " +
			filepath.Join(dir, "images", "reinstall-aaaa-bbbb.qcow2") +
			" " + filepath.Join(dir, "vms", "aaaa-bbbb", "disk.qcow2") + " 20G": os.ErrPermission,
	}
	if err := p.Reinstall(spec, img); err == nil {
		t.Fatal("want error from disk create failure")
	}
	if fake.count("virsh define") == 0 {
		t.Fatal("domain not re-defined after failure")
	}
	// 旧盘从备份原路恢复。
	if _, err := os.Stat(filepath.Join(dir, "vms", "aaaa-bbbb", "disk.qcow2")); err != nil {
		t.Fatal("old disk not restored")
	}
	if _, err := os.Stat(filepath.Join(dir, "vms", "aaaa-bbbb", "disk.qcow2.bak")); err == nil {
		t.Fatal("backup not moved back")
	}
}

// 验收：共享池引用模式（pool_ref）不做网络下载；路径穿越被拒绝。
func TestReinstall_PoolRef(t *testing.T) {
	p, img, fake, spec, dir := reinstallFixture(t)
	spec.Image.URL = ""
	spec.Image.PoolRef = "images/catalog-1234.qcow2"
	// 预置池内镜像（实现按文件存在性校验）。
	poolImg := filepath.Join(dir, "images", "catalog-1234.qcow2")
	if err := os.MkdirAll(filepath.Dir(poolImg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poolImg, []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.Reinstall(spec, img); err != nil {
		t.Fatal(err)
	}
	if fake.count("curl") != 0 {
		t.Fatal("pool_ref mode must not download")
	}

	spec.Image.PoolRef = "../../etc/passwd"
	if err := p.Reinstall(spec, img); err == nil {
		t.Fatal("path traversal must be rejected")
	}
}

// 验收：电源动作映射（hard stop = destroy；acpi stop 等待收敛；非法动作拒绝）。
func TestPowerAction(t *testing.T) {
	fake := &scriptRunner{outs: map[string]string{"virsh domstate kvmcloud-x": "running"}}
	p := &Provisioner{R: fake, DataDir: t.TempDir()}

	if state, err := p.PowerAction("x", "stop", true); err != nil || state != "stopped" {
		t.Fatalf("hard stop: state=%s err=%v", state, err)
	}
	if !fake.has("virsh destroy kvmcloud-x") {
		t.Fatal("hard stop must destroy")
	}
	if _, err := p.PowerAction("x", "pause", false); err == nil {
		t.Fatal("unsupported action must fail")
	}
}
