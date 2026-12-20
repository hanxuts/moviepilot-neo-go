package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostClient_DistinguishesPolicyDeniedFromAuthForbidden(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mp-sdk-pol-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/sites/fetch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Header.Get(HeaderPluginToken) != "valid-token" {
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonAuth)
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "无效的插件 Scoped Token"})
			return
		}
		w.Header().Set(HeaderHostRejectReason, HostRejectReasonPolicy)
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(APIResponse{
			Success: false,
			Message: "SSRF 安全策略拦截：目标地址 10.20.0.5 属于受限内网/保留网段",
		})
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	// 1. 策略拒绝 -> ErrPolicyBlocked（同时兼容 ErrForbidden），不输出权限/令牌误导文案
	okCli := NewHostClient(sock, "valid-token")
	_, err = okCli.SiteFetch(context.Background(), SiteFetchRequest{SiteID: 1})
	if err == nil {
		t.Fatalf("预期返回策略拒绝错误")
	}
	if !errors.Is(err, ErrPolicyBlocked) {
		t.Fatalf("预期命中 ErrPolicyBlocked，实际=%v", err)
	}
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("向后兼容契约要求仍命中 ErrForbidden，实际=%v", err)
	}
	if strings.Contains(err.Error(), "插件未声明所需权限") || strings.Contains(err.Error(), "令牌无效") {
		t.Fatalf("策略拒绝不应包含权限/令牌误导文案，实际=%q", err.Error())
	}
	if !strings.Contains(err.Error(), "宿主安全策略拒绝访问") || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("策略拒绝应清晰呈现策略原因，实际=%q", err.Error())
	}

	// 2. 令牌无效 -> 纯 ErrForbidden，不命中 ErrPolicyBlocked
	badCli := NewHostClient(sock, "wrong-token")
	_, err = badCli.SiteFetch(context.Background(), SiteFetchRequest{SiteID: 1})
	if !errors.Is(err, ErrForbidden) || errors.Is(err, ErrPolicyBlocked) {
		t.Fatalf("令牌无效时应仅命中 ErrForbidden 而非 ErrPolicyBlocked，实际=%v", err)
	}
	if !strings.Contains(err.Error(), "插件未声明所需权限") {
		t.Fatalf("鉴权失败应保留 ErrForbidden 说明，实际=%q", err.Error())
	}
}
