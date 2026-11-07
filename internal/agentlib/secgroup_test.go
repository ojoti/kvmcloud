package agentlib

// secgroup_test.go — 安全组规则渲染回归（v0.9.6）。
//
// 背景：tcp/udp/icmp 分支原先完全没有拼远端地址条件，只有 protocol=any
// 拼了 saddr。于是"仅允许 10.0.0.1/32 访问 22/tcp"生成出来是
// "ip tcp dport 22 accept" —— 任意源地址都能访问，租户以为锁了实际全开。

import (
	"strings"
	"testing"
)

func port(v int) *int { return &v }

func baseRule(proto string) SecGroupRule {
	r := SecGroupRule{Protocol: proto, EtherType: 4, RemoteCIDR: "10.0.0.1/32"}
	if proto == "tcp" || proto == "udp" {
		r.PortFrom = port(22)
		r.PortTo = port(22)
	}
	if proto == "icmp" || proto == "icmpv6" {
		r.ICMPType = port(8)
	}
	return r
}

// TestSecRuleAlwaysIncludesRemoteAddress 四种协议、两个方向都必须带回远端地址。
func TestSecRuleAlwaysIncludesRemoteAddress(t *testing.T) {
	cases := []struct {
		proto   string
		ingress bool
		wantDir string
	}{
		{"tcp", true, "saddr"},
		{"tcp", false, "daddr"},
		{"udp", true, "saddr"},
		{"udp", false, "daddr"},
		{"icmp", true, "saddr"},
		{"icmp", false, "daddr"},
		{"any", true, "saddr"},
		{"any", false, "daddr"},
	}
	for _, c := range cases {
		got, err := secRule(baseRule(c.proto), c.ingress)
		if err != nil {
			t.Errorf("%s ingress=%v: unexpected error %v", c.proto, c.ingress, err)
			continue
		}
		if !strings.Contains(got, c.wantDir+" 10.0.0.1/32") {
			t.Errorf("%s ingress=%v: 缺少 %s 条件（源白名单会失效）: %q",
				c.proto, c.ingress, c.wantDir, got)
		}
	}
}

// TestSecRuleIngressTCPExact 精确断言最常见的"只允许某源访问某端口"。
func TestSecRuleIngressTCPExact(t *testing.T) {
	got, err := secRule(baseRule("tcp"), true)
	if err != nil {
		t.Fatal(err)
	}
	want := "ip saddr 10.0.0.1/32 tcp dport 22"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// TestSecRuleEgressUsesDaddr egress 方向必须匹配目的地址（原实现会写成 saddr）。
func TestSecRuleEgressUsesDaddr(t *testing.T) {
	got, err := secRule(baseRule("tcp"), false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "saddr") {
		t.Fatalf("egress 不应出现 saddr: %q", got)
	}
	want := "ip daddr 10.0.0.1/32 tcp dport 22"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// TestSecRuleIPv6Family IPv6 规则用 ip6 前缀，且地址条件同样存在。
func TestSecRuleIPv6Family(t *testing.T) {
	r := SecGroupRule{Protocol: "tcp", EtherType: 6, RemoteCIDR: "2001:db8::/32",
		PortFrom: port(443), PortTo: port(443)}
	got, err := secRule(r, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "ip6 saddr 2001:db8::/32 tcp dport 443") {
		t.Fatalf("IPv6 规则形态错误: %q", got)
	}
}

// TestSecRuleRejectsBadInput 校验仍然有效（非法 CIDR / 端口 / 族不一致）。
func TestSecRuleRejectsBadInput(t *testing.T) {
	bad := []SecGroupRule{
		{Protocol: "tcp", EtherType: 4, RemoteCIDR: "not-a-cidr", PortFrom: port(1), PortTo: port(1)},
		{Protocol: "tcp", EtherType: 4, RemoteCIDR: "10.0.0.1/32", PortFrom: port(0), PortTo: port(1)},
		{Protocol: "tcp", EtherType: 4, RemoteCIDR: "10.0.0.1/32", PortFrom: port(10), PortTo: port(5)},
		{Protocol: "tcp", EtherType: 6, RemoteCIDR: "10.0.0.1/32", PortFrom: port(1), PortTo: port(1)},
		{Protocol: "bogus", EtherType: 4, RemoteCIDR: "10.0.0.1/32"},
	}
	for i, r := range bad {
		if _, err := secRule(r, true); err == nil {
			t.Errorf("case %d 应报错: %+v", i, r)
		}
	}
}

// TestApplySecurityGroupsEndToEnd 整表渲染：accept 带地址条件，末尾 drop 兜底。
func TestApplySecurityGroupsEndToEnd(t *testing.T) {
	ing := baseRule("tcp")
	ing.Direction = "ingress"
	out, err := secGroupsRuleset("tap123", []SecGroupRule{ing})
	if err != nil {
		t.Fatal(err)
	}
	// 白名单 accept 必须带 saddr
	if !strings.Contains(out, `oifname "tap123" ip saddr 10.0.0.1/32 tcp dport 22 accept`) {
		t.Fatalf("ingress accept 缺少源地址条件:\n%s", out)
	}
	// 有规则的方向末尾必须 drop
	if !strings.Contains(out, `oifname "tap123" counter drop`) {
		t.Fatalf("缺少 ingress 兜底 drop:\n%s", out)
	}
}

// TestApplySecurityGroupsEgressDaddr egress 整表：daddr + iifname + drop。
func TestApplySecurityGroupsEgressDaddr(t *testing.T) {
	eg := baseRule("tcp")
	eg.Direction = "egress"
	out, err := secGroupsRuleset("tap123", []SecGroupRule{eg})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `iifname "tap123" ip daddr 10.0.0.1/32 tcp dport 22 accept`) {
		t.Fatalf("egress accept 缺少目的地址条件:\n%s", out)
	}
	if !strings.Contains(out, `iifname "tap123" counter drop`) {
		t.Fatalf("缺少 egress 兜底 drop:\n%s", out)
	}
}

// TestApplySecurityGroupsNoRules 无规则 = 全放行（不产生 drop）。
func TestApplySecurityGroupsNoRules(t *testing.T) {
	out, err := secGroupsRuleset("tap123", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "counter drop") {
		t.Fatalf("无规则时不应有 drop:\n%s", out)
	}
	if !strings.Contains(out, `iifname "tap123" ct state established,related accept`) {
		t.Fatalf("缺少 established 放行:\n%s", out)
	}
}

