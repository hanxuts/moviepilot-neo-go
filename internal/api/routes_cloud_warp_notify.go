package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func (s *Server) registerCloudWarpNotifyRoutes() {
	// /api/v1/cloud/*（115 双通道、移动云盘 139、CloudGuard、离线、分享树转存、STRM 索引/审计、LifeEvent、Emby 删片确认）
	s.mux.HandleFunc("GET /api/v1/cloud/115/avatar", s.requireUserOrResource(s.handleCloud115Avatar))
	s.mux.HandleFunc("GET /api/v1/cloud/139/status", s.RequireAdmin(s.handleCloud139Status))
	s.mux.HandleFunc("POST /api/v1/cloud/139/test", s.RequireInteractiveAdmin(s.handleCloud139Test))
	s.mux.HandleFunc("DELETE /api/v1/cloud/139/auth", s.RequireInteractiveAdmin(s.handleCloud139AuthDelete))
	s.mux.HandleFunc("GET /api/v1/cloud/guard", s.RequireAdmin(s.handleCloudGuard))
	s.mux.HandleFunc("POST /api/v1/cloud/guard/reset", s.RequireInteractiveAdmin(s.handleCloudGuardReset))
	s.mux.HandleFunc("GET /api/v1/cloud/status", s.RequireAdmin(s.handleCloudGuard))
	s.mux.HandleFunc("POST /api/v1/cloud/auth/oauth/url", s.RequireInteractiveAdmin(s.handleCloud115OAuthURL))
	s.mux.HandleFunc("GET /api/v1/cloud/auth/oauth/poll", s.RequireInteractiveAdmin(s.handleCloud115OAuthPoll))
	s.mux.HandleFunc("POST /api/v1/cloud/auth/pkce/qrcode", s.RequireInteractiveAdmin(s.handleCloud115PKCEQR))
	s.mux.HandleFunc("GET /api/v1/cloud/auth/pkce/poll", s.RequireInteractiveAdmin(s.handleCloud115PKCEPoll))
	s.mux.HandleFunc("POST /api/v1/cloud/auth/cookie/qrcode", s.RequireInteractiveAdmin(s.handleCloud115CookieQR))
	s.mux.HandleFunc("GET /api/v1/cloud/auth/cookie/poll", s.RequireInteractiveAdmin(s.handleCloud115CookiePoll))
	s.mux.HandleFunc("POST /api/v1/cloud/auth/cookie/manual", s.RequireInteractiveAdmin(s.handleCloud115CookieManual))
	s.mux.HandleFunc("DELETE /api/v1/cloud/auth/cookie", s.RequireInteractiveAdmin(s.handleCloud115CookieDelete))
	s.mux.HandleFunc("GET /api/v1/cloud/offline/tasks", s.RequireAdmin(s.handleCloudOfflineTasks))
	s.mux.HandleFunc("POST /api/v1/cloud/offline/submit", s.RequireAdmin(s.handleCloudOfflineSubmit))
	s.mux.HandleFunc("POST /api/v1/cloud/offline/tasks/cleanup", s.RequireAdmin(s.handleCloudOfflineCleanup))
	s.mux.HandleFunc("POST /api/v1/cloud/offline/tasks/{id}/retry", s.RequireAdmin(s.handleCloudOfflineRetry))
	s.mux.HandleFunc("DELETE /api/v1/cloud/offline/tasks/{id}", s.RequireAdmin(s.handleCloudOfflineDelete))
	s.mux.HandleFunc("POST /api/v1/cloud/share/tree", s.RequireAdmin(s.handleCloudShareTree))
	s.mux.HandleFunc("POST /api/v1/cloud/share/transfer", s.RequireAdmin(s.handleCloudShareTransfer))
	s.mux.HandleFunc("POST /api/v1/cloud/share/mount", s.RequireAdmin(s.handleCloudShareMount))
	s.mux.HandleFunc("GET /api/v1/cloud/strm/overview", s.RequireAdmin(s.handleCloudStrmOverview))
	s.mux.HandleFunc("GET /api/v1/cloud/strm/records", s.RequireAdmin(s.handleCloudStrmRecords))
	s.mux.HandleFunc("POST /api/v1/cloud/strm/records/action", s.RequireAdmin(s.handleCloudStrmRecordAction))
	s.mux.HandleFunc("POST /api/v1/cloud/strm/mappings", s.RequireAdmin(s.handleCloudStrmSaveMappings))
	s.mux.HandleFunc("POST /api/v1/cloud/strm/generate", s.RequireAdmin(s.handleCloudStrmGenerate))
	s.mux.HandleFunc("GET /api/v1/cloud/strm/generate/status", s.RequireAdmin(s.handleCloudStrmGenerateStatus))
	s.mux.HandleFunc("POST /api/v1/cloud/strm/generate/cancel", s.RequireAdmin(s.handleCloudStrmGenerateCancel))
	s.mux.HandleFunc("POST /api/v1/cloud/strm/rewrite", s.RequireAdmin(s.handleCloudStrmRewrite))
	s.mux.HandleFunc("POST /api/v1/cloud/strm/mediainfo/backfill", s.RequireAdmin(s.handleCloudStrmMediaInfoBackfill))
	s.mux.HandleFunc("GET /api/v1/cloud/strm/audit", s.RequireAdmin(s.handleCloudStrmAudit))
	s.mux.HandleFunc("POST /api/v1/cloud/strm/audit/run", s.RequireAdmin(s.handleCloudStrmAuditRun))
	s.mux.HandleFunc("POST /api/v1/cloud/lifeevent/sync", s.RequireAdmin(s.handleCloudLifeEventSync))
	s.mux.HandleFunc("GET /api/v1/cloud/emby-delete-confirm", s.RequireAdmin(s.handleListEmbyDeleteConfirms))
	s.mux.HandleFunc("POST /api/v1/cloud/emby-delete-confirm/{id}/{action}", s.RequireAdmin(s.handleActionEmbyDeleteConfirm))
	s.mux.HandleFunc("GET /api/v1/cloud/sync-delete/config", s.RequireAdmin(s.handleGetSyncDeleteConfig))
	s.mux.HandleFunc("POST /api/v1/cloud/sync-delete/config", s.RequireInteractiveAdmin(s.handleSaveSyncDeleteConfig))
	s.mux.HandleFunc("GET /api/v1/cloud/sync-delete/scripterx/status", s.RequireAdmin(s.handleScripterXStatus))
	s.mux.HandleFunc("POST /api/v1/cloud/sync-delete/scripterx/setup", s.RequireInteractiveAdmin(s.handleScripterXSetup))
	s.mux.HandleFunc("POST /api/v1/cloud/sync-delete/scripterx/remove", s.RequireInteractiveAdmin(s.handleScripterXRemove))

	// /api/v1/mediaproxy/*（Neo-Warp Emby/Jellyfin 302 反代监控与启停 — 严禁 Plex 反代）
	s.mux.HandleFunc("GET /api/v1/mediaproxy/metrics", s.RequireAdmin(s.handleMediaProxyMetrics))
	s.mux.HandleFunc("GET /api/v1/mediaproxy/status", s.RequireAdmin(s.handleMediaProxyStatus))
	s.mux.HandleFunc("GET /api/v1/mediaproxy/config", s.RequireInteractiveAdmin(s.handleGetMediaProxyConfig))
	s.mux.HandleFunc("POST /api/v1/mediaproxy/config", s.RequireInteractiveAdmin(s.handleSaveMediaProxyConfig))
	s.mux.HandleFunc("POST /api/v1/mediaproxy/start", s.RequireInteractiveAdmin(s.handleStartMediaProxy))
	s.mux.HandleFunc("POST /api/v1/mediaproxy/stop", s.RequireInteractiveAdmin(s.handleStopMediaProxy))

	// 通用 /redirect 302（支持 Disney+/HDR10+ 裸 +/& 双候选解码）
	if s.deps.RedirectHandler != nil {
		s.mux.Handle("/redirect", s.deps.RedirectHandler)
		s.mux.Handle("/redirect/", s.deps.RedirectHandler)
	}

	// /api/v1/message/* & /api/v1/notification/*
	s.mux.HandleFunc("GET /api/v1/message", s.RequireUser(s.handleListMessages))
	s.mux.HandleFunc("GET /api/v1/message/{$}", s.RequireUser(s.handleListMessages))
	s.mux.HandleFunc("GET /api/v1/message/web", s.RequireUser(s.handleListMessages))
	s.mux.HandleFunc("POST /api/v1/message/web", s.RequireUser(s.handlePostWebMessage))
	s.mux.HandleFunc("GET /api/v1/message/notification", s.RequireUser(s.handleGetNotificationMessages))
	s.mux.HandleFunc("POST /api/v1/message/notification/read", s.RequireUser(s.handleMarkNotificationRead))
	s.mux.HandleFunc("DELETE /api/v1/message/notification", s.RequireAdmin(s.handleClearNotificationMessages))
	s.mux.HandleFunc("GET /api/v1/notification/templates", s.RequireAdmin(s.handleListNotificationTemplates))
	s.mux.HandleFunc("POST /api/v1/notification/preview", s.RequireAdmin(s.handlePreviewNotificationTemplate))
	s.mux.HandleFunc("POST /api/v1/notification/test", s.RequireInteractiveAdmin(s.handleNotificationTest))
	s.registerNotificationTemplateRoutes()

	// /api/v1/webhook（支持 Emby 4.10 GET 未编码 +/& 与 POST JSON 删片二次确认 + TG Webhook 回调）
	s.mux.HandleFunc("GET /api/v1/webhook", s.handleWebhook)
	s.mux.HandleFunc("POST /api/v1/webhook", s.handleWebhook)
	s.mux.HandleFunc("GET /api/v1/webhook/{$}", s.handleWebhook)
	s.mux.HandleFunc("POST /api/v1/webhook/{$}", s.handleWebhook)
	s.mux.HandleFunc("POST /api/v1/webhook/telegram", s.handleTelegramWebhook)

	// 接线图片代理 / 外链校验私网白名单（兼容 systemconfig 与 app.env 中的 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）
	if s.deps.Config != nil {
		notify.SetAllowedPrivateRangesResolver(func(ctx context.Context) []string {
			if val, ok := s.deps.Config.GetRuntimeEnv(ctx, "IMAGE_PROXY_ALLOWED_PRIVATE_RANGES"); ok && val != nil {
				return notify.ExtractAllowedPrivateRangeTokens(val)
			}
			if s.deps.Config.Bootstrap != nil {
				if raw := strings.TrimSpace(s.deps.Config.Bootstrap.RawLegacyEnv["IMAGE_PROXY_ALLOWED_PRIVATE_RANGES"]); raw != "" {
					return notify.ExtractAllowedPrivateRangeTokens(raw)
				}
			}
			return nil
		})
	}
}

// ==================== /api/v1/cloud/* ====================

func (s *Server) handleCloudGuard(w http.ResponseWriter, r *http.Request) {
	guard := domain.CloudGuardState{}
	var qosStats cloud115.QoSStats
	hasCookie := false
	hasHealthyCookie := false
	cookieExpired := false
	cookieAuthError := ""
	var cookieAuthFailedAt *time.Time
	hasOpenAPI := false
	activeChannel := "none"
	openapiCooling := false
	openapiTier := 0
	var openapiCooldownEnd *time.Time
	openapiReason := ""
	var channels map[string]cloud115.ChannelGuardStatus
	apiQPS := cloud115.DefaultAPIQPS
	downURLQPS := cloud115.DefaultDownURLQPS
	maxCooldownMin := int(cloud115.DefaultGuardCooldown / time.Minute)
	var account *cloud115.AccountInfo
	if s.deps.Cloud115 != nil {
		guard = s.deps.Cloud115.GuardState(r.Context(), "u115")
		if q := s.deps.Cloud115.QoS(); q != nil {
			qosStats = q.Stats()
			channels = q.AllChannelGuardStatus()
			cooling, _, tier, until, reason := q.ChannelGuardInfo("openapi")
			openapiCooling = cooling
			openapiTier = tier
			openapiReason = reason
			if cooling && !until.IsZero() {
				u := until
				openapiCooldownEnd = &u
			}
		}
		var maxCd time.Duration
		_, apiQPS, downURLQPS, maxCd = s.deps.Cloud115.RuntimePolicy()
		if maxCd > 0 {
			maxCooldownMin = int(math.Ceil(maxCd.Minutes()))
		}
		hasCookie = s.deps.Cloud115.HasCookieChannel()
		cookieAuth := s.deps.Cloud115.CookieAuthStatus()
		if hasCookie && cookieAuth.Expired {
			cookieExpired = true
			cookieAuthError = cookieAuth.Error
			if !cookieAuth.FailedAt.IsZero() {
				t := cookieAuth.FailedAt
				cookieAuthFailedAt = &t
			}
		}
		hasHealthyCookie = s.deps.Cloud115.HasHealthyCookieChannel()
		hasOpenAPI = s.deps.Cloud115.HasOpenAPIChannel()
		activeChannel = s.deps.Cloud115.ActiveChannelLabel()
		if hasOpenAPI {
			uCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			if info, err := s.deps.Cloud115.AccountInfo(uCtx); err == nil && info != nil {
				account = info
			}
			cancel()
		}
	}
	state := "healthy"
	switch {
	case guard.Tripped:
		state = "cooldown"
	case openapiCooling:
		state = "openapi_cooldown"
	case !hasCookie && !hasOpenAPI:
		state = "unconfigured"
	case cookieExpired && !hasOpenAPI:
		state = "degraded"
	}
	resp := map[string]any{
		"state":                state,
		"active_channel":       activeChannel,
		"has_cookie":           hasCookie,
		"cookie_healthy":       hasHealthyCookie,
		"cookie_ready":         hasHealthyCookie,
		"cookie_expired":       cookieExpired,
		"cookie_auth_error":    cookieAuthError,
		"has_openapi":          hasOpenAPI,
		"tripped":              guard.Tripped,
		"reason":               guard.Reason,
		"cooldown_end":         guard.CooldownEnd,
		"frozen_p1_p2":         guard.FrozenP1P2 || openapiCooling,
		"openapi_cooling":      openapiCooling,
		"openapi_tier":         openapiTier,
		"openapi_cooldown_end": openapiCooldownEnd,
		"openapi_reason":       openapiReason,
		"channels":             channels,
		"api_qps":              apiQPS,
		"downurl_qps":          downURLQPS,
		"max_cooldown_min":     maxCooldownMin,
		"qos":                  qosStats,
		"p0_queue":             qosStats.P0Executed,
		"p1_queue":             qosStats.P1Executed,
		"p2_queue":             qosStats.P2Executed,
	}
	if cookieAuthFailedAt != nil {
		resp["cookie_auth_failed_at"] = cookieAuthFailedAt
	}
	if account != nil {
		resp["account"] = account
	}
	if s.deps.Cloud115 != nil {
		resp["multi_playback"] = s.deps.Cloud115.MultiPlaybackStatus()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCloudGuardReset(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Cloud115 == nil || s.deps.Cloud115.QoS() == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	s.deps.Cloud115.QoS().ResetGuard()
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已解除 115 风控冷却并重置阶梯档位"})
}

func (s *Server) handleCloud139Status(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cloud139 == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": false,
			"mode":       string(cloud139.ModePersonalNew),
		})
		return
	}
	if !s.deps.Cloud139.HasAuth() {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": false,
			"mode":       string(cloud139.ModePersonalNew),
		})
		return
	}
	qCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	info, err := s.deps.Cloud139.Quota(qCtx)
	if err != nil {
		snap := s.deps.Cloud139.SnapshotCredential()
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":   true,
			"healthy":      false,
			"error":        err.Error(),
			"mode":         string(snap.Mode),
			"phone_masked": cloud139.MaskPhone(snap.Phone),
			"api_host":     snap.APIHost,
			"expires_at":   snap.ExpiresAt,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":      info.Configured,
		"healthy":         true,
		"mode":            string(info.Mode),
		"phone_masked":    info.PhoneMasked,
		"api_host":        info.APIHost,
		"expires_at":      info.ExpiresAt,
		"expires_in_days": info.ExpiresInDays,
		"total":           info.Total,
		"used":            info.Used,
		"available":       info.Available,
		"total_format":    info.TotalFormat,
		"used_format":     info.UsedFormat,
		"remain_format":   info.RemainFormat,
		"root_id":         info.RootID,
	})
}

func (s *Server) handleCloud139Test(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud139 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "移动云盘客户端未初始化"})
		return
	}
	var req struct {
		Authorization string `json:"authorization"`
		Mode          string `json:"mode"`
		RootID        string `json:"root_id"`
	}
	_ = decodeJSONBody(r, &req)

	var override *cloud139.Credential
	if auth := strings.TrimSpace(req.Authorization); !isMaskedCloudSecret(auth) {
		override = &cloud139.Credential{
			Authorization: auth,
			Mode:          cloud139.NormalizeMode(req.Mode),
			RootID:        strings.TrimSpace(req.RootID),
		}
	}

	tCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	info, err := s.deps.Cloud139.TestConnection(tCtx, override)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "移动云盘连通测试失败", "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "移动云盘连通测试通过",
			"phone", info.PhoneMasked, "mode", string(info.Mode), "total", info.TotalFormat, "remain", info.RemainFormat)
	}
	sanitized := map[string]any{
		"configured":      info.Configured,
		"mode":            string(info.Mode),
		"phone_masked":    info.PhoneMasked,
		"api_host":        info.APIHost,
		"expires_at":      info.ExpiresAt,
		"expires_in_days": info.ExpiresInDays,
		"total":           info.Total,
		"used":            info.Used,
		"available":       info.Available,
		"total_format":    info.TotalFormat,
		"used_format":     info.UsedFormat,
		"remain_format":   info.RemainFormat,
		"root_id":         info.RootID,
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "移动云盘连接成功",
		Data:    sanitized,
	})
}

func shortAuthRef(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 8 {
		return v[:8] + "..."
	}
	return v
}

func (s *Server) handleCloud115OAuthURL(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	sess, err := s.deps.Cloud115.GenerateOAuthURL(r.Context())
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "获取 115 Open OAuth2 授权链接失败", "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "已生成 115 Open OAuth2 授权会话", "state_ref", shortAuthRef(sess.State))
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: sess})
}

func (s *Server) handleCloud115OAuthPoll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	res, err := s.deps.Cloud115.PollOAuthStatus(r.Context(), state)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "轮询 115 Open OAuth2 状态失败", "state_ref", shortAuthRef(state), "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil && res != nil && res.Status != 0 {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "115 Open OAuth2 授权状态更新",
			"state_ref", shortAuthRef(state), "status", res.Status, "authenticated", res.Authenticated, "tip", res.Tip)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: res})
}

func (s *Server) handleCloud115PKCEQR(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	var req struct {
		AppID string `json:"app_id"`
	}
	_ = decodeJSONBody(r, &req)
	sess, err := s.deps.Cloud115.GeneratePKCEQRCodeWithAppID(r.Context(), req.AppID)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "生成 115 PKCE 二维码失败", "app_id", strings.TrimSpace(req.AppID), "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "已生成 115 PKCE 二维码会话", "uid_ref", shortAuthRef(sess.UID), "app_id", sess.AppID)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: sess})
}

func (s *Server) handleCloud115PKCEPoll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	res, err := s.deps.Cloud115.PollPKCEStatusWithUID(r.Context(), uid)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "轮询 115 PKCE 扫码状态失败", "uid_ref", shortAuthRef(uid), "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil && res != nil && res.Status != 0 {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "115 PKCE 扫码状态更新",
			"uid_ref", shortAuthRef(uid), "status", res.Status, "authenticated", res.Authenticated, "tip", res.Tip)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: res})
}

func (s *Server) handleCloud115CookieQR(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	var req struct {
		App string `json:"app"`
	}
	_ = decodeJSONBody(r, &req)
	app := cloud115.CookieChannelApp(strings.TrimSpace(req.App))
	if app == "" {
		app = cloud115.AppWeb
	}
	sess, err := s.deps.Cloud115.GenerateCookieQRCode(r.Context(), app)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "生成 115 多端 Cookie 二维码失败", "app", string(app), "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "已生成 115 多端 Cookie 二维码会话", "app", string(app), "uid_ref", shortAuthRef(sess.UID))
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: sess})
}

func (s *Server) handleCloud115CookiePoll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	res, err := s.deps.Cloud115.PollCookieQRCode(r.Context(), uid)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "轮询 115 Cookie 扫码状态失败", "uid_ref", shortAuthRef(uid), "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil && res != nil && res.Status != 0 {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "115 Cookie 扫码状态更新",
			"uid_ref", shortAuthRef(uid), "app", res.App, "status", res.Status, "authenticated", res.Authenticated, "tip", res.Tip)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: res})
}

func shortCookieUIDRef(raw string) string {
	normalized, _, err := cloud115.ParseAndNormalizeCookie(raw)
	if err != nil {
		return ""
	}
	for _, seg := range strings.Split(normalized, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(seg), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "UID") {
			v = strings.TrimSpace(v)
			if len(v) > 8 {
				return v[:8] + "..."
			}
			if len(v) > 4 {
				return v[:4] + "..."
			}
			if v != "" {
				return "***"
			}
		}
	}
	return ""
}

func (s *Server) handleCloud115CookieManual(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	var req struct {
		App    string `json:"app"`
		Cookie string `json:"cookie"`
		Verify *bool  `json:"verify"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求参数无效")
		return
	}
	if strings.TrimSpace(req.Cookie) == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请输入 115 Cookie（至少包含 UID、CID、SEID）"})
		return
	}
	verify := true
	if req.Verify != nil {
		verify = *req.Verify
	}

	reqApp := cloud115.CookieChannelApp(strings.TrimSpace(req.App))
	uidRef := shortCookieUIDRef(req.Cookie)
	savedApp, account, err := s.deps.Cloud115.SetManualCookie(r.Context(), reqApp, req.Cookie, verify)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "手动配置 115 Cookie 失败",
				"app", strings.TrimSpace(req.App), "verified", verify, "uid_ref", uidRef, "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "已手动保存 115 Cookie 凭证并热生效",
			"app", string(savedApp), "verified", verify, "uid_ref", uidRef)
	}
	msg := fmt.Sprintf("115 (%s) Cookie 已校验并保存生效", savedApp)
	if !verify {
		msg = fmt.Sprintf("115 (%s) Cookie 已保存生效", savedApp)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"app":      string(savedApp),
			"verified": verify,
			"account":  account,
		},
	})
}

func (s *Server) handleCloud115CookieDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	rawApp := strings.TrimSpace(r.URL.Query().Get("app"))
	if rawApp == "" && r.Body != nil && r.ContentLength != 0 {
		var req struct {
			App string `json:"app"`
		}
		_ = decodeJSONBody(r, &req)
		rawApp = strings.TrimSpace(req.App)
	}
	normRaw := strings.ToLower(rawApp)
	var targetApp cloud115.CookieChannelApp
	switch normRaw {
	case "", "all":
		targetApp = ""
	case string(cloud115.AppWeb):
		targetApp = cloud115.AppWeb
	case string(cloud115.AppAndroid):
		targetApp = cloud115.AppAndroid
	case string(cloud115.AppTV):
		targetApp = cloud115.AppTV
	case string(cloud115.AppAlipayMini):
		targetApp = cloud115.AppAlipayMini
	default:
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的 115 Cookie 终端类型: %s", rawApp))
		return
	}

	removedApps, remainingApps, err := DeleteCloud115CookiesFromDB(ctx, s.deps.DB, targetApp)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "删除 115 Cookie 持久化凭证失败",
				"app", normRaw, "actor", actorFromContext(ctx), "error", err.Error())
		}
		writeDetailError(w, http.StatusInternalServerError, "删除 115 Cookie 失败")
		return
	}

	hasCookie := false
	if s.deps.Cloud115 != nil {
		memRemoved, cerr := s.deps.Cloud115.ClearCookie(targetApp)
		if cerr != nil {
			writeDetailError(w, http.StatusBadRequest, cerr.Error())
			return
		}
		if len(removedApps) == 0 && len(memRemoved) > 0 {
			for _, a := range memRemoved {
				removedApps = append(removedApps, string(a))
			}
		}
		LoadCloud115CredentialsFromDB(ctx, s.deps.DB, s.deps.Cloud115)
		hasCookie = s.deps.Cloud115.HasCookieChannel()
	}

	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": cloud115CredsConfigKey})
	}
	if s.deps.Logs != nil {
		scopeApp := "all"
		if targetApp != "" {
			scopeApp = string(targetApp)
		}
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(ctx, "已删除 115 Cookie 凭证并热清空运行态",
			"app", scopeApp,
			"removed_apps", removedApps,
			"remaining_apps", remainingApps,
			"has_cookie", hasCookie,
			"actor", actorFromContext(ctx),
		)
	}

	msg := "已清空 115 Cookie 凭证"
	appLabel := "all"
	if targetApp != "" {
		appLabel = string(targetApp)
		msg = fmt.Sprintf("已删除 115 (%s) Cookie 凭证", targetApp)
	}
	if removedApps == nil {
		removedApps = []string{}
	}
	if remainingApps == nil {
		remainingApps = []string{}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"app":            appLabel,
			"removed_apps":   removedApps,
			"remaining_apps": remainingApps,
			"has_cookie":     hasCookie,
		},
	})
}

func (s *Server) handleCloud139AuthDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	if err := DeleteCloud139CredentialsFromDB(ctx, s.deps.DB); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "清除移动云盘持久化凭据失败",
				"actor", actorFromContext(ctx), "error", err.Error())
		}
		writeDetailError(w, http.StatusInternalServerError, "清除移动云盘凭据失败")
		return
	}
	configured := false
	if s.deps.Cloud139 != nil {
		s.deps.Cloud139.SyncCredential(cloud139.Credential{})
		LoadCloud139CredentialsFromDB(ctx, s.deps.DB, s.deps.Cloud139)
		configured = s.deps.Cloud139.HasAuth()
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": cloud139CredsConfigKey})
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(ctx, "已清除移动云盘凭据并热清空运行态",
			"configured", configured,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "已清除移动云盘凭据",
		Data: map[string]any{
			"configured": configured,
		},
	})
}

const defaultCloudOfflineRefreshCooldown = 30 * time.Second

func (s *Server) cloudOfflineRefreshCooldown() time.Duration {
	if s.offlineSyncCooldown > 0 {
		return s.offlineSyncCooldown
	}
	return defaultCloudOfflineRefreshCooldown
}

// SetOfflineRefreshCooldown 供测试覆盖手动刷新节流窗口（生产默认 30s）。
func (s *Server) SetOfflineRefreshCooldown(d time.Duration) {
	s.offlineSyncMu.Lock()
	s.offlineSyncCooldown = d
	s.offlineSyncMu.Unlock()
}

func (s *Server) scheduleDelayedOfflineSync(delay time.Duration) {
	if s == nil || s.deps.Scheduler == nil {
		return
	}
	sched := s.deps.Scheduler
	if delay <= 0 {
		_ = sched.TriggerAsync(scheduler.JobCloud115OfflineSync)
		return
	}
	s.offlineDelayedTimerMu.Lock()
	defer s.offlineDelayedTimerMu.Unlock()
	if s.offlineDelayedTimer != nil {
		s.offlineDelayedTimer.Stop()
	}
	s.offlineDelayedTimer = time.AfterFunc(delay, func() {
		_ = sched.TriggerAsync(scheduler.JobCloud115OfflineSync)
	})
}

func (s *Server) defaultCloud115OfflineDownloadPath(ctx context.Context) string {
	if s == nil || s.deps.DB == nil {
		return ""
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return ""
	}
	arr, ok := raw.([]any)
	if !ok {
		if b, merr := json.Marshal(raw); merr == nil {
			_ = json.Unmarshal(b, &arr)
		}
	}
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		dlStorage := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(m, "storage", "download_storage")))
		if dlStorage == "u115" || dlStorage == "115" {
			rawDL := firstNonEmptyMapStr(m, "download_path", "dir_src_path")
			if p, valid := sanitizeCloudShareTargetPath(rawDL); valid && p != "" && p != "/" {
				return p
			}
		}
	}
	return ""
}

func (s *Server) handleCloudOfflineTasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	refreshRaw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh")))
	wantRefresh := refreshRaw == "1" || refreshRaw == "true" || refreshRaw == "yes"

	var (
		synced            bool
		throttled         bool
		guardCooling      bool
		syncSkippedReason string
		syncErrMsg        string
	)
	if wantRefresh {
		activeCount, cerr := s.deps.DB.CountActiveOfflineTaskTracks(ctx, "u115")
		if cerr != nil {
			syncErrMsg = cerr.Error()
		} else if activeCount == 0 {
			syncSkippedReason = "no_active_tasks"
		} else if s.deps.Cloud115 == nil || !s.deps.Cloud115.HasOpenAPIChannel() {
			syncSkippedReason = "openapi_unavailable"
		} else if cooling, _, _ := s.deps.Cloud115.TransferGuardStatus(); cooling {
			guardCooling = true
			syncSkippedReason = "guard_cooling"
		} else {
			cooldown := s.cloudOfflineRefreshCooldown()
			s.offlineSyncMu.Lock()
			if !s.offlineLastSyncAt.IsZero() && time.Since(s.offlineLastSyncAt) < cooldown {
				throttled = true
				syncSkippedReason = "throttled"
				s.offlineSyncMu.Unlock()
			} else {
				s.offlineLastSyncAt = time.Now()
				s.offlineSyncMu.Unlock()
				val, serr, _ := s.offlineSyncGroup.Do("u115", func() (any, error) {
					pollCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
					defer cancel()
					return s.deps.Cloud115.PollOfflineTasks(pollCtx)
				})
				if serr != nil {
					syncErrMsg = serr.Error()
				} else {
					synced = true
					if ready, ok := val.([]cloud115.OfflineTaskRecord); ok && len(ready) > 0 && s.deps.Scheduler != nil {
						_ = s.deps.Scheduler.TriggerAsync(scheduler.JobCloud115OfflineSync)
					}
				}
			}
		}
	}

	list, err := s.deps.DB.ListOfflineTaskTracks(ctx, "")
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询离线任务失败")
		return
	}
	resp := map[string]any{
		"success": true,
		"items":   list,
		"data":    list,
	}
	if wantRefresh {
		resp["synced"] = synced
		resp["throttled"] = throttled
		resp["guard_cooling"] = guardCooling
		if syncSkippedReason != "" {
			resp["sync_skipped_reason"] = syncSkippedReason
		}
		if syncErrMsg != "" {
			resp["sync_error"] = syncErrMsg
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// resolveCloud115OfflineSavePathCID 将用户显式指定的自定义保存路径解析为非根 115 目录 CID。
// 任何解析失败均返回明确错误，绝不静默回退到默认目录。
func (s *Server) resolveCloud115OfflineSavePathCID(ctx context.Context, cleanPath string) (string, error) {
	if s.deps.Cloud115 == nil {
		return "", errors.New("115 客户端未初始化")
	}
	if s.deps.Cloud115.HasOpenAPIChannel() {
		folder, ferr := s.deps.Cloud115.EnsureFolder(ctx, cleanPath)
		if ferr != nil {
			return "", fmt.Errorf("定位或创建 115 离线保存目录失败: %w", ferr)
		}
		if folder == nil || !folder.IsDir {
			return "", fmt.Errorf("离线保存目录 %s 不是有效的 115 文件夹", cleanPath)
		}
		normCID, isRoot, valid := parseCloud115TargetCID(folder.FileID)
		if !valid || isRoot {
			return "", fmt.Errorf("无法解析 115 离线保存目录 %s 的有效 CID，请重新选择子目录", cleanPath)
		}
		return normCID, nil
	}
	if cached := s.lookupCloud115CachedNode(ctx, cleanPath); cached != nil && cached.IsDir {
		if normCID, isRoot, valid := parseCloud115TargetCID(cached.RemoteFileID); valid && !isRoot {
			return normCID, nil
		}
	}
	return "", fmt.Errorf("当前仅启用 115 Cookie 通道且未缓存目录 %s，请先在目录选择器中浏览目标目录或配置 115 OpenAPI", cleanPath)
}

func (s *Server) handleCloudOfflineSubmit(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	var req struct {
		URL       string   `json:"url"`
		URLs      []string `json:"urls"`
		SavePath  string   `json:"save_path"`
		WPPathID  string   `json:"wp_path_id"`
		WPPath    string   `json:"wp_path"`
		TargetCID string   `json:"target_cid"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "离线链接参数无效")
		return
	}
	var links []string
	if u := strings.TrimSpace(req.URL); u != "" {
		links = append(links, u)
	}
	for _, u := range req.URLs {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			links = append(links, trimmed)
		}
	}
	if len(links) == 0 {
		writeDetailError(w, http.StatusBadRequest, "缺少离线链接")
		return
	}

	// 前置严格校验自定义路径与目录 CID（非法输入统一返回 400 Bad Request，绝不触发远端 115 API 调用）
	wpPathID := strings.TrimSpace(req.WPPathID)
	targetCID := strings.TrimSpace(req.TargetCID)
	rawSavePath := strings.TrimSpace(req.SavePath)
	if rawSavePath == "" {
		rawSavePath = strings.TrimSpace(req.WPPath)
	}
	cleanedSavePath := ""
	if rawSavePath != "" {
		cleaned, validPath := sanitizeCloudShareTargetPath(rawSavePath)
		if !validPath || cleaned == "" || cleaned == "/" {
			writeDetailError(w, http.StatusBadRequest, "离线保存目录路径非法，请填写合法的 115 子目录路径（不能为根目录或包含 .. / 控制字符）")
			return
		}
		cleanedSavePath = cleaned
	}

	// 解析离线落地目录 CID：
	// 优先级：显式合法 wp_path_id > 自定义 save_path/wp_path（严格解析，失败即报错绝不静默回退） > 兼容 target_cid > 系统默认 u115 下载目录
	if wpPathID != "" {
		normCID, isRoot, valid := parseCloud115TargetCID(wpPathID)
		if !valid || isRoot {
			writeDetailError(w, http.StatusBadRequest, "离线保存目录 CID 无效，请选择具体子目录")
			return
		}
		wpPathID = normCID
	} else if cleanedSavePath != "" {
		resolvedCID, rerr := s.resolveCloud115OfflineSavePathCID(r.Context(), cleanedSavePath)
		if rerr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: rerr.Error()})
			return
		}
		wpPathID = resolvedCID
	} else if targetCID != "" {
		if normCID, isRoot, valid := parseCloud115TargetCID(targetCID); valid && !isRoot {
			wpPathID = normCID
			targetCID = normCID
		} else {
			writeDetailError(w, http.StatusBadRequest, "目标目录 CID 无效")
			return
		}
	} else if defPath := s.defaultCloud115OfflineDownloadPath(r.Context()); defPath != "" {
		if s.deps.Cloud115.HasOpenAPIChannel() {
			if folder, ferr := s.deps.Cloud115.EnsureFolder(r.Context(), defPath); ferr == nil && folder != nil && folder.IsDir {
				if normCID, isRoot, valid := parseCloud115TargetCID(folder.FileID); valid && !isRoot {
					wpPathID = normCID
				}
			}
		} else if cached := s.lookupCloud115CachedNode(r.Context(), defPath); cached != nil && cached.IsDir {
			if normCID, isRoot, valid := parseCloud115TargetCID(cached.RemoteFileID); valid && !isRoot {
				wpPathID = normCID
			}
		}
	}

	results := make([]any, 0, len(links))
	failedRaw := make([]string, 0)
	failedDetails := make([]string, 0)
	for idx, link := range links {
		rec, err := s.deps.Cloud115.AddOfflineTask(r.Context(), link, wpPathID, targetCID)
		if err != nil {
			failedRaw = append(failedRaw, sanitizeOfflineFailureReason(err))
			failedDetails = append(failedDetails, formatOfflineSubmitFailureItem(idx, link, err))
			continue
		}
		results = append(results, rec)
	}
	if len(results) == 0 {
		msg := ""
		if len(links) == 1 && len(failedRaw) == 1 {
			msg = failedRaw[0]
		} else {
			msg = fmt.Sprintf("离线任务提交全部失败（0/%d）；失败明细：%s", len(links), formatOfflineSubmitFailureSummary(failedDetails, offlineSubmitMaxFailedDetailItems))
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: msg})
		return
	}
	// 延迟 10s 异步唤醒离线进度巡检，兼顾秒离线实时体验与防突发请求
	s.scheduleDelayedOfflineSync(10 * time.Second)

	msg := "已提交 115 离线任务"
	if cleanedSavePath != "" {
		msg = "已提交 115 离线任务至 " + cleanedSavePath
	}
	if len(failedDetails) > 0 {
		msg = fmt.Sprintf("部分离线任务提交成功（%d/%d）；失败明细：%s", len(results), len(links), formatOfflineSubmitFailureSummary(failedDetails, offlineSubmitMaxFailedDetailItems))
	}
	var data any = results
	if len(results) == 1 && len(links) == 1 {
		data = results[0]
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: data})
}

const offlineSubmitMaxFailedDetailItems = 5

func sanitizeOfflineFailureReason(err error) string {
	if err == nil {
		return "未知错误"
	}
	s := strings.TrimSpace(err.Error())
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "未知错误"
	}
	return s
}

func formatOfflineSubmitFailureTag(index int, rawLink string) string {
	tag := "#" + strconv.Itoa(index+1)
	parsed, err := cloud115.ParseOfflineURL(rawLink)
	if err != nil || parsed == nil {
		return tag
	}
	shortHash := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parsed.InfoHash)), "ed2k:")
	if len(shortHash) >= 8 {
		return tag + " " + shortHash[:8]
	}
	if shortHash != "" {
		return tag + " " + shortHash
	}
	return tag
}

func formatOfflineSubmitFailureItem(index int, rawLink string, err error) string {
	return "[" + formatOfflineSubmitFailureTag(index, rawLink) + "] " + sanitizeOfflineFailureReason(err)
}

func formatOfflineSubmitFailureSummary(items []string, maxDisplay int) string {
	if len(items) == 0 {
		return ""
	}
	if maxDisplay <= 0 || len(items) <= maxDisplay {
		return strings.Join(items, "；")
	}
	rest := len(items) - maxDisplay
	return strings.Join(items[:maxDisplay], "；") + "；其余 " + strconv.Itoa(rest) + " 条失败已省略"
}

func (s *Server) handleCloudOfflineDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "离线任务 ID 无效")
		return
	}
	ctx := r.Context()
	rec, err := s.deps.DB.GetOfflineTaskTrackByID(ctx, id)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询离线任务失败")
		return
	}
	if rec == nil {
		writeDetailError(w, http.StatusNotFound, "离线任务记录不存在")
		return
	}

	delRemoteRaw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("delete_remote")))
	wantRemote := delRemoteRaw == "1" || delRemoteRaw == "true" || delRemoteRaw == "yes"
	remoteDeleted := false
	remoteErr := ""
	if wantRemote && s.deps.Cloud115 != nil && s.deps.Cloud115.HasOpenAPIChannel() && strings.TrimSpace(rec.InfoHash) != "" {
		// 强制 del_source_file=0，严禁连带删除网盘源文件
		if derr := s.deps.Cloud115.DeleteOfflineTask(ctx, rec.InfoHash, false); derr != nil {
			remoteErr = derr.Error()
		} else {
			remoteDeleted = true
		}
	}

	if _, err := s.deps.DB.DeleteOfflineTaskTrack(ctx, id); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "删除离线任务记录失败")
		return
	}
	msg := "已删除离线任务记录"
	if wantRemote && remoteDeleted {
		msg = "已删除本地与 115 远端离线任务（保留网盘源文件）"
	} else if wantRemote && remoteErr != "" {
		msg = "已删除本地记录（远端取消失败：" + remoteErr + "）"
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"id":             id,
			"remote_deleted": remoteDeleted,
			"remote_error":   remoteErr,
		},
	})
}

func (s *Server) handleCloudOfflineCleanup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope     string `json:"scope"`
		StaleDays int    `json:"stale_days"`
	}
	if r.Body != nil {
		_ = decodeJSONBody(r, &req)
	}
	scope := strings.ToLower(strings.TrimSpace(req.Scope))
	if scope == "" {
		scope = "all_terminal"
	}
	var (
		states    []string
		olderThan *time.Time
	)
	switch scope {
	case "finished", "completed":
		states = []string{"transferred", "skipped"}
	case "failed":
		states = []string{"failed"}
	case "stale":
		days := req.StaleDays
		if days <= 0 {
			days = 7
		}
		cutoff := time.Now().UTC().AddDate(0, 0, -days)
		olderThan = &cutoff
		states = []string{"transferred", "skipped", "failed", "manual"}
	default:
		states = []string{"transferred", "skipped", "failed"}
	}

	deleted, err := s.deps.DB.PruneOfflineTaskTracks(r.Context(), "", states, olderThan)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "清理离线任务记录失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "已清理 " + strconv.FormatInt(deleted, 10) + " 条离线任务记录",
		Data:    map[string]any{"deleted": deleted, "scope": scope},
	})
}

func (s *Server) handleCloudOfflineRetry(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "离线任务 ID 无效")
		return
	}
	ctx := r.Context()
	rec, err := s.deps.DB.GetOfflineTaskTrackByID(ctx, id)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询离线任务失败")
		return
	}
	if rec == nil {
		writeDetailError(w, http.StatusNotFound, "离线任务记录不存在")
		return
	}
	if rec.TransferState == "transferred" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "该离线任务已完成整理入库，无需重试"})
		return
	}

	if err := s.deps.DB.UpdateOfflineTaskTrackState(ctx, rec.StorageSlug, rec.InfoHash, "pending", "", 0, rec.FileID, rec.WPPathID); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "重置离线任务状态失败")
		return
	}
	if s.deps.Scheduler != nil {
		_ = s.deps.Scheduler.TriggerAsync(scheduler.JobCloud115OfflineSync)
	}
	updated, _ := s.deps.DB.GetOfflineTaskTrackByID(ctx, id)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "已重置并重新加入离线整理队列",
		Data:    updated,
	})
}

func (s *Server) handleCloudShareTree(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	var req struct {
		URL         string `json:"url"`
		ShareURL    string `json:"share_url"`
		ShareCode   string `json:"share_code"`
		ReceiveCode string `json:"receive_code"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "分享链接参数无效")
		return
	}
	sc, rc := strings.TrimSpace(req.ShareCode), strings.TrimSpace(req.ReceiveCode)
	rawURL := strings.TrimSpace(req.ShareURL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(req.URL)
	}
	if rawURL != "" {
		if parsed, err := cloud115.ParseShareLink(rawURL); err == nil {
			sc = parsed.ShareCode
			if rc == "" {
				rc = parsed.ReceiveCode
			}
		}
	}
	if sc == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未能解析 115 分享码，请检查分享链接"})
		return
	}
	nodes, err := s.deps.Cloud115.SnapShareTree(r.Context(), sc, rc, 4)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "nodes": nodes, "data": nodes})
}

func (s *Server) defaultCloud115ShareTargetPath(ctx context.Context) string {
	if s == nil || s.deps.DB == nil {
		return ""
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return ""
	}
	arr, ok := raw.([]any)
	if !ok {
		if b, merr := json.Marshal(raw); merr == nil {
			_ = json.Unmarshal(b, &arr)
		}
	}
	var fallbackLibrary string
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		dlStorage := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(m, "storage", "download_storage")))
		if dlStorage == "u115" || dlStorage == "115" {
			rawDL := firstNonEmptyMapStr(m, "download_path", "dir_src_path")
			if p, ok := sanitizeCloudShareTargetPath(rawDL); ok && p != "" && p != "/" {
				return p
			}
		}
		if fallbackLibrary == "" {
			libStorage := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(m, "library_storage", "dir_dest_storage")))
			if libStorage == "" {
				libStorage = dlStorage
			}
			if libStorage == "u115" || libStorage == "115" {
				rawLib := firstNonEmptyMapStr(m, "library_path", "dir_dest_path")
				if p, ok := sanitizeCloudShareTargetPath(rawLib); ok && p != "" && p != "/" {
					fallbackLibrary = p
				}
			}
		}
	}
	return fallbackLibrary
}

const (
	maxCloudTargetPathBytes    = 1024
	maxCloudTargetSegmentBytes = 255
)

// sanitizeCloudShareTargetPath 在规范化前拒绝 HTTP(S) URL、控制字符、过长路径、.. 穿越段与纯空白路径段。
func sanitizeCloudShareTargetPath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", true
	}
	if len(trimmed) > maxCloudTargetPathBytes {
		return "", false
	}
	if domain.AssertNotHTTPURL(trimmed) != nil {
		return "", false
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	if domain.HasDotDotSegment(trimmed) {
		return "", false
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg != "" && (strings.TrimSpace(seg) == "" || len(seg) > maxCloudTargetSegmentBytes) {
			return "", false
		}
	}
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." || len(cleaned) > maxCloudTargetPathBytes {
		return "", false
	}
	return cleaned, true
}

// parseCloud115TargetCID 严格校验显式传入的 115 目录 CID（拒绝 0 / 00 / 负数 / 非数字）。
func parseCloud115TargetCID(raw string) (normalized string, isRoot bool, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, false
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return "", false, false
	}
	if n == 0 {
		return "0", true, true
	}
	if n < 0 {
		return "", false, false
	}
	// 仅允许纯 ASCII 十进制数字，避免 "+123" 等非规范格式透传给上游
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return "", false, false
		}
	}
	return strconv.FormatInt(n, 10), false, true
}

func (s *Server) handleCloudShareTransfer(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	var req struct {
		URL         string   `json:"url"`
		ShareURL    string   `json:"share_url"`
		ShareCode   string   `json:"share_code"`
		ReceiveCode string   `json:"receive_code"`
		FileIDs     []string `json:"file_ids"`
		TargetCID   string   `json:"target_cid"`
		TargetPath  string   `json:"target_path"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "分享转存参数无效")
		return
	}
	sc, rc := strings.TrimSpace(req.ShareCode), strings.TrimSpace(req.ReceiveCode)
	rawURL := strings.TrimSpace(req.ShareURL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(req.URL)
	}
	if (sc == "" || rc == "") && rawURL != "" {
		if parsed, err := cloud115.ParseShareLink(rawURL); err == nil {
			if sc == "" {
				sc = parsed.ShareCode
			}
			if rc == "" {
				rc = parsed.ReceiveCode
			}
		}
	}
	if sc == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "缺少有效分享码或分享链接"})
		return
	}

	fileIDs := make([]string, 0, len(req.FileIDs))
	for _, fid := range req.FileIDs {
		if clean := strings.TrimSpace(fid); clean != "" {
			fileIDs = append(fileIDs, clean)
		}
	}
	if len(fileIDs) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请先勾选至少一个要转存的文件或目录"})
		return
	}

	targetCID := strings.TrimSpace(req.TargetCID)
	rawTargetPath := strings.TrimSpace(req.TargetPath)
	resolvedPath := ""
	if targetCID != "" {
		normCID, isRoot, valid := parseCloud115TargetCID(targetCID)
		if !valid {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "目标目录 CID 无效"})
			return
		}
		if isRoot {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "不支持直接转存到 115 根目录，请选择子目录"})
			return
		}
		targetCID = normCID
	} else {
		if rawTargetPath == "" {
			rawTargetPath = s.defaultCloud115ShareTargetPath(r.Context())
		}
		if rawTargetPath == "" {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请先选择转存目标目录"})
			return
		}
		cleaned, validPath := sanitizeCloudShareTargetPath(rawTargetPath)
		if !validPath {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "目标目录路径非法"})
			return
		}
		resolvedPath = cleaned
		if resolvedPath == "" || resolvedPath == "/" {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "不支持直接转存到 115 根目录，请选择子目录"})
			return
		}
		var (
			folder *cloud115.FileItem
			err    error
		)
		if s.deps.Cloud115.HasOpenAPIChannel() {
			folder, err = s.deps.Cloud115.EnsureFolder(r.Context(), resolvedPath)
		}
		if folder == nil || !folder.IsDir || strings.TrimSpace(folder.FileID) == "" || strings.TrimSpace(folder.FileID) == "0" {
			// 纯 Cookie 通道或 OpenAPI 不可用时，尝试从本地目录缓存解析已浏览目录的 CID（文件冲突或请求取消时不回退旧缓存）
			canUseCacheFallback := !s.deps.Cloud115.HasOpenAPIChannel() ||
				(err != nil && r.Context().Err() == nil && !strings.Contains(err.Error(), "同名文件"))
			if canUseCacheFallback {
				if cached := s.lookupCloud115CachedNode(r.Context(), resolvedPath); cached != nil && cached.IsDir {
					if normCID, isRoot, valid := parseCloud115TargetCID(cached.RemoteFileID); valid && !isRoot {
						targetCID = normCID
					}
				}
			}
			if targetCID == "" {
				if err != nil {
					writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "定位或创建 115 目标目录失败: " + err.Error()})
					return
				}
				if !s.deps.Cloud115.HasOpenAPIChannel() {
					writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "当前仅启用 115 Cookie 通道且未缓存该目录，请先在目录选择器中打开目标目录或配置 115 OpenAPI"})
					return
				}
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "无法解析 115 目标目录，请重新选择子目录"})
				return
			}
		} else {
			normCID, isRoot, valid := parseCloud115TargetCID(folder.FileID)
			if !valid || isRoot {
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "无法解析 115 目标目录，请重新选择子目录"})
				return
			}
			targetCID = normCID
		}
	}

	if err := s.deps.Cloud115.ReceiveShareFiles(r.Context(), sc, rc, fileIDs, targetCID); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	msg := fmt.Sprintf("已转存 %d 项到 115 网盘", len(fileIDs))
	if resolvedPath != "" {
		msg = fmt.Sprintf("已转存 %d 项到 115：%s", len(fileIDs), resolvedPath)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"target_cid":  targetCID,
			"target_path": resolvedPath,
			"count":       len(fileIDs),
		},
	})
}

func (s *Server) handleCloudShareMount(w http.ResponseWriter, r *http.Request) {
	if s.deps.ShareMounter == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "ShareMount 引擎未初始化"})
		return
	}
	var req struct {
		URL         string                `json:"url"`
		ShareURL    string                `json:"share_url"`
		ShareCode   string                `json:"share_code"`
		ReceiveCode string                `json:"receive_code"`
		FileIDs     []string              `json:"file_ids"`
		StorageSlug string                `json:"storage_slug"`
		MountPrefix string                `json:"mount_prefix"`
		Files       []strm.ShareMountFile `json:"files"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "分享直挂参数无效")
		return
	}
	if req.StorageSlug == "" {
		req.StorageSlug = "u115"
	}
	files := req.Files
	// 兼容前端传入 share_url + file_ids 直接挂载分享树节点
	if len(files) == 0 && s.deps.Cloud115 != nil {
		sc, rc := strings.TrimSpace(req.ShareCode), strings.TrimSpace(req.ReceiveCode)
		rawURL := strings.TrimSpace(req.ShareURL)
		if rawURL == "" {
			rawURL = strings.TrimSpace(req.URL)
		}
		if sc == "" && rawURL != "" {
			if parsed, err := cloud115.ParseShareLink(rawURL); err == nil {
				sc = parsed.ShareCode
				if rc == "" {
					rc = parsed.ReceiveCode
				}
			}
		}
		if sc != "" {
			if nodes, err := s.deps.Cloud115.SnapShareTree(r.Context(), sc, rc, 4); err == nil {
				wanted := make(map[string]bool, len(req.FileIDs))
				for _, fid := range req.FileIDs {
					wanted[strings.TrimSpace(fid)] = true
				}
				var walk func(list []cloud115.ShareNode)
				walk = func(list []cloud115.ShareNode) {
					for _, n := range list {
						if n.IsDir {
							walk(n.Children)
							continue
						}
						if len(wanted) > 0 && !wanted[n.FileID] {
							continue
						}
						rel := strings.TrimLeft(n.Path, "/")
						if rel == "" {
							rel = n.Name
						}
						files = append(files, strm.ShareMountFile{
							RemoteFileID:     n.FileID,
							RelPath:          rel,
							FileSize:         n.Size,
							ShareCode:        sc,
							ShareReceiveCode: rc,
						})
					}
				}
				walk(nodes)
			}
		}
	}
	if len(files) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未找到可挂载的视频文件"})
		return
	}
	res, err := s.deps.ShareMounter.MountFiles(r.Context(), req.MountPrefix, req.StorageSlug, files)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "分享直挂 STRM 已生成", Data: res})
}

func (s *Server) handleCloudStrmRecords(w http.ResponseWriter, r *http.Request) {
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	if keyword == "" {
		keyword = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	statusFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	limit := parseIntQuery(r, "limit", 100)
	offset := parseIntQuery(r, "offset", 0)
	list, err := s.deps.DB.ListStrmRecordsFiltered(r.Context(), keyword, statusFilter, limit, offset)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询 STRM 索引失败")
		return
	}
	relPaths := make([]string, 0, len(list))
	for _, rec := range list {
		if rec.MediaRelPath != "" {
			relPaths = append(relPaths, rec.MediaRelPath)
		}
	}
	miDetailMap, _ := s.deps.DB.ListStrmMediaInfoStatusDetailMap(r.Context(), relPaths)

	type strmRecordView struct {
		domain.StrmRecord
		MediaInfoStatus string `json:"mediainfo_status"`
		MediaInfoError  string `json:"mediainfo_error,omitempty"`
	}
	items := make([]strmRecordView, 0, len(list))
	for _, rec := range list {
		var (
			detail db.StrmMediaInfoStatusDetail
			ok     bool
		)
		pc := strings.TrimSpace(rec.PickCode)
		if pc != "" {
			// 有 pick_code 时优先精确匹配当前版本缓存，仅回退无 pick_code 的历史缓存，避免洗版后串入旧版本状态。
			detail, ok = miDetailMap[rec.StorageSlug+"\x00"+rec.MediaRelPath+"\x00"+pc]
			if !ok {
				detail, ok = miDetailMap[rec.StorageSlug+"\x00"+rec.MediaRelPath+"\x00"]
			}
		} else {
			detail, ok = miDetailMap[rec.StorageSlug+"\x00"+rec.MediaRelPath]
			if !ok {
				detail = miDetailMap[rec.MediaRelPath]
			}
		}
		miStatus := detail.Status
		if miStatus == "" {
			miStatus = "pending"
		}
		miErr := detail.LastError
		if miStatus == "ready" {
			miErr = ""
		}
		items = append(items, strmRecordView{
			StrmRecord:      rec,
			MediaInfoStatus: miStatus,
			MediaInfoError:  miErr,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "items": items, "data": items})
}

func (s *Server) handleCloudStrmAudit(w http.ResponseWriter, r *http.Request) {
	stats, err := s.deps.DB.SummarizeStrmPartitions(r.Context(), strm.DefaultLibraryPartitions)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "统计 STRM 审计状态失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "libraries": stats, "data": stats})
}

func (s *Server) handleCloudStrmAuditRun(w http.ResponseWriter, r *http.Request) {
	if s.deps.StrmAuditor == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "STRM 审计器未初始化"})
		return
	}
	var req struct {
		CleanOrphans bool `json:"clean_orphans"`
	}
	_ = decodeJSONBody(r, &req)
	report, err := s.deps.StrmAuditor.Run(r.Context(), !req.CleanOrphans)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error(), Data: report})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: report})
}

func (s *Server) handleCloudLifeEventSync(w http.ResponseWriter, r *http.Request) {
	if s.deps.TreeSync == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 目录树同步器未初始化"})
		return
	}
	// 用户主动点击「立即同步」时绕过 Cookie 失效退避窗口执行显式探活，若仍失效则返回清晰原因，若已恢复则自动清除过期标记
	res, err := s.deps.TreeSync.SyncIncrementalForce(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "115 目录增量同步完成", Data: res})
}

func (s *Server) handleListEmbyDeleteConfirms(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	list, err := s.deps.DB.ListEmbyDeleteConfirms(ctx, status)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询 Emby 删片确认队列失败")
		return
	}
	// 运行时按需轻量自愈：仅当列表中出现非活跃执行中的 executing 记录时，触发超期僵尸检查并重查一次，常态零额外 SQL
	if s.deps.WebhookProc != nil {
		hasOrphanExecuting := false
		for _, item := range list {
			if item.Status == "executing" && !s.deps.WebhookProc.IsInFlight(item.ID) {
				hasOrphanExecuting = true
				break
			}
		}
		if hasOrphanExecuting {
			if recovered, rerr := s.deps.WebhookProc.RecoverStaleExecuting(ctx); rerr == nil && recovered > 0 {
				if refreshed, ferr := s.deps.DB.ListEmbyDeleteConfirms(ctx, status); ferr == nil {
					list = refreshed
				}
			}
		}
	}
	counts := map[string]int{
		"pending":   0,
		"executing": 0,
		"executed":  0,
		"rejected":  0,
	}
	for _, item := range list {
		counts[item.Status]++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"items":   list,
		"data":    list,
		"counts":  counts,
	})
}

func (s *Server) handleActionEmbyDeleteConfirm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "确认单 ID 无效")
		return
	}
	action := strings.ToLower(strings.TrimSpace(r.PathValue("action")))
	if s.deps.WebhookProc == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "删片确认处理器未初始化"})
		return
	}
	actor := actorFromContext(r.Context())
	logConfirm := func(levelWarn bool, msg string, rec *mediaserver.DeleteConfirmRecord, errVal error) {
		if s.deps.Logs == nil {
			return
		}
		attrs := []any{"confirm_id", id, "action", action, "actor", actor}
		if rec != nil {
			if rec.ItemName != "" {
				attrs = append(attrs, "title", rec.ItemName)
			}
			if rec.StrmPath != "" {
				attrs = append(attrs, "strm_path", rec.StrmPath)
			}
			if rec.CloudPath != "" {
				attrs = append(attrs, "cloud_path", rec.CloudPath)
			}
		}
		if errVal != nil {
			attrs = append(attrs, "error", errVal.Error())
		}
		if levelWarn {
			s.deps.Logs.Logger(domain.ScopeMediaServer).WarnContext(r.Context(), msg, attrs...)
		} else {
			s.deps.Logs.Logger(domain.ScopeMediaServer).InfoContext(r.Context(), msg, attrs...)
		}
	}
	switch action {
	case "approve", "strm", "confirm_strm":
		rec, err := s.deps.WebhookProc.ApproveDelete(r.Context(), id, false)
		if err != nil {
			logConfirm(true, "同步删除审批失败（仅删 STRM）", rec, err)
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if rec != nil && rec.Status == "executing" {
			logConfirm(false, "同步删除审批已转入后台继续执行（仅删 STRM）", rec, nil)
			writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "正在后台删除本地 STRM，完成后将自动更新状态", Data: rec})
			return
		}
		logConfirm(false, "同步删除审批完成：已仅删除本地 STRM", rec, nil)
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已仅删除本地 STRM", Data: rec})
	case "both", "confirm_both", "approve_cloud":
		rec, err := s.deps.WebhookProc.ApproveDelete(r.Context(), id, true)
		if err != nil {
			logConfirm(true, "同步删除审批失败（STRM + 云端）", rec, err)
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if rec != nil && rec.Status == "executing" {
			logConfirm(false, "同步删除审批已转入后台继续执行（STRM + 云端）", rec, nil)
			writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "正在后台删除 STRM 及云端文件，完成后将自动更新状态", Data: rec})
			return
		}
		logConfirm(false, "同步删除审批完成：已删除本地 STRM 及云端文件", rec, nil)
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已删除 STRM 及云端文件", Data: rec})
	case "reject", "ignore":
		rec, err := s.deps.WebhookProc.RejectDelete(r.Context(), id)
		if err != nil {
			logConfirm(true, "同步删除审批失败（拒绝保留）", rec, err)
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		logConfirm(false, "同步删除审批完成：已拒绝删片并保留文件", rec, nil)
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已拒绝该删片请求", Data: rec})
	default:
		writeDetailError(w, http.StatusBadRequest, "不支持的删片操作: "+action)
	}
}

// ==================== /api/v1/mediaproxy/* (Neo-Warp，零 Plex 反代) ====================

type mediaProxyMetricsResponse struct {
	mediaproxy.MetricsSnapshot
	Enabled             bool    `json:"enabled"`
	ListenAddr          string  `json:"listen_addr,omitempty"`
	ListenPort          int     `json:"listen_port"`
	ServerType          string  `json:"server_type,omitempty"`
	UpstreamURL         string  `json:"upstream_url,omitempty"`
	RedirectHitRate     float64 `json:"redirect_hit_rate"`
	PreheatHitRate      float64 `json:"preheat_hit_rate"`
	RequestsToday       int64   `json:"requests_today"`
	AvgLatencyMs        float64 `json:"avg_latency_ms"`
	FFprobeBlockedToday int64   `json:"ffprobe_blocked_today"`
	MediaInfoCached     int64   `json:"mediainfo_cached"`
	MediaInfoPending    int64   `json:"mediainfo_pending"`
}

func safeFiniteFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func parsePortFromListenAddr(addr string) int {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return 0
	}
	if _, portStr, err := net.SplitHostPort(addr); err == nil {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
			return p
		}
	}
	if idx := strings.LastIndex(addr, ":"); idx >= 0 && idx+1 < len(addr) {
		if p, err := strconv.Atoi(addr[idx+1:]); err == nil && p > 0 {
			return p
		}
	}
	return 0
}

func (s *Server) handleMediaProxyMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var snap mediaproxy.MetricsSnapshot
	var enabled bool
	var listenAddr, serverType, upstreamURL string

	if s.deps.MediaProxyCtrl != nil {
		snap = s.deps.MediaProxyCtrl.Metrics()
		st := s.deps.MediaProxyCtrl.Status()
		if b, ok := st["running"].(bool); ok {
			enabled = b
		}
		listenAddr, _ = st["listen_addr"].(string)
		serverType, _ = st["server_type"].(string)
		upstreamURL, _ = st["upstream_url"].(string)
	} else if s.deps.MediaProxy != nil {
		snap = s.deps.MediaProxy.Metrics()
		enabled = true
	}

	// 若尚未运行，补充回显数据库中已保存的配置监听地址与上游（不覆盖 running=false 状态）
	if listenAddr == "" && s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(ctx, "NeoWarpConfig"); ok && raw != nil {
			if m, ok := raw.(map[string]any); ok {
				if addr, ok := m["listen_addr"].(string); ok && listenAddr == "" {
					listenAddr = strings.TrimSpace(addr)
				}
				if up, ok := m["upstream_url"].(string); ok && upstreamURL == "" {
					upstreamURL = strings.TrimSpace(up)
				}
				if stp, ok := m["server_type"].(string); ok && serverType == "" {
					serverType = strings.TrimSpace(stp)
				}
			}
		}
	}

	var miCached, miPending int64
	if s.deps.DB != nil {
		miCached, miPending, _ = s.deps.DB.CountStrmMediaInfoStats(ctx)
	}

	redirectHitRate := safeFiniteFloat(snap.CacheHitRate)
	if redirectHitRate < 0 {
		redirectHitRate = 0
	} else if redirectHitRate > 1 {
		redirectHitRate = 1
	}

	var preheatHitRate float64
	prewarmTotal := snap.PrewarmDetailCount + snap.PrewarmProgressCount
	if totalCache := snap.CacheHits + snap.CacheMisses; totalCache > 0 && prewarmTotal > 0 {
		preheatHitRate = safeFiniteFloat(float64(snap.CacheHits) / float64(totalCache))
	} else if prewarmTotal > 0 && snap.Redirect302Total > 0 {
		ratio := float64(prewarmTotal) / float64(snap.Redirect302Total+prewarmTotal)
		preheatHitRate = safeFiniteFloat(ratio)
	}

	avgLatencyMs := safeFiniteFloat(snap.AvgRedirectLatencyUs / 1000.0)
	if avgLatencyMs < 0 {
		avgLatencyMs = 0
	}

	upstreamURL = mediaproxy.SanitizeUpstreamURL(upstreamURL)

	resp := mediaProxyMetricsResponse{
		MetricsSnapshot:     snap,
		Enabled:             enabled,
		ListenAddr:          listenAddr,
		ListenPort:          parsePortFromListenAddr(listenAddr),
		ServerType:          serverType,
		UpstreamURL:         upstreamURL,
		RedirectHitRate:     redirectHitRate,
		PreheatHitRate:      preheatHitRate,
		RequestsToday:       snap.Redirect302Total,
		AvgLatencyMs:        avgLatencyMs,
		FFprobeBlockedToday: snap.FFprobeBlocked,
		MediaInfoCached:     miCached,
		MediaInfoPending:    miPending,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMediaProxyStatus(w http.ResponseWriter, _ *http.Request) {
	if s.deps.MediaProxyCtrl != nil {
		raw := s.deps.MediaProxyCtrl.Status()
		sanitized := make(map[string]any, len(raw))
		for k, v := range raw {
			if k == "upstream_url" {
				if u, ok := v.(string); ok {
					sanitized[k] = mediaproxy.SanitizeUpstreamURL(u)
					continue
				}
			}
			sanitized[k] = v
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: sanitized})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"running": s.deps.MediaProxy != nil}})
}

func (s *Server) handleGetMediaProxyConfig(w http.ResponseWriter, r *http.Request) {
	raw, _, _ := s.deps.DB.GetConfig(r.Context(), "NeoWarpConfig")
	if raw != nil && !isRevealParam(r.URL.Query().Get("reveal")) {
		raw = config.MaskStructuredValue("NeoWarpConfig", raw)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: raw})
}

// DefaultMediaProxyConfig 返回 Neo-Warp 302 反代默认配置（未显式传布尔字段时默认开启秒开与预热核心开关）。
func DefaultMediaProxyConfig() mediaproxy.Config {
	return mediaproxy.Config{
		ServerType:              "emby",
		DefaultStorage:          "u115",
		BlockFFprobeOnHit:       true,
		DisableTranscodeForStrm: true,
		PrewarmOnDetail:         true,
		PrewarmOnProgress:       true,
		ModifyBaseHtmlPlayer:    true,
	}
}

func (s *Server) loadBaseMediaProxyConfig(r *http.Request) mediaproxy.Config {
	cfg := DefaultMediaProxyConfig()
	if s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(r.Context(), "NeoWarpConfig"); ok && raw != nil {
			if b, err := json.Marshal(raw); err == nil {
				_ = json.Unmarshal(b, &cfg)
			}
		}
	}
	return cfg
}

func (s *Server) handleSaveMediaProxyConfig(w http.ResponseWriter, r *http.Request) {
	// 以现有落库配置 + 当前实时运行态为底，避免仅保存参数时意外篡改主开关启停态
	baseCfg := s.loadBaseMediaProxyConfig(r)
	cfg := baseCfg
	wasRunning := false
	oldActualAddr := ""
	if s.deps.MediaProxyCtrl != nil {
		if st := s.deps.MediaProxyCtrl.Status(); st != nil {
			wasRunning, _ = st["running"].(bool)
			oldActualAddr, _ = st["listen_addr"].(string)
		}
		cfg.Enabled = wasRunning
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if len(strings.TrimSpace(string(bodyBytes))) > 0 {
		if err := json.Unmarshal(bodyBytes, &cfg); err != nil {
			writeDetailError(w, http.StatusBadRequest, "Neo-Warp 配置格式无效")
			return
		}
		var rawFields map[string]any
		if json.Unmarshal(bodyBytes, &rawFields) == nil {
			if _, hasEnabled := rawFields["enabled"]; !hasEnabled && s.deps.MediaProxyCtrl != nil {
				cfg.Enabled = wasRunning
			}
		}
	}
	// 硬红线与参数前置严格校验（Plex 拦截 / listen_addr 端口校验 / upstream_url 协议主机校验 / ip_bucket_mode 白名单）
	requireEndpoints := cfg.Enabled
	if err := mediaproxy.ValidateConfig(cfg, requireEndpoints, true); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 先完成运行期控制器原子启动/热切换/停机，只有成功后才落盘 DB，杜绝持久化坏配置或 enabled=true 却未运行
	startedNow := false
	if s.deps.MediaProxyCtrl != nil {
		if cfg.Enabled {
			if wasRunning {
				if _, isAtomic := s.deps.MediaProxyCtrl.(*mediaproxy.Controller); !isAtomic {
					if !mediaproxy.IsSameListenEndpoint(baseCfg.ListenAddr, oldActualAddr, cfg.ListenAddr) {
						if _, portStr, err := net.SplitHostPort(strings.TrimSpace(cfg.ListenAddr)); err == nil && portStr != "0" {
							probeLn, perr := net.Listen("tcp", cfg.ListenAddr)
							if perr != nil {
								writeDetailError(w, http.StatusBadRequest, "Neo-Warp 监听新端口失败: "+perr.Error())
								return
							}
							_ = probeLn.Close()
						}
					}
				}
			}
			if err := s.deps.MediaProxyCtrl.Start(r.Context(), cfg); err != nil {
				msg := "Neo-Warp 启动失败: "
				if wasRunning {
					msg = "Neo-Warp 热重载失败: "
				}
				writeDetailError(w, http.StatusBadRequest, msg+err.Error())
				return
			}
			startedNow = !wasRunning
		} else if wasRunning && !cfg.Enabled {
			_ = s.deps.MediaProxyCtrl.Stop(r.Context())
		}
	}

	if err := s.deps.DB.SetConfig(r.Context(), "NeoWarpConfig", cfg); err != nil {
		if startedNow && s.deps.MediaProxyCtrl != nil {
			_ = s.deps.MediaProxyCtrl.Stop(r.Context())
		}
		writeDetailError(w, http.StatusInternalServerError, "保存 Neo-Warp 配置失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "Neo-Warp 配置已保存"})
}

func (s *Server) handleStartMediaProxy(w http.ResponseWriter, r *http.Request) {
	if s.deps.MediaProxyCtrl == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Neo-Warp 控制器未初始化"})
		return
	}
	// 先以默认秒开开关为底叠加 DB 已存 NeoWarpConfig，再叠加本次请求体 JSON
	cfg := s.loadBaseMediaProxyConfig(r)
	if r.Body != nil {
		bodyBytes, _ := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
		if len(strings.TrimSpace(string(bodyBytes))) > 0 {
			if err := json.Unmarshal(bodyBytes, &cfg); err != nil {
				writeDetailError(w, http.StatusBadRequest, "Neo-Warp 启动参数格式无效")
				return
			}
		}
	}
	if err := mediaproxy.ValidateConfig(cfg, true, true); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg.Enabled = true
	if err := s.deps.MediaProxyCtrl.Start(r.Context(), cfg); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	// 启动成功后持久化 enabled=true，与主开关状态保持单一真源
	if s.deps.DB != nil {
		_ = s.deps.DB.SetConfig(r.Context(), "NeoWarpConfig", cfg)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "Neo-Warp 302 反代已启动"})
}

func (s *Server) handleStopMediaProxy(w http.ResponseWriter, r *http.Request) {
	if s.deps.MediaProxyCtrl == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Neo-Warp 控制器未初始化"})
		return
	}
	if err := s.deps.MediaProxyCtrl.Stop(r.Context()); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	// 停止成功后持久化 enabled=false，避免容器重启后与主开关状态冲突
	if s.deps.DB != nil {
		cfg := s.loadBaseMediaProxyConfig(r)
		cfg.Enabled = false
		_ = s.deps.DB.SetConfig(r.Context(), "NeoWarpConfig", cfg)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "Neo-Warp 302 反代已停止"})
}

// ==================== /api/v1/message/* & /api/v1/notification/* ====================

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	page := parseIntQuery(r, "page", 1)
	count := parseIntQuery(r, "count", 30)
	p, _ := PrincipalFromContext(r.Context())
	if p == nil || p.User == nil {
		writeDetailError(w, http.StatusUnauthorized, "未登录或令牌无效")
		return
	}
	var (
		list []db.MessageRow
		err  error
	)
	if p.IsAdmin() {
		list, err = s.deps.DB.ListMessages(r.Context(), page, count)
	} else {
		list, err = s.deps.DB.ListMessagesForUser(r.Context(), p.User.Name, strconv.FormatInt(p.User.ID, 10), page, count)
	}
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询消息记录失败")
		return
	}
	type messageAPIItem struct {
		db.MessageRow
		DateTS int64 `json:"date_ts,omitempty"`
	}
	out := make([]messageAPIItem, len(list))
	for i, row := range list {
		out[i] = messageAPIItem{
			MessageRow: row,
			DateTS:     parseServerDateToUnixMilli(row.RegTime),
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type notificationHistoryItem struct {
	ID      int64  `json:"id"`
	Channel string `json:"channel,omitempty"`
	Source  string `json:"source,omitempty"`
	MType   string `json:"mtype,omitempty"`
	Title   string `json:"title,omitempty"`
	Text    string `json:"text,omitempty"`
	Image   string `json:"image,omitempty"`
	Link    string `json:"link,omitempty"`
	UserID  string `json:"userid,omitempty"`
	RegTime string `json:"reg_time,omitempty"`
	Date    string `json:"date,omitempty"`
	DateTS  int64  `json:"date_ts,omitempty"`
	Action  int    `json:"action"`
	Note    any    `json:"note,omitempty"`
	Read    bool   `json:"read"`
}

const (
	notificationReadStateConfigKey = "NotificationReadState"
	maxTrackedReadNotificationIDs  = 200
)

type notificationUserReadState struct {
	ReadBeforeID int64   `json:"read_before_id"`
	ReadAt       int64   `json:"read_at"`
	ReadIDs      []int64 `json:"read_ids,omitempty"`
}

func notificationReadUserKey(p *Principal) string {
	if p != nil && p.User != nil {
		if p.User.ID > 0 {
			return "uid:" + strconv.FormatInt(p.User.ID, 10)
		}
		if name := strings.TrimSpace(p.User.Name); name != "" {
			return "user:" + name
		}
	}
	return "default"
}

func isSystemNotificationMType(mtype string) bool {
	return mtype == "" ||
		strings.Contains(mtype, "系统") ||
		strings.Contains(mtype, "站点") ||
		strings.Contains(mtype, "插件") ||
		strings.Contains(mtype, "告警")
}

func parseConfigInt64(raw any) int64 {
	switch v := raw.(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	}
	return 0
}

func (s *Server) loadNotificationReadStateMap(ctx context.Context) (map[string]notificationUserReadState, error) {
	out := make(map[string]notificationUserReadState)
	if s.deps.DB == nil {
		return out, nil
	}
	raw, ok, err := s.deps.DB.GetConfigRaw(ctx, notificationReadStateConfigKey)
	if err != nil {
		return nil, err
	}
	if !ok || len(strings.TrimSpace(raw)) == 0 {
		return out, nil
	}
	var parsed map[string]notificationUserReadState
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return out, nil
	}
	for k, st := range parsed {
		if len(st.ReadIDs) > 0 {
			seen := make(map[int64]struct{}, len(st.ReadIDs))
			clean := make([]int64, 0, len(st.ReadIDs))
			for _, id := range st.ReadIDs {
				if id > 0 && id > st.ReadBeforeID {
					if _, dup := seen[id]; !dup {
						seen[id] = struct{}{}
						clean = append(clean, id)
					}
				}
			}
			st.ReadIDs = clean
		}
		out[k] = st
	}
	return out, nil
}

func (s *Server) loadNotificationClearBefore(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{"all": 0, "system": 0, "media": 0}
	if s.deps.DB == nil {
		return out, nil
	}
	raw, ok, err := s.deps.DB.GetConfigRaw(ctx, "NotificationClearBefore")
	if err != nil {
		return nil, err
	}
	if !ok || len(strings.TrimSpace(raw)) == 0 {
		return out, nil
	}
	var parsed map[string]int64
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		for _, k := range []string{"all", "system", "media"} {
			if v, exists := parsed[k]; exists && v > 0 {
				out[k] = v
			}
		}
		return out, nil
	}
	var generic map[string]any
	if err := json.Unmarshal([]byte(raw), &generic); err == nil {
		for _, k := range []string{"all", "system", "media"} {
			if v := parseConfigInt64(generic[k]); v > 0 {
				out[k] = v
			}
		}
	}
	return out, nil
}

func parseMessageTimeMs(regTime string) int64 {
	s := strings.TrimSpace(regTime)
	if s == "" {
		return 0
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		time.RFC3339,
		"2006-01-02T15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// handleGetNotificationMessages 对齐旧版 GET /api/v1/message/notification（供顶栏通知铃铛全站轮询），
// 附带按当前用户持久化的 read 状态，并在启用清理水位线时按过滤后分页补齐避免空页截断。
func (s *Server) handleGetNotificationMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	page := parseIntQuery(r, "page", 1)
	count := parseIntQuery(r, "count", 20)
	if page < 1 {
		page = 1
	}
	if count <= 0 || count > 200 {
		count = 20
	}
	p, _ := PrincipalFromContext(ctx)
	isAdmin := p.IsAdmin()

	clearBefore, err := s.loadNotificationClearBefore(ctx)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取通知清理水位线失败")
		return
	}
	allCutoff := clearBefore["all"]
	sysCutoff := clearBefore["system"]
	mediaCutoff := clearBefore["media"]
	hasCutoff := allCutoff > 0 || sysCutoff > 0 || mediaCutoff > 0

	readMap, err := s.loadNotificationReadStateMap(ctx)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取通知已读状态失败")
		return
	}
	readState := readMap[notificationReadUserKey(p)]
	readIDSet := make(map[int64]bool, len(readState.ReadIDs))
	for _, rid := range readState.ReadIDs {
		readIDSet[rid] = true
	}

	fetchBatch := func(batchPage, batchSize int) ([]db.MessageRow, error) {
		if isAdmin || p == nil || p.User == nil {
			return s.deps.DB.ListMessages(ctx, batchPage, batchSize)
		}
		return s.deps.DB.ListMessagesForUser(ctx, p.User.Name, strconv.FormatInt(p.User.ID, 10), batchPage, batchSize)
	}

	toHistoryItem := func(row db.MessageRow, ts int64) notificationHistoryItem {
		var isRead bool
		if row.ID > 0 && readState.ReadBeforeID > 0 {
			// 有自增主键 ID 水位线时严格按 ID 判定，彻底避免秒级 reg_time 截断导致同秒内新到达通知被误标已读
			isRead = row.ID <= readState.ReadBeforeID || readIDSet[row.ID]
		} else {
			isRead = (readState.ReadAt > 0 && ts > 0 && ts <= readState.ReadAt) || readIDSet[row.ID]
		}
		return notificationHistoryItem{
			ID:      row.ID,
			Channel: row.Channel,
			Source:  row.Source,
			MType:   row.MType,
			Title:   row.Title,
			Text:    row.Text,
			Image:   row.Image,
			Link:    row.Link,
			UserID:  row.UserID,
			RegTime: row.RegTime,
			Date:    row.RegTime,
			DateTS:  ts,
			Action:  row.Action,
			Note:    row.Note,
			Read:    isRead,
		}
	}

	shouldInclude := func(row db.MessageRow, ts int64) bool {
		if !isAdmin && p != nil && p.User != nil && row.UserID != "" && row.UserID != p.User.Name && row.UserID != strconv.FormatInt(p.User.ID, 10) {
			return false
		}
		if ts > 0 {
			if allCutoff > 0 && ts <= allCutoff {
				return false
			}
			isSystem := isSystemNotificationMType(row.MType)
			if isSystem && sysCutoff > 0 && ts <= sysCutoff {
				return false
			}
			if !isSystem && mediaCutoff > 0 && ts <= mediaCutoff {
				return false
			}
		}
		return true
	}

	out := make([]notificationHistoryItem, 0, count)
	if !hasCutoff {
		rows, err := fetchBatch(page, count)
		if err != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询通知消息失败")
			return
		}
		for _, row := range rows {
			ts := parseMessageTimeMs(row.RegTime)
			if !shouldInclude(row, ts) {
				continue
			}
			out = append(out, toHistoryItem(row, ts))
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	// 启用了按分类/全量清理水位线时，按批扫描直至凑满目标页或到达安全扫描上限，防止按分类清理后出现空页截断
	batchSize := count * 2
	if batchSize < 50 {
		batchSize = 50
	}
	if batchSize > 200 {
		batchSize = 200
	}
	const maxScanBatches = 20
	maxTotal := maxScanBatches * batchSize
	if page-1 > (maxTotal-1)/count {
		writeJSON(w, http.StatusOK, out)
		return
	}
	skip := (page - 1) * count
	target := skip + count
	seenIDs := make(map[int64]struct{}, target)
	matched := 0
	for scanPage := 1; scanPage <= maxScanBatches && matched < target; scanPage++ {
		rows, err := fetchBatch(scanPage, batchSize)
		if err != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询通知消息失败")
			return
		}
		allOlderThanAllCutoff := allCutoff > 0 && len(rows) > 0
		for _, row := range rows {
			if row.ID > 0 {
				if _, dup := seenIDs[row.ID]; dup {
					continue
				}
				seenIDs[row.ID] = struct{}{}
			}
			ts := parseMessageTimeMs(row.RegTime)
			if allOlderThanAllCutoff && (ts <= 0 || ts > allCutoff) {
				allOlderThanAllCutoff = false
			}
			if !shouldInclude(row, ts) {
				continue
			}
			if matched >= skip && len(out) < count {
				out = append(out, toHistoryItem(row, ts))
			}
			matched++
			if matched >= target {
				break
			}
		}
		if len(rows) < batchSize || allOlderThanAllCutoff {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleMarkNotificationRead 持久化当前用户的通知已读状态（支持单条 id 标记或全部已读水位线），跨浏览器/设备实时同步。
func (s *Server) handleMarkNotificationRead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "数据库未初始化")
		return
	}
	var req struct {
		ID     int64 `json:"id"`
		UpToID int64 `json:"up_to_id"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 8*1024))
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, "读取请求体失败")
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				writeDetailError(w, http.StatusBadRequest, "无效的通知已读请求参数")
				return
			}
		}
	}
	if req.ID < 0 || req.UpToID < 0 {
		writeDetailError(w, http.StatusBadRequest, "通知 ID 不能为负数")
		return
	}

	p, _ := PrincipalFromContext(ctx)
	isAdmin := p.IsAdmin()
	userKey := notificationReadUserKey(p)

	var (
		maxVisibleID int64
		maxErr       error
	)
	if isAdmin || p == nil || p.User == nil {
		maxVisibleID, maxErr = s.deps.DB.MaxMessageID(ctx)
	} else {
		maxVisibleID, maxErr = s.deps.DB.MaxMessageIDForUser(ctx, p.User.Name, strconv.FormatInt(p.User.ID, 10))
	}
	if maxErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询最新通知水位线失败")
		return
	}

	s.notifyReadMu.Lock()
	stateMap, loadErr := s.loadNotificationReadStateMap(ctx)
	if loadErr != nil {
		s.notifyReadMu.Unlock()
		writeDetailError(w, http.StatusInternalServerError, "读取通知已读状态失败")
		return
	}
	st := stateMap[userKey]
	changed := false
	if req.ID > 0 {
		// 仅记录当前已存在的合法消息 ID，防止未来 ID 污染或越界静默预标
		if maxVisibleID > 0 && req.ID <= maxVisibleID && req.ID > st.ReadBeforeID {
			exists := false
			for _, id := range st.ReadIDs {
				if id == req.ID {
					exists = true
					break
				}
			}
			if !exists {
				st.ReadIDs = append(st.ReadIDs, req.ID)
				if len(st.ReadIDs) > maxTrackedReadNotificationIDs {
					st.ReadIDs = st.ReadIDs[len(st.ReadIDs)-maxTrackedReadNotificationIDs:]
				}
				changed = true
			}
		}
	} else if maxVisibleID > 0 {
		// 全部已读：严格封顶于服务端真实 maxVisibleID（避免伪造超大 up_to_id 永久静音），
		// 同时尊重客户端传入的较小 up_to_id（避免将尚未展示的新到达消息误标已读）
		targetID := maxVisibleID
		if req.UpToID > 0 && req.UpToID < targetID {
			targetID = req.UpToID
		}
		if targetID > st.ReadBeforeID {
			st.ReadBeforeID = targetID
			changed = true
		}
		nowMs := time.Now().UnixMilli()
		if nowMs > st.ReadAt {
			st.ReadAt = nowMs
			changed = true
		}
		if len(st.ReadIDs) > 0 {
			pruned := st.ReadIDs[:0]
			for _, id := range st.ReadIDs {
				if id > st.ReadBeforeID {
					pruned = append(pruned, id)
				}
			}
			if len(pruned) != len(st.ReadIDs) {
				st.ReadIDs = pruned
				changed = true
			}
		}
	}
	var saveErr error
	if changed {
		stateMap[userKey] = st
		saveErr = s.deps.DB.SetConfig(ctx, notificationReadStateConfigKey, stateMap)
	}
	s.notifyReadMu.Unlock()

	if saveErr != nil {
		if errors.Is(saveErr, context.Canceled) {
			return
		}
		writeDetailError(w, http.StatusInternalServerError, "保存通知已读状态失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"read_before_id": st.ReadBeforeID,
			"read_at":        st.ReadAt,
			"read_ids":       st.ReadIDs,
		},
	})
}

// handleClearNotificationMessages 对齐旧版 DELETE /api/v1/message/notification（记录清理水位线）。
func (s *Server) handleClearNotificationMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "数据库未初始化")
		return
	}
	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope == "" {
		scope = "all"
	}
	if scope != "all" && scope != "system" && scope != "media" {
		writeDetailError(w, http.StatusBadRequest, "无效的通知清理范围，仅支持 all/system/media")
		return
	}
	s.notifyReadMu.Lock()
	val, loadErr := s.loadNotificationClearBefore(ctx)
	var saveErr error
	if loadErr == nil {
		val[scope] = time.Now().UnixMilli()
		saveErr = s.deps.DB.SetConfig(ctx, "NotificationClearBefore", val)
	}
	s.notifyReadMu.Unlock()

	if loadErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取通知清理水位线失败")
		return
	}
	if saveErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "记录通知清理水位线失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    map[string]any{"clear_before": val},
	})
}

const maxWebMessageFieldBytes = 16 * 1024

func (s *Server) handlePostWebMessage(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var req struct {
		Title   string `json:"title"`
		Text    string `json:"text"`
		Content string `json:"content"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "消息格式无效")
		return
	}
	title := strings.TrimSpace(req.Title)
	content := strings.TrimSpace(req.Text)
	if content == "" {
		content = strings.TrimSpace(req.Content)
	}
	if title == "" && content == "" {
		writeDetailError(w, http.StatusBadRequest, "消息标题和内容不能同时为空")
		return
	}
	if len(title) > maxWebMessageFieldBytes || len(content) > maxWebMessageFieldBytes {
		writeDetailError(w, http.StatusBadRequest, "消息单字段长度不能超过 16KB")
		return
	}
	uname := ""
	if p != nil && p.User != nil {
		uname = p.User.Name
	}
	if err := s.deps.DB.InsertMessage(r.Context(), &db.MessageRow{
		Channel: "web", Source: uname, MType: "交互", Title: title, Text: content, UserID: uname, Action: 0,
	}); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "持久化 Web 消息失败",
				"user", uname,
				"title", title,
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusInternalServerError, APIResponse{
			Success: false,
			Message: "保存消息失败，请稍后重试",
		})
		return
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(r.Context(), domain.EventMessageAction, map[string]any{"channel": "web", "user": uname, "title": title, "text": content})
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleListNotificationTemplates(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: s.deps.TemplateSandbox.ListBuiltins()})
}

func (s *Server) handlePreviewNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TitleTemplate string         `json:"title_template"`
		TextTemplate  string         `json:"text_template"`
		Variables     map[string]any `json:"variables,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "模板预览参数无效")
		return
	}
	vars := req.Variables
	if len(vars) == 0 {
		vars = notify.DefaultPreviewSampleVars()
	}
	preview, err := s.deps.TemplateSandbox.Preview(req.TitleTemplate, req.TextTemplate, vars)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: preview})
}

// ==================== /api/v1/webhook (Emby 删片确认 + TG Webhook) ====================

func extractWebhookTokens(r *http.Request) []string {
	var out []string
	for _, raw := range []string{
		r.URL.Query().Get("token"),
		r.URL.Query().Get("apikey"),
		r.Header.Get("X-API-Key"),
		extractBearerToken(r),
	} {
		if tok := strings.TrimSpace(raw); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

func (s *Server) configuredAPIToken(ctx context.Context) string {
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil {
		if tok := strings.TrimSpace(s.deps.Config.Bootstrap.GetAPIToken()); tok != "" {
			return tok
		}
	}
	if s.deps.DB != nil {
		if raw, ok, err := s.deps.DB.GetConfig(ctx, config.EnvConfigKeyPrefix+"API_TOKEN"); err == nil && ok {
			if tok, ok2 := raw.(string); ok2 && strings.TrimSpace(tok) != "" {
				return strings.TrimSpace(tok)
			}
		}
	}
	return ""
}

func (s *Server) verifyWebhookAPIToken(ctx context.Context, tok string) bool {
	trimmed := strings.TrimSpace(tok)
	if trimmed == "" || strings.HasPrefix(trimmed, "mpm_") {
		return false
	}
	if s.deps.Auth != nil {
		return s.deps.Auth.VerifyAPIToken(trimmed)
	}
	expected := s.configuredAPIToken(ctx)
	if expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(trimmed), []byte(expected)) == 1
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hasAPIToken := s.configuredAPIToken(ctx) != "" || (s.deps.Config == nil && s.deps.Auth != nil)
	if !hasAPIToken {
		writeDetailError(w, http.StatusUnauthorized, "Webhook 未配置 API_TOKEN 鉴权密钥")
		return
	}
	tokens := extractWebhookTokens(r)
	if len(tokens) == 0 {
		writeDetailError(w, http.StatusUnauthorized, "Webhook 缺少有效鉴权 token")
		return
	}
	for _, tok := range tokens {
		if !s.verifyWebhookAPIToken(ctx, tok) {
			writeDetailError(w, http.StatusUnauthorized, "Webhook token 校验不通过")
			return
		}
	}
	ev, err := mediaserver.ParseHTTPWebhook(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	var confirm *mediaserver.DeleteConfirmRecord
	if s.deps.WebhookProc != nil {
		var whErr error
		confirm, whErr = s.deps.WebhookProc.HandleWebhook(ctx, ev)
		// 仅在 WebhookProc 未注入 Publisher 时由路由兜底发布一次，杜绝 EventWebhookReceived 双重广播
		if s.deps.WebhookProc.Publisher == nil && s.deps.Bus != nil && ev != nil {
			s.deps.Bus.Publish(ctx, domain.EventWebhookReceived, ev)
		}
		if whErr != nil {
			writeDetailError(w, http.StatusBadRequest, whErr.Error())
			return
		}
	} else if s.deps.Bus != nil && ev != nil {
		s.deps.Bus.Publish(ctx, domain.EventWebhookReceived, ev)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: confirm})
}

func (s *Server) handleTelegramWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tgCli := s.telegramClient()
	secretHeader := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
	if tgCli != nil && tgCli.HasWebhookSecret() {
		if !tgCli.VerifyWebhookSecret(secretHeader) {
			writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook Secret 校验不通过")
			return
		}
	} else {
		if s.configuredAPIToken(ctx) == "" && !(s.deps.Config == nil && s.deps.Auth != nil) {
			writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook 未配置鉴权密钥")
			return
		}
		tokens := extractWebhookTokens(r)
		if len(tokens) == 0 {
			writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook 缺少有效鉴权 token")
			return
		}
		for _, tok := range tokens {
			if !s.verifyWebhookAPIToken(ctx, tok) {
				writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook token 校验不通过")
				return
			}
		}
	}

	if tgCli == nil || s.deps.TelegramHandler == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: true})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, "读取 Telegram Webhook 请求体失败")
		return
	}
	if err := tgCli.HandleVerifiedWebhookUpdate(ctx, body, *s.deps.TelegramHandler); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

type cloud115AvatarCacheEntry struct {
	url         string
	contentType string
	data        []byte
	fetchedAt   time.Time
}

var (
	cloud115AvatarCacheMu sync.RWMutex
	cloud115AvatarCache   cloud115AvatarCacheEntry
)

// handleCloud115Avatar 代理并缓存当前 115 账号头像，自动回退公共 DNS 绕过局域网失效 CDN 节点。
func (s *Server) handleCloud115Avatar(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cloud115 == nil || !s.deps.Cloud115.HasOpenAPIChannel() {
		http.NotFound(w, r)
		return
	}
	uCtx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	info, err := s.deps.Cloud115.AccountInfo(uCtx)
	cancel()
	if err != nil || info == nil || strings.TrimSpace(info.Avatar) == "" {
		http.NotFound(w, r)
		return
	}
	rawURL := strings.TrimSpace(info.Avatar)

	cloud115AvatarCacheMu.RLock()
	cached := cloud115AvatarCache
	cloud115AvatarCacheMu.RUnlock()
	if cached.url == rawURL && len(cached.data) > 0 && time.Since(cached.fetchedAt) < 6*time.Hour {
		w.Header().Set("Content-Type", cached.contentType)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(cached.data)
		return
	}

	data, ct, fetchErr := s.fetchCloud115AvatarBytes(r.Context(), rawURL)
	if fetchErr != nil || len(data) == 0 {
		http.Error(w, "avatar unavailable", http.StatusBadGateway)
		return
	}

	cloud115AvatarCacheMu.Lock()
	cloud115AvatarCache = cloud115AvatarCacheEntry{
		url:         rawURL,
		contentType: ct,
		data:        data,
		fetchedAt:   time.Now(),
	}
	cloud115AvatarCacheMu.Unlock()

	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(data)
}

func (s *Server) fetchCloud115AvatarBytes(ctx context.Context, rawURL string) ([]byte, string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, "", http.ErrNotSupported
	}
	host := strings.ToLower(parsed.Hostname())
	if !strings.HasSuffix(host, ".115.com") && host != "115.com" && !strings.HasSuffix(host, ".115cdn.net") {
		return nil, "", http.ErrNotSupported
	}

	tryFetch := func(tr *http.Transport, timeout time.Duration) ([]byte, string, error) {
		defer tr.CloseIdleConnections()
		cli := &http.Client{Transport: tr, Timeout: timeout}
		req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if rErr != nil {
			return nil, "", rErr
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36")
		req.Header.Set("Referer", "https://115.com/")
		resp, doErr := cli.Do(req)
		if doErr != nil {
			return nil, "", doErr
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, "", http.ErrBodyNotAllowed
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		if readErr != nil || len(body) == 0 {
			return nil, "", readErr
		}
		ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if ct == "" || !strings.HasPrefix(strings.ToLower(ct), "image/") {
			ct = http.DetectContentType(body)
		}
		return body, ct, nil
	}

	// 1. 优先尝试系统默认网络（2.5s 快速失败，避免撞死黑洞 CDN IP 拖慢首屏）
	if data, ct, err := tryFetch(&http.Transport{
		DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
	}, 3*time.Second); err == nil {
		return data, ct, nil
	}

	// 2. 回退国内公共 DNS（阿里 223.5.5.5 / 腾讯 119.29.29.29）做标准 TLS 证书校验直连，绕开软路由失效 CDN 解析
	for _, dnsAddr := range []string{"223.5.5.5:53", "119.29.29.29:53"} {
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(dCtx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(dCtx, "udp", dnsAddr)
			},
		}
		dialer := &net.Dialer{Timeout: 2500 * time.Millisecond, Resolver: resolver}
		tr := &http.Transport{DialContext: dialer.DialContext}
		if data, ct, err := tryFetch(tr, 4*time.Second); err == nil {
			return data, ct, nil
		}
	}

	// 3. 最后兜底尝试已配置的全局代理（若存在）
	if s.deps.Config != nil {
		if rawProxy, ok := s.deps.Config.GetRuntimeEnv(ctx, "PROXY_HOST"); ok && rawProxy != nil {
			if proxyStr, ok := rawProxy.(string); ok && strings.TrimSpace(proxyStr) != "" {
				if pURL, pErr := url.Parse(strings.TrimSpace(proxyStr)); pErr == nil {
					tr := &http.Transport{
						Proxy:       http.ProxyURL(pURL),
						DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
					}
					if data, ct, err := tryFetch(tr, 5*time.Second); err == nil {
						return data, ct, nil
					}
				}
			}
		}
	}
	return nil, "", context.DeadlineExceeded
}
