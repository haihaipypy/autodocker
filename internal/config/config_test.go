package config

import (
	"fmt"
	"testing"
)

// 飞牛应用审核要求不得监听公网 IPv6：ListenAddr 固定返回纯 IPv4 通配地址。
func TestListenAddrIsIPv4Only(t *testing.T) {
	for _, port := range []int{19999, 17777} {
		c := &Config{Port: port}
		want := fmt.Sprintf("0.0.0.0:%d", port)
		if got := c.ListenAddr(); got != want {
			t.Errorf("ListenAddr = %q，期望 %q", got, want)
		}
	}
}

func TestNormalizeGatewayPrefix(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"/", ""},
		{"/app/Autodocker", "/app/Autodocker"},
		{"/app/Autodocker/", "/app/Autodocker"},
		{"app/Autodocker/", "/app/Autodocker"},
		{"  /app/Autodocker/  ", "/app/Autodocker"},
	}
	for _, c := range cases {
		if got := normalizeGatewayPrefix(c.in); got != c.want {
			t.Errorf("normalizeGatewayPrefix(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}
