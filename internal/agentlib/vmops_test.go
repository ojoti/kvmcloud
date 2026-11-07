package agentlib

// vmops_test.go — 运行时操作入参校验与命令渲染（v0.9.1，不触真机）。

import (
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
