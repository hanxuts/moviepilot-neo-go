package domain

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
)

var (
	ssrfCGNATPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	ssrfBenchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")

	allowedPrivateRangesMu       sync.RWMutex
	allowedPrivateRangesResolver func(context.Context) []string
)

// SetAllowedPrivateRangesResolver 注入运行期私网/FakeIP 白名单读取器
// （例如读取 systemconfig / app.env 中的 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）。
func SetAllowedPrivateRangesResolver(fn func(context.Context) []string) {
	allowedPrivateRangesMu.Lock()
	allowedPrivateRangesResolver = fn
	allowedPrivateRangesMu.Unlock()
}

// ExtractAllowedPrivateRangeTokens 解析 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES
// （支持 JSON 数组、逗号/分号/空白分隔 CIDR 或字符串切片）。
func ExtractAllowedPrivateRangeTokens(raw any) []string {
	switch v := raw.(type) {
	case nil:
		return nil
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		if strings.HasPrefix(trimmed, "[") {
			var arr []string
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				return ExtractAllowedPrivateRangeTokens(arr)
			}
		}
		fields := strings.FieldsFunc(trimmed, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
		})
		out := make([]string, 0, len(fields))
		for _, f := range fields {
			if s := strings.TrimSpace(strings.Trim(f, `"'`)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func parseAllowedPrivatePrefixes(tokens []string) []netip.Prefix {
	if len(tokens) == 0 {
		return nil
	}
	prefixes := make([]netip.Prefix, 0, len(tokens))
	for _, tok := range tokens {
		s := strings.TrimSpace(tok)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			addr := p.Addr()
			bits := p.Bits()
			if addr.Is4In6() {
				addr = addr.Unmap()
				bits -= 96
			} else {
				addr = addr.Unmap()
			}
			// 拒绝 0.0.0.0/0、::/0 等全通前缀，防止误配导致 SSRF 防护完全失效
			if bits > 0 {
				unmapped := netip.PrefixFrom(addr, bits).Masked()
				if unmapped.IsValid() && unmapped.Bits() > 0 {
					prefixes = append(prefixes, unmapped)
				}
			}
			continue
		}
		if addr, err := netip.ParseAddr(s); err == nil {
			u := addr.Unmap()
			if u.IsValid() {
				prefixes = append(prefixes, netip.PrefixFrom(u, u.BitLen()))
			}
		}
	}
	return prefixes
}

func allowedPrivatePrefixes(ctx context.Context) []netip.Prefix {
	var tokens []string
	if rawEnv := strings.TrimSpace(os.Getenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES")); rawEnv != "" {
		tokens = append(tokens, ExtractAllowedPrivateRangeTokens(rawEnv)...)
	}
	allowedPrivateRangesMu.RLock()
	resolver := allowedPrivateRangesResolver
	allowedPrivateRangesMu.RUnlock()
	if resolver != nil {
		tokens = append(tokens, resolver(ctx)...)
	}
	return parseAllowedPrivatePrefixes(tokens)
}

// IsAllowedPrivateIP 判断 IP 是否命中用户显式配置的 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 白名单。
func IsAllowedPrivateIP(ctx context.Context, ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	for _, p := range allowedPrivatePrefixes(ctx) {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// IsRestrictedIP 判断 IP 是否属于回环、内网私网、链路本地（含云元数据 169.254.169.254）、CGNAT、benchmark/FakeIP 或未指定地址。
func IsRestrictedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() ||
		ssrfCGNATPrefix.Contains(addr) ||
		ssrfBenchmarkPrefix.Contains(addr) {
		return true
	}
	return false
}

// IsBlockedExternalIP 判断外网请求目标 IP 是否应被 SSRF 策略阻断：
// 默认严格阻断所有受限 IP，仅当显式命中 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 白名单 CIDR 时放行。
func IsBlockedExternalIP(ctx context.Context, ip net.IP) bool {
	return IsRestrictedIP(ip) && !IsAllowedPrivateIP(ctx, ip)
}

// IsNonCanonicalNumericIPv4Host 检测八进制/十六进制/十进制整数等非规范 IPv4 字面量（如 0177.0.0.1、2130706433、0x7f000001、127.1）。
func IsNonCanonicalNumericIPv4Host(lowHost string) bool {
	parts := strings.Split(lowHost, ".")
	if len(parts) == 0 || len(parts) > 4 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		if _, err := strconv.ParseUint(part, 0, 32); err != nil {
			return false
		}
	}
	return true
}
