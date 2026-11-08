package main

import "testing"

func TestNormalizeAdminPath(t *testing.T) {
	cases := []struct{ in, want string }{
		// 保留大小写（openssl 生成的随机串是混合大小写）
		{"/admin-AQrIDHXC6yOG1gDIZxzlojg7", "/admin-AQrIDHXC6yOG1gDIZxzlojg7"},
		// 无前导斜杠
		{"admin-abcdefghijklmnop1234", "/admin-abcdefghijklmnop1234"},
		// Windows 上 MSYS 把 /admin-x 转成的形态：取最后一段
		{"F:/Git/admin-abcdefghijklmnop1234", "/admin-abcdefghijklmnop1234"},
		// 反斜杠
		{`F:\Git\admin-abcdefghijklmnop1234`, "/admin-abcdefghijklmnop1234"},
	}
	for _, c := range cases {
		if got := normalizeAdminPath(c.in); got != c.want {
			t.Errorf("normalizeAdminPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	// 太短的会被补随机串（长度必须够，且仍然是一个合法前缀）
	short := normalizeAdminPath("/admin")
	if len(short) < 17 {
		t.Errorf("short path should be extended, got %q", short)
	}
	// 危险字符被剔除
	dirty := normalizeAdminPath("/admin-../etc/passwd-abcdefghij")
	if dirty != "/passwd-abcdefghij" {
		t.Errorf("dirty path should keep only last segment, got %q", dirty)
	}
}
