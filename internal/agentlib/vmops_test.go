package agentlib

// vmops_test.go — 运行时操作入参校验与命令渲染（v0.9.1，不触真机）。

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFindTapMACValidation MAC 格式校验（进入 virsh 参数前必须严格）。
func TestFindTapMACValidation(t *testing.T) {
	p := &Provisioner{R: &FakeRunner{}}
	bad := []string{"zz:zz:zz:zz:zz:zz", "52:54:00:00:00", "52-54-00-00-00-00", "not-a-mac"}
	for _, m := range bad {
		if _, err := p.FindTap("00000000-0000-4000-8000-000000000001", m); err == nil {
			t.Errorf("should reject MAC %q", m)
		}
	}
	// 空 MAC 返回空且无错误（调用方据此报"MAC 缺失"）
	if tap, err := p.FindTap("00000000-0000-4000-8000-000000000001", ""); err != nil || tap != "" {
		t.Fatalf("empty MAC should be no-op: tap=%q err=%v", tap, err)
	}
}

// TestResizeRejectsNonPositive 变配参数必须为正。
func TestResizeRejectsNonPositive(t *testing.T) {
	p := &Provisioner{R: &FakeRunner{}, DataDir: t.TempDir()}
	cases := [][3]int64{{0, 1024, 10}, {2, 0, 10}, {2, 1024, 0}, {-1, 1024, 10}}
	for _, c := range cases {
		if err := p.Resize("vm", c[0], c[1], c[2]); err == nil {
			t.Errorf("should reject %v", c)
		}
	}
}

// TestResetPasswordValidation 用户名/密码字符集与长度校验。
func TestResetPasswordValidation(t *testing.T) {
	p := &Provisioner{R: &FakeRunner{}}
	// 用户名非法
	for _, u := range []string{"", "root; rm -rf /", "-bad", "a b"} {
		if err := p.ResetPassword("vm", u, "pass"); err == nil {
			t.Errorf("should reject username %q", u)
		}
	}
	// 密码含引号/换行
	for _, pw := range []string{`pa"ss`, "pa\\ss", "pa\nss", strings.Repeat("x", 200)} {
		if err := p.ResetPassword("vm", "root", pw); err == nil {
			t.Errorf("should reject password %q", pw)
		}
	}
}

// TestMigrateTargetValidation 只接受 libvirt 连接 URI。
func TestMigrateTargetValidation(t *testing.T) {
	p := &Provisioner{R: &FakeRunner{}}
	bad := []string{"", "ssh://host", "http://host/system", "/tmp/x", "qemu+ssh://"}
	for _, uri := range bad[:4] {
		if err := p.Migrate("vm", uri); err == nil {
			t.Errorf("should reject target %q", uri)
		}
	}
}

func TestMigrateUsesDomainStateForLiveAndOfflineModes(t *testing.T) {
	for _, test := range []struct {
		state string
		mode  string
	}{
		{state: "running", mode: "--live"},
		{state: "shut off", mode: "--offline"},
	} {
		runner := &scriptedRunner{responses: []runResult{
			{out: "kvmcloud-vm"}, {out: ""}, {out: test.state}, {out: ""},
			{out: ""}, {out: "kvmcloud-vm"},
		}}
		p := &Provisioner{R: runner}
		if err := p.Migrate("vm", "qemu+ssh://node-02/system"); err != nil {
			t.Fatalf("state %q migration failed: %v", test.state, err)
		}
		if len(runner.calls) != 6 || !strings.Contains(runner.calls[3], "migrate "+test.mode+" ") {
			t.Fatalf("state %q used unexpected commands: %v", test.state, runner.calls)
		}
	}
}

func TestMigrateRetryRecognizesCompletedMove(t *testing.T) {
	runner := &scriptedRunner{responses: []runResult{{out: ""}, {out: "kvmcloud-vm"}}}
	p := &Provisioner{R: runner}
	if err := p.Migrate("vm", "qemu+ssh://node-02/system"); err != nil {
		t.Fatalf("completed migration retry should succeed: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("completed migration retry ran extra commands: %v", runner.calls)
	}
}

func TestMigrateReturnsUnknownWhenTargetCannotBeVerified(t *testing.T) {
	runner := &scriptedRunner{responses: []runResult{{out: ""}, {err: errors.New("connection failed")}}}
	p := &Provisioner{R: runner}
	err := p.Migrate("vm", "qemu+ssh://node-02/system")
	if !errors.Is(err, ErrMigrationOutcomeUnknown) {
		t.Fatalf("uncertain target state should be marked unknown, got %v", err)
	}
}

type runResult struct {
	out string
	err error
}

type scriptedRunner struct {
	calls     []string
	responses []runResult
}

func (r *scriptedRunner) Run(name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if len(r.responses) == 0 {
		return "", errors.New("unexpected command")
	}
	result := r.responses[0]
	r.responses = r.responses[1:]
	return result.out, result.err
}

// TestVolumeSnapshotNameValidation 快照名白名单（进入 qemu-img 参数）。
func TestVolumeSnapshotNameValidation(t *testing.T) {
	for _, n := range []string{"", "a b", "../etc", "snap;rm", strings.Repeat("x", 80)} {
		if err := VolumeSnapshot("qcow2", "/nonexistent", n); err == nil {
			t.Errorf("should reject snapshot name %q", n)
		}
	}
	// rbd 后端明确不支持（不在白名单）
	if err := VolumeSnapshot("rbd", "pool/img", "snap1"); err == nil ||
		!strings.Contains(err.Error(), "rbd") {
		t.Fatalf("rbd must fail explicitly, got %v", err)
	}
	// 未知后端
	if err := VolumeSnapshot("zfs", "/x", "snap1"); err == nil {
		t.Fatal("unknown backend should fail")
	}
}

// TestValidateIPv4 地址校验。
func TestValidateIPv4(t *testing.T) {
	ok := []string{"192.168.122.10", "10.0.0.1", "38.55.252.16"}
	bad := []string{"", "::1", "2001:db8::1", "999.1.1.1", "abc"}
	for _, ip := range ok {
		if err := ValidateIPv4(ip); err != nil {
			t.Errorf("should accept %q: %v", ip, err)
		}
	}
	for _, ip := range bad {
		if err := ValidateIPv4(ip); err == nil {
			t.Errorf("should reject %q", ip)
		}
	}
}

// TestEgressBytesParse 解析 virsh domstats --interface 输出（多网卡累加）。
func TestEgressBytesParse(t *testing.T) {
	fr := &FakeRunner{Responses: map[string]string{
		"virsh domstats --interface kvmcloud-vm1": "Domain: 'kvmcloud-vm1'\n" +
			"  net.0.name=vnet3\n  net.0.rx.bytes=1000\n  net.0.tx.bytes=2048\n" +
			"  net.1.name=vnet4\n  net.1.rx.bytes=500\n  net.1.tx.bytes=1024\n",
	}}
	p := &Provisioner{R: fr}
	total, err := p.EgressBytes("vm1")
	if err != nil {
		t.Fatal(err)
	}
	if total != 3072 {
		t.Fatalf("want 2048+1024=3072, got %d", total)
	}
}

// TestListDomainsFilter 只返回 kvmcloud-<uuid> 域。
func TestListDomainsFilter(t *testing.T) {
	fr := &FakeRunner{Responses: map[string]string{
		"virsh list --all --name": "kvmcloud-11111111-1111-4111-8111-111111111111\n" +
			"some-other-vm\n\nkvmcloud-not-a-uuid\n",
	}}
	p := &Provisioner{R: fr}
	ids, err := p.ListDomains()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("unexpected ids: %v", ids)
	}
}

func TestPurgeRemovesOnlyUUIDDirectoryUnderDataRoot(t *testing.T) {
	const vmID = "11111111-1111-4111-8111-111111111111"
	dataRoot := t.TempDir()
	vmDir := filepath.Join(dataRoot, "vms", vmID)
	if err := os.MkdirAll(vmDir, 0o700); err != nil {
		t.Fatal(err)
	}
	managedFile := filepath.Join(vmDir, "disk.qcow2")
	if err := os.WriteFile(managedFile, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dataRoot, "keep.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &FakeRunner{Responses: map[string]string{
		"virsh list --all --name": "",
	}}
	p := &Provisioner{R: fake, DataDir: dataRoot}
	if err := p.Purge(vmID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(vmDir); !os.IsNotExist(err) {
		t.Fatalf("managed VM directory should be removed, stat error=%v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("data outside VM directory must remain: %v", err)
	}
}

func TestPurgeRefusesWhenLibvirtCannotConfirmDomainState(t *testing.T) {
	const vmID = "11111111-1111-4111-8111-111111111111"
	dataRoot := t.TempDir()
	vmDir := filepath.Join(dataRoot, "vms", vmID)
	if err := os.MkdirAll(vmDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vmDir, "disk.qcow2"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &FakeRunner{ErrByCmd: map[string]error{
		"virsh list --all --name": os.ErrPermission,
	}}
	p := &Provisioner{R: fake, DataDir: dataRoot}
	if err := p.Purge(vmID); err == nil {
		t.Fatal("purge must fail if libvirt state cannot be verified")
	}
	if _, err := os.Stat(filepath.Join(vmDir, "disk.qcow2")); err != nil {
		t.Fatalf("data must remain when libvirt verification fails: %v", err)
	}
}

func TestPurgeRefusesSymlinkVMDirectory(t *testing.T) {
	const vmID = "11111111-1111-4111-8111-111111111111"
	dataRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataRoot, "vms"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dataRoot, "vms", vmID)
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	p := &Provisioner{R: &FakeRunner{Responses: map[string]string{
		"virsh list --all --name": "",
	}}, DataDir: dataRoot}
	if err := p.Purge(vmID); err == nil {
		t.Fatal("purge must reject a symlink VM path")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("target outside Agent root must remain: %v", err)
	}
}

func TestPurgeWaitsForSuccessfulUndefineBeforeRemovingFiles(t *testing.T) {
	const vmID = "11111111-1111-4111-8111-111111111111"
	dataRoot := t.TempDir()
	vmDir := filepath.Join(dataRoot, "vms", vmID)
	if err := os.MkdirAll(vmDir, 0o700); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(vmDir, "disk.qcow2")
	if err := os.WriteFile(disk, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	dom := DomainName(vmID)
	fake := &sequenceRunner{responses: map[string][]runnerResult{
		"virsh list --all --name": {{out: dom + "\n"}},
		"virsh domstate " + dom:   {{out: "running\n"}, {out: "shut off\n"}},
		"virsh destroy " + dom:    {{out: ""}},
		"virsh undefine " + dom + " --keep-all-storage --keep-nvram": {{err: os.ErrPermission}},
	}}
	p := &Provisioner{R: fake, DataDir: dataRoot}
	if err := p.Purge(vmID); err == nil {
		t.Fatal("purge must fail when undefine fails")
	}
	if _, err := os.Stat(disk); err != nil {
		t.Fatalf("disk must remain if undefine is not confirmed: %v", err)
	}
}

func TestRecycleFailsClosedWhenDomainListCannotBeVerified(t *testing.T) {
	runner := &sequenceRunner{responses: map[string][]runnerResult{
		"virsh list --all --name": {{err: os.ErrPermission}},
	}}
	p := &Provisioner{R: runner}
	if err := p.Recycle("11111111-1111-4111-8111-111111111111"); err == nil {
		t.Fatal("recycle must fail when libvirt domain listing fails")
	}
	if strings.Contains(strings.Join(runner.calls, "\n"), "undefine") {
		t.Fatal("recycle must not undefine a domain when listing failed")
	}
}

func TestRecycleFailsWhenDestroyFails(t *testing.T) {
	const vmID = "11111111-1111-4111-8111-111111111111"
	dom := DomainName(vmID)
	runner := &sequenceRunner{responses: map[string][]runnerResult{
		"virsh list --all --name": {{out: dom + "\n"}},
		"virsh domstate " + dom:   {{out: "running\n"}},
		"virsh destroy " + dom:    {{err: os.ErrPermission}},
	}}
	p := &Provisioner{R: runner}
	if err := p.Recycle(vmID); err == nil {
		t.Fatal("recycle must fail if a running domain could not be stopped")
	}
	if strings.Contains(strings.Join(runner.calls, "\n"), "undefine") {
		t.Fatal("recycle must not undefine a domain after destroy failed")
	}
}

func TestRecycleVerifiesStoppedStateBeforeUndefine(t *testing.T) {
	const vmID = "11111111-1111-4111-8111-111111111111"
	dom := DomainName(vmID)
	runner := &sequenceRunner{responses: map[string][]runnerResult{
		"virsh list --all --name": {{out: dom + "\n"}},
		"virsh domstate " + dom:   {{out: "running\n"}, {out: "shut off\n"}},
		"virsh destroy " + dom:    {{out: ""}},
		"virsh undefine " + dom + " --keep-all-storage --managed-save --nvram": {{out: ""}},
	}}
	p := &Provisioner{R: runner}
	if err := p.Recycle(vmID); err != nil {
		t.Fatalf("recycle should succeed after confirmed shutdown: %v", err)
	}
	if len(runner.calls) != 6 || runner.calls[3] != "virsh domstate "+dom ||
		!strings.HasPrefix(runner.calls[4], "virsh undefine "+dom) ||
		runner.calls[5] != "virsh list --all --name" {
		t.Fatalf("unexpected libvirt sequence: %v", runner.calls)
	}
}

type runnerResult struct {
	out string
	err error
}

type sequenceRunner struct {
	responses map[string][]runnerResult
	calls     []string
}

func (r *sequenceRunner) Run(name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, cmd)
	queue := r.responses[cmd]
	if len(queue) == 0 {
		return "", nil
	}
	result := queue[0]
	r.responses[cmd] = queue[1:]
	return result.out, result.err
}
