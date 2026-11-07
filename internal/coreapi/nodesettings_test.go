package coreapi

// nodesettings_test.go — 节点网络配置入参校验矩阵（v0.8.0，不触真库）。

import "testing"

func TestNodeNetworkValidation(t *testing.T) {
	cases := []struct {
		name    string
		in      nodeNetworkRequest
		wantOK  bool
		wantField string
	}{
		{
			name:   "nat 正常",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "38.55.252.16", WANIFace: "eth0"},
			wantOK: true,
		},
		{
			name:   "nat 大写 mode 归一",
			in:     nodeNetworkRequest{Mode: "NAT", PublicIP: "38.55.252.16", WANIFace: "eth0"},
			wantOK: true,
		},
		{
			name:   "nat 缺 wan_iface",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "38.55.252.16"},
			wantOK: false, wantField: "wan_iface",
		},
		{
			name:   "非法 mode",
			in:     nodeNetworkRequest{Mode: "gre", PublicIP: "38.55.252.16", WANIFace: "eth0"},
			wantOK: false, wantField: "mode",
		},
		{
			name:   "私网地址拒绝",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "192.168.1.10", WANIFace: "eth0"},
			wantOK: false, wantField: "public_ip",
		},
		{
			name:   "回环拒绝",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "127.0.0.1", WANIFace: "eth0"},
			wantOK: false, wantField: "public_ip",
		},
		{
			name:   "IPv6 拒绝",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "2001:db8::1", WANIFace: "eth0"},
			wantOK: false, wantField: "public_ip",
		},
		{
			name:   "垃圾地址拒绝",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "not-an-ip", WANIFace: "eth0"},
			wantOK: false, wantField: "public_ip",
		},
		{
			name:   "网卡名注入拒绝",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "38.55.252.16", WANIFace: "eth0; rm -rf /"},
			wantOK: false, wantField: "wan_iface",
		},
		{
			name:   "网卡名超长拒绝",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "38.55.252.16", WANIFace: "abcdefghijklmnop"},
			wantOK: false, wantField: "wan_iface",
		},
		{
			name:   "bridge 可不填公网 IP",
			in:     nodeNetworkRequest{Mode: "bridge"},
			wantOK: true,
		},
		{
			name:   "备注超长拒绝",
			in:     nodeNetworkRequest{Mode: "nat", PublicIP: "38.55.252.16", WANIFace: "eth0",
				PublicIPNote: string(make([]byte, 513))},
			wantOK: false, wantField: "description",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := c.in
			field, reason, ok := req.valid()
			if ok != c.wantOK {
				t.Fatalf("ok=%v want %v (field=%q reason=%q)", ok, c.wantOK, field, reason)
			}
			if !ok && c.wantField != "" && field != c.wantField {
				t.Fatalf("field=%q want %q", field, c.wantField)
			}
		})
	}
}

// TestNodeNetworkNormalization 校验通过后应规范化（小写 mode / 去空格 / IP 标准化）。
func TestNodeNetworkNormalization(t *testing.T) {
	req := nodeNetworkRequest{Mode: " NAT ", PublicIP: " 38.55.252.16 ",
		WANIFace: " ETH0 "}
	if _, _, ok := req.valid(); !ok {
		t.Fatal("should be valid")
	}
	if req.Mode != "nat" || req.PublicIP != "38.55.252.16" || req.WANIFace != "eth0" {
		t.Fatalf("normalization failed: %+v", req)
	}
}

// TestNodeIfaceRegexParity 与 agentlib.ValidateIface 的接受集合保持一致
// （nft 渲染前的最终校验在 Agent 侧；两侧不一致会导致保存成功但下发失败）。
// 正则：^[a-z0-9][a-z0-9._-]{0,14}$（首字符字母或数字，总长 1..15）。
func TestNodeIfaceRegexParity(t *testing.T) {
	accepted := []string{"eth0", "enp3s0", "eth0.100", "br_0", "a", "0eth"}
	rejected := []string{"", "ETH0", "eth0 x", "eth0;x", "abcdefghijklmnop", "eth0/x", "eth:\t"}
	for _, s := range accepted {
		if !nodeIfaceRe.MatchString(s) {
			t.Errorf("should accept iface %q", s)
		}
	}
	for _, s := range rejected {
		if nodeIfaceRe.MatchString(s) {
			t.Errorf("should reject iface %q", s)
		}
	}
}
