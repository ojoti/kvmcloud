package agentlib

// provision_guard_test.go — Agent 侧 payload 白名单与域 XML 转义回归（v0.9.6，C-03）。

import (
	"runtime"
	"strings"
	"testing"
)

func validSpec() ProvisionSpec {
	return ProvisionSpec{VMID: "11111111-2222-4333-8444-555555555555", Name: "web-01",
		VCPUs: 2, MemMB: 2048, DiskGB: 20}
}

// TestProvisionSpecValidateAcceptsValid 合法规格通过。
func TestProvisionSpecValidateAcceptsValid(t *testing.T) {
	if err := validSpec().validate(); err != nil {
		t.Fatalf("合法 spec 被拒: %v", err)
	}
	// 可选字段全带上的形态
	s := validSpec()
	s.MAC = "52:54:00:ab:cd:ef"
	s.Bridge = "virbr0"
	s.PrivateIPv4 = "192.168.122.10"
	s.ImagePath = "/var/lib/kvmcloud/images/ubuntu.qcow2"
	if err := s.validate(); err != nil {
		t.Fatalf("带可选字段的合法 spec 被拒: %v", err)
	}
}

func TestProvisionRejectsInvalidSubnetBeforeDomainOperations(t *testing.T) {
	for _, tc := range []struct{ ip, cidr string }{
		{"", "10.0.0.0/24"},
		{"10.0.0.10", "invalid"},
		{"10.0.0.10", "10.0.0.128/25"},
		{"10.0.0.10", "10.0.0.7/24"},
		{"10.0.0.128", "10.0.0.128/25"},
		{"10.0.0.129", "10.0.0.128/25"},
		{"10.0.0.255", "10.0.0.128/25"},
		{"::ffff:10.0.0.10", "10.0.0.0/24"},
	} {
		s := validSpec()
		s.PrivateIPv4, s.PrivateCIDR = tc.ip, tc.cidr
		r := &FakeRunner{}
		if err := (&Provisioner{R: r}).Provision(s); err == nil || len(r.Calls) > 0 {
			t.Errorf("expected early rejection for %+v, err=%v calls=%v", tc, err, r.Calls)
		}
	}
}

// TestProvisionSpecValidateRejects 注入面逐一拒绝。
func TestProvisionSpecValidateRejects(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*ProvisionSpec)
	}{
		{"vmid 非法", func(s *ProvisionSpec) { s.VMID = "../../etc" }},
		{"vmid 空", func(s *ProvisionSpec) { s.VMID = "" }},
		{"name 注入 XML", func(s *ProvisionSpec) { s.Name = `x"/><hook/>` }},
		{"name 空格", func(s *ProvisionSpec) { s.Name = "a b" }},
		{"name 超长", func(s *ProvisionSpec) { s.Name = strings.Repeat("a", 65) }},
		{"vcpus 越界", func(s *ProvisionSpec) { s.VCPUs = 100000 }},
		{"mem 越界", func(s *ProvisionSpec) { s.MemMB = 1 << 30 }},
		{"disk 零", func(s *ProvisionSpec) { s.DiskGB = 0 }},
		{"mac 非法", func(s *ProvisionSpec) { s.MAC = "not-a-mac" }},
		{"bridge 注入", func(s *ProvisionSpec) { s.Bridge = `virbr0'/?x` }},
		{"ipv4 非法", func(s *ProvisionSpec) { s.PrivateIPv4 = "999.1.1.1" }},
		{"min>max", func(s *ProvisionSpec) { s.MinKbps = 2000; s.MaxKbps = 1000 }},
	}
	for _, c := range cases {
		s := validSpec()
		c.mut(&s)
		if err := s.validate(); err == nil {
			t.Errorf("%s: 应被拒绝", c.name)
		}
	}
}

// TestBuildDomainXMLEscapes 用户可控字段进 XML 必须被转义。
func TestBuildDomainXMLEscapes(t *testing.T) {
	spec := validSpec()
	spec.Name = `web"01<svg&onload>` // 即使绕过白名单（纵深场景）
	xml := buildDomainXML(DomainName(spec.VMID), spec, "/vms/x/disk.qcow2", "virbr0", "/usr/bin/qemu", "x86_64")
	if strings.Contains(xml, `web"01<svg&onload>`) {
		t.Fatalf("用户输入未转义直接进了域 XML:\n%s", xml)
	}
	if !strings.Contains(xml, "web&quot;01&lt;svg&amp;onload&gt;") {
		t.Fatalf("转义形态不符:\n%s", xml)
	}
	// 路径与 bridge 也要转义
	xml2 := buildDomainXML(DomainName(spec.VMID), validSpec(),
		`/vms/x"y/disk.qcow2`, `br'0`, "/usr/bin/qemu", "x86_64")
	if strings.Contains(xml2, `"y/disk`) || strings.Contains(xml2, `br'0"`) {
		t.Fatalf("路径/bridge 未转义:\n%s", xml2)
	}
}

// TestBaseImagePathRejectsTraversal backing file 不允许相对路径/穿越。
func TestBaseImagePathRejectsTraversal(t *testing.T) {
	p := &Provisioner{R: nil, DataDir: t.TempDir()}
	if err := p.validateBaseImage("../../etc/passwd"); err == nil {
		t.Fatal("相对穿越路径应拒绝")
	}
	// 合法绝对路径：按平台给（Windows 的 IsAbs 需要盘符）
	abs := "/var/lib/kvmcloud/images/base.qcow2"
	if runtime.GOOS == "windows" {
		abs = `C:\var\lib\kvmcloud\images\base.qcow2`
	}
	if err := p.validateBaseImage(abs); err != nil {
		t.Fatalf("合法绝对路径被拒: %v", err)
	}
}
