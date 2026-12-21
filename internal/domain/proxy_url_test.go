package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestParseStrictProxyURL(t *testing.T) {
	if pu, err := ParseStrictProxyURL("   "); err != nil || pu != nil {
		t.Fatalf("空白代理应返回 (nil, nil)，实际 pu=%v err=%v", pu, err)
	}

	pu, err := ParseStrictProxyURL("user:pa%23ss@proxy.example.test:7890")
	if err != nil || pu == nil {
		t.Fatalf("已编码 %%23 代理应解析成功: pu=%v err=%v", pu, err)
	}
	if pu.Host != "proxy.example.test:7890" {
		t.Fatalf("Host 不符预期: got=%q", pu.Host)
	}
	if pass, ok := pu.User.Password(); !ok || pass != "pa#ss" {
		t.Fatalf("解码后密码不符预期: ok=%v pass=%q", ok, pass)
	}

	for _, bad := range []string{
		"http://user:pa#ss@proxy.example.test:7890",
		"http://proxy.example.test:7890#frag",
		"http://",
		"socks5://",
		"http://:7890",
		"ftp://proxy.example.test:21",
	} {
		got, gerr := ParseStrictProxyURL(bad)
		if gerr == nil || got != nil || !errors.Is(gerr, ErrInvalidProxyURL) {
			t.Errorf("ParseStrictProxyURL(%q) 应返回 ErrInvalidProxyURL，实际 pu=%v err=%v", bad, got, gerr)
		}
		if gerr != nil && strings.Contains(gerr.Error(), "pa#ss") {
			t.Errorf("错误消息不得泄露密码: %s", gerr.Error())
		}
	}
}
