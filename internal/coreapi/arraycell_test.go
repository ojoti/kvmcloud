package coreapi

// arraycell_test.go — 数组列序列化回归（v0.9.6）。
//
// 背景：pgx 把 text[] 扫进 *any 时给出的是 Postgres 数组字面量字符串
// （"{vms:read,volumes:read}"），不是 []string。前端拿到字符串后调用
// .join() 抛 TypeError，整页白屏 —— 这就是「新增对接密钥后黑屏」。

import (
	"encoding/json"
	"testing"
)

// TestParsePGArrayBasics 常规与带引号元素。
func TestParsePGArrayBasics(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		ok   bool
	}{
		{`{a,b,c}`, []string{"a", "b", "c"}, true},
		{`{}`, []string{}, true},
		{`{vms:read,volumes:read,images:read}`, []string{"vms:read", "volumes:read", "images:read"}, true},
		{`{"a,b",c}`, []string{"a,b", "c"}, true},             // 引号内的逗号
		{`{"say ""hi""",x}`, []string{`say "hi"`, "x"}, true}, // "" 转义
		{`{a\,b,c}`, []string{"a,b", "c"}, true},              // 反斜杠转义
		{`{"unclosed`, nil, false},                            // 引号未闭合
		{`a,b`, nil, false},                                   // 不是数组字面量
		{``, nil, false},
	}
	for _, c := range cases {
		got, ok := parsePGArray(c.in)
		if ok != c.ok {
			t.Errorf("parsePGArray(%q): ok=%v want %v", c.in, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if len(got) != len(c.want) {
			t.Errorf("parsePGArray(%q): got %v want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("parsePGArray(%q)[%d]: got %q want %q", c.in, i, got[i], c.want[i])
			}
		}
	}
}

// TestNormalizeArrayCell 数组列必须产出 JSON 数组，且能被前端 .join 消费。
func TestNormalizeArrayCell(t *testing.T) {
	// 驱动给字符串（pgx 对 text[] 的实际行为）
	v := normalizeCellWithType(`{vms:read,volumes:read}`, true)
	arr, ok := v.([]string)
	if !ok {
		t.Fatalf("数组列应为 []string，得到 %T (%v)", v, v)
	}
	if len(arr) != 2 || arr[0] != "vms:read" {
		t.Fatalf("解析结果不符: %v", arr)
	}

	// JSON 序列化后必须是数组而非字符串
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `["vms:read","volumes:read"]` {
		t.Fatalf("JSON 形态错误: %s", b)
	}

	// 非数组列保持原样
	if got := normalizeCellWithType(`{a,b}`, false); got != `{a,b}` {
		t.Fatalf("非数组列不应被解析: %v", got)
	}
	// NULL 保持 nil
	if got := normalizeCellWithType(nil, true); got != nil {
		t.Fatalf("NULL 应为 nil，得到 %v", got)
	}
	// []byte 形态同样处理
	if got, ok := normalizeCellWithType([]byte(`{x,y}`), true).([]string); !ok || len(got) != 2 {
		t.Fatalf("[]byte 数组列解析失败: %v", normalizeCellWithType([]byte(`{x,y}`), true))
	}
}

// TestOnlySchedulableParam 节点列表的 schedulable 过滤参数解析。
func TestOnlySchedulableParam(t *testing.T) {
	// 直接覆盖参数解析语义（HTTP 层组装在 nodes_readonly.go）
	for _, in := range []string{"1", "true", "TRUE", "yes", " 1 "} {
		if !truthySchedulable(in) {
			t.Errorf("%q 应判为 true", in)
		}
	}
	for _, in := range []string{"", "0", "false", "no", "x"} {
		if truthySchedulable(in) {
			t.Errorf("%q 应判为 false", in)
		}
	}
}
