package coreapi

// pgtextarray_test.go — Postgres text[] 字面量解析回归（v0.9.7）。
//
// 背景：pgx 把 text[] 扫进 []byte 得到 "{mirrors.aliyun.com}"（不是 JSON），
// 原实现用 json.Unmarshal 解码 → 恒失败 → AllowDomains 空 →
// Agent 侧 M-09 白名单把**所有**镜像下载拒掉（"不在源 allowlist 内"）。

import (
	"strings"
	"testing"
)

func TestPGTextArrayParsesLiteral(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`{mirrors.aliyun.com}`, []string{"mirrors.aliyun.com"}},
		{`{a.com,b.com}`, []string{"a.com", "b.com"}},
		{`{"a.com","b.com"}`, []string{"a.com", "b.com"}},
		{`{}`, nil},
		{``, nil},
		{`["a.com","b.com"]`, []string{"a.com", "b.com"}}, // JSON 兼容
		{`garbage`, nil},
	}
	for _, c := range cases {
		got := pgTextArray([]byte(c.in))
		if len(got) != len(c.want) {
			t.Errorf("pgTextArray(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("pgTextArray(%q)[%d] = %q, want %q", c.in, i, got[i], c.want[i])
			}
		}
	}
}

// TestPGTextArrayFeedsAllowlist 解析结果必须能通过 Agent 侧的白名单比较语义。
func TestPGTextArrayFeedsAllowlist(t *testing.T) {
	allow := pgTextArray([]byte(`{mirrors.aliyun.com,mirrors.tuna.tsinghua.edu.cn}`))
	host := "mirrors.aliyun.com"
	found := false
	for _, d := range allow {
		if strings.EqualFold(host, strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")) {
			found = true
		}
	}
	if !found {
		t.Fatalf("allowlist 未命中 %q: %v", host, allow)
	}
}
