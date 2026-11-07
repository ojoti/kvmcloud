package agentlib

// nftables_test.go — NAT 规则渲染回归（v0.8.0）：
//   - DNAT / masquerade / 转发放行三链都在；
//   - 动态值全部经过类型校验（协议枚举、端口边界、内网地址、网卡名）；
//   - 声明式重建（flush）与上限保护。

import (
	"strings"
	"testing"
)

// captureRunner 记录 apply 提交的规则文本。
type captureRunner struct {
	last string
	err  error
}

func (c *captureRunner) Run(name string, args ...string) (string, error) {
	if name != "nft" {
		return "", nil
	}
	// 找到 -f 后的文件路径并读出内容由 apply 内部完成；这里通过注入方读取。
	return "", c.err
}

func TestApplyNATRendersAllChains(t *testing.T) {
	a := &NftApplier{ConfDir: t.TempDir()}
	var b strings.Builder
	// 直接复用渲染逻辑：构造与 ApplyNAT 相同的文本（通过 apply 前拦截）。
	mappings := []PortForwarding{
		{Protocol: "tcp", ExternalPort: 8022, InternalPort: 22, InternalIPv4: "192.168.124.10"},
		{Protocol: "udp", ExternalPort: 5353, InternalPort: 53, InternalIPv4: "192.168.124.11"},
	}
	// 用 ApplyNAT 的渲染分支（不实际执行 nft）：改为调用内部渲染函数。
	text, err := renderNAT("eth0", mappings)
	if err != nil {
		t.Fatal(err)
	}
	b.WriteString(text)

	for _, want := range []string{
		"table ip kvmcloud_nat",
		"flush table ip kvmcloud_nat",
		"chain prerouting",
		"type nat hook prerouting priority dstnat",
		"tcp dport 8022 dnat ip to 192.168.124.10:22",
		"udp dport 5353 dnat ip to 192.168.124.11:53",
		"chain postrouting",
		"type nat hook postrouting priority srcnat",
		`oifname "eth0" masquerade`,
		"chain forward",
		"type filter hook forward priority filter",
		"ct state established,related accept",
		`oifname "eth0" accept`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("rendered NAT missing %q\n---\n%s", want, text)
		}
	}
	_ = a
}

func TestApplyNATValidation(t *testing.T) {
	cases := []struct {
		name     string
		iface    string
		mappings []PortForwarding
		wantErr  bool
	}{
		{"bad iface", "ETH0!", nil, true},
		{"empty iface", "", nil, true},
		{"bad protocol", "eth0", []PortForwarding{{Protocol: "sctp", ExternalPort: 1, InternalPort: 1, InternalIPv4: "10.0.0.1"}}, true},
		{"port zero", "eth0", []PortForwarding{{Protocol: "tcp", ExternalPort: 0, InternalPort: 1, InternalIPv4: "10.0.0.1"}}, true},
		{"port over", "eth0", []PortForwarding{{Protocol: "tcp", ExternalPort: 65536, InternalPort: 1, InternalIPv4: "10.0.0.1"}}, true},
		{"ipv6 internal", "eth0", []PortForwarding{{Protocol: "tcp", ExternalPort: 1, InternalPort: 1, InternalIPv4: "::1"}}, true},
		{"garbage ip", "eth0", []PortForwarding{{Protocol: "tcp", ExternalPort: 1, InternalPort: 1, InternalIPv4: "not-an-ip"}}, true},
		{"ok", "eth0", []PortForwarding{{Protocol: "tcp", ExternalPort: 22, InternalPort: 22, InternalIPv4: "10.0.0.1"}}, false},
		{"ok empty mappings", "eth0", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateNATInput(c.iface, c.mappings)
			if (err != nil) != c.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, c.wantErr)
			}
		})
	}
}

func TestApplyNATMappingLimit(t *testing.T) {
	many := make([]PortForwarding, maxNATMappings+1)
	for i := range many {
		many[i] = PortForwarding{Protocol: "tcp", ExternalPort: i + 1,
			InternalPort: i + 1, InternalIPv4: "10.0.0.1"}
	}
	if err := validateNATInput("eth0", many); err == nil {
		t.Fatalf("want limit error for %d mappings", len(many))
	}
}
