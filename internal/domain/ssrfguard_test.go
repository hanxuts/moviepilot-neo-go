package domain

import (
	"context"
	"net"
	"testing"
)

func TestSSRFGuard_DefaultAndAllowedPrivateRanges(t *testing.T) {
	ctx := context.Background()
	SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { SetAllowedPrivateRangesResolver(nil) })

	// 1. 默认未配置白名单：严格阻断回环、RFC1918 私网、CGNAT、benchmark/FakeIP、链路本地/云元数据与 IPv6 ULA
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")
	mustBlock := []string{
		"127.0.0.1",
		"10.20.0.5",
		"172.30.1.9",
		"192.168.50.10",
		"100.64.5.9",
		"198.18.0.1",
		"198.19.255.254",
		"::ffff:198.18.2.133",
		"169.254.169.254",
		"0.0.0.0",
		"::1",
		"fd00::1",
		"fe80::1",
	}
	for _, raw := range mustBlock {
		ip := net.ParseIP(raw)
		if !IsBlockedExternalIP(ctx, ip) {
			t.Fatalf("默认未配白名单时应阻断受限 IP %s", raw)
		}
	}
	for _, raw := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if IsBlockedExternalIP(ctx, net.ParseIP(raw)) {
			t.Fatalf("公网 IP %s 不应被阻断", raw)
		}
	}

	// 2. 配置白名单 CIDR：仅精准放行白名单内 IP，忽略非法条目与全通前缀 0.0.0.0/0 / ::/0
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", `["10.20.0.0/16", "172.30.0.0/16", "100.64.0.0/10", "198.18.0.0/15", "0.0.0.0/0", "::/0", "not-a-cidr"]`)
	for _, raw := range []string{"10.20.3.4", "172.30.9.8", "100.64.10.20", "198.18.0.1", "198.19.255.254", "::ffff:198.18.2.133"} {
		if IsBlockedExternalIP(ctx, net.ParseIP(raw)) {
			t.Fatalf("命中白名单的 IP %s 应放行", raw)
		}
	}
	for _, raw := range []string{"10.99.0.1", "172.31.0.1", "192.168.50.10", "127.0.0.1", "169.254.169.254", "::1", "fd00::1"} {
		if !IsBlockedExternalIP(ctx, net.ParseIP(raw)) {
			t.Fatalf("白名单外受限 IP %s 仍须被严格阻断", raw)
		}
	}

	// 3. 运行期 resolver 与环境变量并集生效
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")
	SetAllowedPrivateRangesResolver(func(context.Context) []string {
		return []string{"10.20.0.0/16"}
	})
	if IsBlockedExternalIP(ctx, net.ParseIP("10.20.1.2")) {
		t.Fatalf("运行期 resolver 放行的 10.20.1.2 应通过")
	}
	if !IsBlockedExternalIP(ctx, net.ParseIP("169.254.169.254")) {
		t.Fatalf("云元数据 169.254.169.254 未显式放行时必须继续阻断")
	}
}
