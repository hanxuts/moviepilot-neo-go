package domain

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrInvalidProxyURL 表示显式代理地址格式无效或存在截断风险，禁止静默降级直连。
var ErrInvalidProxyURL = errors.New("代理地址无效")

// ParseStrictProxyURL 严格解析并校验显式代理 URL（仅允许 http / https / socks5 / socks5h）。
//   - 输入为空白时返回 (nil, nil)，表示未配置显式代理；
//   - 拒绝包含未转义 '#' 或非空 Fragment 的地址（防止密码含 '#' 被 url.Parse 截断为 fragment）；
//   - 拒绝解析失败、缺少主机名或不支持的协议，调用方须 fail-closed 严禁回退直连或环境变量代理；
//   - 错误文案严禁回显原始代理凭据。
func ParseStrictProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	if strings.Contains(s, "#") {
		return nil, fmt.Errorf("%w：包含未转义的 # 字符（若代理密码含 # 请编码为 %%23）", ErrInvalidProxyURL)
	}
	pu, err := url.Parse(s)
	if err != nil || pu == nil {
		return nil, fmt.Errorf("%w：URL 解析失败", ErrInvalidProxyURL)
	}
	if pu.Fragment != "" {
		return nil, fmt.Errorf("%w：不允许包含片段标识（若代理密码含 # 请编码为 %%23）", ErrInvalidProxyURL)
	}
	scheme := strings.ToLower(strings.TrimSpace(pu.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("%w：不支持的代理协议 %q", ErrInvalidProxyURL, scheme)
	}
	if strings.TrimSpace(pu.Host) == "" || strings.TrimSpace(pu.Hostname()) == "" {
		return nil, fmt.Errorf("%w：缺少有效的代理主机名", ErrInvalidProxyURL)
	}
	return pu, nil
}
