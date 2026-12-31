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
// 原盘由 fixture 预置，新盘仅在命中指定的临时路径时模拟创建。
type scriptRunner struct {
	calls []string
	outs  map[string]string // "virsh domstate kvmcloud-x" → 输出
	errs  map[string]error
	disk  string
}

func (s *scriptRunner) Run(name string, args ...string) (string, error) {
	joined := name + " " + strings.Join(args, " ")
	s.calls = append(s.calls, joined)
	if err, ok := s.errs[joined]; ok {
		return "", err
	}
	if name == "qemu-img" && len(args) >= 8 && args[0] == "create" && args[7] == s.disk && s.disk != "" {
		return "", os.WriteFile(s.disk, []byte("new-disk"), 0o600)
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

const reinstallVMID = "11111111-2222-4333-8444-555555555555"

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
	vmDir := filepath.Join(dir, "vms", reinstallVMID)
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 既有 VM 状态：旧系统盘存在（脚本 runner 不会替实现创建它）。
	if err := os.WriteFile(filepath.Join(vmDir, "disk.qcow2"), []byte("old-disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &scriptRunner{disk: filepath.Join(vmDir, "disk.qcow2"), outs: map[string]string{
		"virsh domstate " + DomainName(reinstallVMID):                       "shut off",
		"virsh dumpxml " + DomainName(reinstallVMID):                        "<domain/>",
		"qemu-img info --output=json " + filepath.Join(vmDir, "disk.qcow2"): `{"format":"qcow2"}`,
	}}
	p := &Provisioner{R: fake, DataDir: dir}
	// DNS 桩：下载主机校验（M-09）会真实解析 allowlist 域名，测试注入公网结果。
	img := &ImagePipeline{R: fake, DataDir: filepath.Join(dir, "images"), LookupIPAddr: publicDNS}
	spec := ReinstallSpec{
		VMID: reinstallVMID,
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
	if _, err := os.Stat(filepath.Join(dir, "vms", spec.VMID, "domain.xml")); err != nil {
		t.Fatal("domain.xml not saved")
	}
	if _, err := os.Stat(filepath.Join(dir, "vms", spec.VMID, "disk.qcow2.bak")); err == nil {
		t.Fatal("backup not cleaned up")
	}
	if got, err := os.ReadFile(fake.disk); err != nil || string(got) != "new-disk" {
		t.Fatalf("new disk missing: %q, %v", got, err)
	}
	if fake.count("virsh start") != 0 {
		t.Fatal("reinstall must leave domain stopped")
	}
	if !fake.has("virsh undefine " + DomainName(spec.VMID)) {
		t.Fatal("undefine missing")
	}
	if !fake.has("virsh define " + filepath.Join(dir, "vms", spec.VMID, "domain.xml")) {
		t.Fatal("re-define missing")
	}
}

// 验收：运行中拒绝重装（fencing 前置），且不产生任何写副作用。
func TestReinstall_RefusesRunning(t *testing.T) {
	p, img, fake, spec, _ := reinstallFixture(t)
	fake.outs["virsh domstate "+DomainName(spec.VMID)] = "running"
	if err := p.Reinstall(spec, img); err == nil {
		t.Fatal("want error for running domain")
	}
	if fake.count("virsh undefine") != 0 || fake.count("qemu-img") != 0 {
		t.Fatalf("side effects on refused reinstall: %v", fake.calls)
	}
}

func TestReinstallPreservesDiskOnUncertainState(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"backup", "reinstall_backup_pending"},
		{"snapshots", "root_snapshots_exist"},
		{"metadata", "invalid qcow2 disk metadata"},
		{"domain", "查询域状态失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, img, fake, spec, dir := reinstallFixture(t)
			vmDir := filepath.Join(dir, "vms", spec.VMID)
			disk := filepath.Join(vmDir, "disk.qcow2")
			info := "qemu-img info --output=json " + disk
			switch tc.name {
			case "backup":
				if err := os.WriteFile(disk+".bak", []byte("saved-disk"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "snapshots":
				fake.outs[info] = `{"format":"qcow2","snapshots":[{"name":"external"}]}`
			case "metadata":
				fake.outs[info] = `{"format":"raw"}`
			case "domain":
				if err := os.WriteFile(filepath.Join(vmDir, "domain.xml"), []byte("<domain/>"), 0o600); err != nil {
					t.Fatal(err)
				}
				fake.errs = map[string]error{"virsh domstate " + DomainName(spec.VMID): os.ErrPermission}
				fake.outs["virsh list --all --name"] = DomainName(spec.VMID)
			}
			if err := p.Reinstall(spec, img); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %s, got %v", tc.want, err)
			}
			if fake.count("virsh undefine") != 0 || fake.count("qemu-img create") != 0 || fake.count("curl") != 0 {
				t.Fatalf("unexpected mutation: %v", fake.calls)
			}
			if got, err := os.ReadFile(disk); err != nil || string(got) != "old-disk" {
				t.Fatalf("original disk changed: %q, %v", got, err)
			}
			if tc.name == "backup" {
				if got, err := os.ReadFile(disk + ".bak"); err != nil || string(got) != "saved-disk" {
					t.Fatalf("previous backup changed: %q, %v", got, err)
				}
			}
		})
	}
}

// 验收：undefine 后换盘失败 → 备份盘原路恢复 + 域定义恢复。
func TestReinstall_RestoresOnFailure(t *testing.T) {
	p, img, fake, spec, dir := reinstallFixture(t)
	fake.errs = map[string]error{
		"qemu-img create -f qcow2 -F qcow2 -b " +
			filepath.Join(dir, "images", "reinstall-"+spec.VMID+".qcow2") +
			" " + filepath.Join(dir, "vms", spec.VMID, "disk.qcow2") + " 20G": os.ErrPermission,
	}
	if err := p.Reinstall(spec, img); err == nil {
		t.Fatal("want error from disk create failure")
	}
	if fake.count("virsh define") == 0 {
		t.Fatal("domain not re-defined after failure")
	}
	// 旧盘从备份原路恢复。
	if _, err := os.Stat(filepath.Join(dir, "vms", spec.VMID, "disk.qcow2")); err != nil {
		t.Fatal("old disk not restored")
	}
	if _, err := os.Stat(filepath.Join(dir, "vms", spec.VMID, "disk.qcow2.bak")); err == nil {
		t.Fatal("backup not moved back")
	}
}

func TestReinstallChecksDomainAndNewDiskBeforeCommit(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"transient", "vm_not_stopped"},
		{"no output", "managed_root_disk_unavailable"},
		{"cannot redefine", "reinstall_domain_restore_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, img, fake, spec, dir := reinstallFixture(t)
			disk := fake.disk
			switch tc.name {
			case "transient":
				fake.outs["virsh list --all --name"] = DomainName(spec.VMID)
			case "no output":
				fake.disk = ""
			case "cannot redefine":
				fake.errs = map[string]error{"virsh define " + filepath.Join(dir, "vms", spec.VMID, "domain.xml"): os.ErrPermission}
			}
			if err := p.Reinstall(spec, img); err == nil || err.Error() != tc.want {
				t.Fatalf("expected %s, got %v", tc.want, err)
			}
			if got, err := os.ReadFile(disk); err != nil || string(got) != "old-disk" {
				t.Fatalf("old disk not restored: %q, %v", got, err)
			}
			if tc.name == "transient" && fake.count("qemu-img create") != 0 {
				t.Fatal("must not replace a disk while its domain is still listed")
			}
		})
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
