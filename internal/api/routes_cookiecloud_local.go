package api

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

const (
	localCookieCloudBanner  = "Hello MoviePilot! COOKIECLOUD API ROOT = /cookiecloud"
	maxCookieCloudBodyBytes = 16 << 20 // 16MB 解压后上限，防止压缩炸弹
)

var validCookieCloudUUIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (s *Server) registerLocalCookieCloudRoutes() {
	for _, prefix := range []string{"/cookiecloud", "/api/v1/cookiecloud"} {
		s.mux.HandleFunc("GET "+prefix, s.handleLocalCookieCloudRoot)
		s.mux.HandleFunc("GET "+prefix+"/{$}", s.handleLocalCookieCloudRoot)
		s.mux.HandleFunc("POST "+prefix, s.handleLocalCookieCloudRoot)
		s.mux.HandleFunc("POST "+prefix+"/{$}", s.handleLocalCookieCloudRoot)
		s.mux.HandleFunc("POST "+prefix+"/update", s.handleLocalCookieCloudUpdate)
		s.mux.HandleFunc("POST "+prefix+"/update/{$}", s.handleLocalCookieCloudUpdate)
		s.mux.HandleFunc("GET "+prefix+"/get/{uuid}", s.handleLocalCookieCloudGet)
		s.mux.HandleFunc("POST "+prefix+"/get/{uuid}", s.handleLocalCookieCloudPostGet)
	}
}

func (s *Server) isLocalCookieCloudEnabled(ctx context.Context) bool {
	if s.deps.Config != nil && s.deps.Config.GetBool(ctx, "COOKIECLOUD_ENABLE_LOCAL", false) {
		return true
	}
	if s.deps.DB != nil {
		if rawSN, ok, err := s.deps.DB.GetConfig(ctx, "SiteNetwork"); err == nil && ok && rawSN != nil {
			if snMap, isMap := rawSN.(map[string]any); isMap {
				if v, has := snMap["cookiecloud_enable_local"]; has {
					switch val := v.(type) {
					case bool:
						return val
					case string:
						low := strings.ToLower(strings.TrimSpace(val))
						return low == "true" || low == "1" || low == "yes" || low == "on"
					}
				}
			}
		}
	}
	return false
}

func (s *Server) localCookieCloudDir() string {
	cfgDir := "./config"
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil && strings.TrimSpace(s.deps.Config.Bootstrap.ConfigDir) != "" {
		cfgDir = strings.TrimSpace(s.deps.Config.Bootstrap.ConfigDir)
	}
	return filepath.Join(cfgDir, "cookies")
}

func (s *Server) ensureLocalCookieCloudEnabled(w http.ResponseWriter, r *http.Request) bool {
	if !s.isLocalCookieCloudEnabled(r.Context()) {
		writeDetailError(w, http.StatusBadRequest, "本地CookieCloud服务器未启用")
		return false
	}
	return true
}

func (s *Server) verifyLocalCookieCloudUpdateAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.deps.Config == nil {
		return true
	}
	expected := strings.TrimSpace(s.deps.Config.GetString(r.Context(), "COOKIECLOUD_AUTH_HEADER", ""))
	if expected == "" {
		return true
	}
	provided := strings.TrimSpace(r.Header.Get("X-CookieCloud-Auth"))
	if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		writeDetailError(w, http.StatusForbidden, "CookieCloud认证失败")
		return false
	}
	return true
}

func readCookieCloudRequestBytes(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	var reader io.Reader = r.Body
	if strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(io.LimitReader(r.Body, maxCookieCloudBodyBytes))
		if err != nil {
			return nil, fmt.Errorf("解压 gzip 请求体失败: %w", err)
		}
		defer gz.Close()
		reader = gz
	}
	raw, err := io.ReadAll(io.LimitReader(reader, maxCookieCloudBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCookieCloudBodyBytes {
		return nil, fmt.Errorf("CookieCloud 载荷超过上限 (%d bytes)", maxCookieCloudBodyBytes)
	}
	return raw, nil
}

func (s *Server) resolveSafeCookieCloudFilePath(uuid string) (string, string, error) {
	cleanUUID := strings.TrimSpace(uuid)
	if !validCookieCloudUUIDRe.MatchString(cleanUUID) {
		return "", "", fmt.Errorf("非法的 CookieCloud UUID")
	}
	baseDir, err := filepath.Abs(s.localCookieCloudDir())
	if err != nil || baseDir == "" {
		return "", "", fmt.Errorf("解析本地 CookieCloud 目录失败")
	}
	targetPath, err := filepath.Abs(filepath.Join(baseDir, cleanUUID+".json"))
	if err != nil || !strings.HasPrefix(targetPath, baseDir+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("越界的本地 CookieCloud 路径")
	}
	return baseDir, targetPath, nil
}

func (s *Server) handleLocalCookieCloudRoot(w http.ResponseWriter, r *http.Request) {
	if !s.ensureLocalCookieCloudEnabled(w, r) {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(localCookieCloudBanner))
}

func (s *Server) handleLocalCookieCloudUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.ensureLocalCookieCloudEnabled(w, r) {
		return
	}
	if !s.verifyLocalCookieCloudUpdateAuth(w, r) {
		return
	}
	rawBody, err := readCookieCloudRequestBytes(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}

	var payload struct {
		UUID      string `json:"uuid"`
		Encrypted string `json:"encrypted"`
	}
	trimmed := strings.TrimSpace(string(rawBody))
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			writeDetailError(w, http.StatusBadRequest, "解析 CookieCloud JSON 失败")
			return
		}
	} else {
		vals, perr := url.ParseQuery(string(rawBody))
		if perr != nil {
			writeDetailError(w, http.StatusBadRequest, "解析 CookieCloud 表单数据失败")
			return
		}
		payload.UUID = vals.Get("uuid")
		payload.Encrypted = vals.Get("encrypted")
	}

	payload.UUID = strings.TrimSpace(payload.UUID)
	payload.Encrypted = strings.TrimSpace(payload.Encrypted)
	if payload.UUID == "" || payload.Encrypted == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少 uuid 或 encrypted 字段")
		return
	}

	baseDir, targetPath, err := s.resolveSafeCookieCloudFilePath(payload.UUID)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"action": "error"})
		return
	}

	storedBytes, err := json.Marshal(map[string]string{"encrypted": payload.Encrypted})
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"action": "error"})
		return
	}
	tmpFile, err := os.CreateTemp(baseDir, ".cc-*.tmp")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"action": "error"})
		return
	}
	tmpName := tmpFile.Name()
	_, werr := tmpFile.Write(storedBytes)
	cerr := tmpFile.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmpName)
		writeJSON(w, http.StatusOK, map[string]any{"action": "error"})
		return
	}
	_ = os.Chmod(tmpName, 0o600)
	if err := os.Rename(tmpName, targetPath); err != nil {
		_ = os.Remove(tmpName)
		writeJSON(w, http.StatusOK, map[string]any{"action": "error"})
		return
	}

	readBack, rerr := os.ReadFile(targetPath)
	if rerr != nil || string(readBack) != string(storedBytes) {
		writeJSON(w, http.StatusOK, map[string]any{"action": "error"})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "内置本地 CookieCloud 已接收浏览器同步数据",
			"uuid", payload.UUID,
			"cipher_len", len(payload.Encrypted),
		)
	}
	writeJSON(w, http.StatusOK, map[string]any{"action": "done"})
}

func (s *Server) loadLocalCookieCloudEncrypted(w http.ResponseWriter, uuid string) (string, bool) {
	_, targetPath, err := s.resolveSafeCookieCloudFilePath(uuid)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	raw, err := os.ReadFile(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeDetailError(w, http.StatusNotFound, "Item not found")
			return "", false
		}
		writeDetailError(w, http.StatusInternalServerError, "读取本地 CookieCloud 数据失败")
		return "", false
	}
	var env struct {
		Encrypted string `json:"encrypted"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || strings.TrimSpace(env.Encrypted) == "" {
		writeDetailError(w, http.StatusInternalServerError, "本地 CookieCloud 数据格式无效")
		return "", false
	}
	return env.Encrypted, true
}

func (s *Server) handleLocalCookieCloudGet(w http.ResponseWriter, r *http.Request) {
	if !s.ensureLocalCookieCloudEnabled(w, r) {
		return
	}
	if !s.verifyLocalCookieCloudUpdateAuth(w, r) {
		return
	}
	uuid := strings.TrimSpace(r.PathValue("uuid"))
	encrypted, ok := s.loadLocalCookieCloudEncrypted(w, uuid)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"encrypted": encrypted})
}

func (s *Server) handleLocalCookieCloudPostGet(w http.ResponseWriter, r *http.Request) {
	if !s.ensureLocalCookieCloudEnabled(w, r) {
		return
	}
	if !s.verifyLocalCookieCloudUpdateAuth(w, r) {
		return
	}
	uuid := strings.TrimSpace(r.PathValue("uuid"))
	encrypted, ok := s.loadLocalCookieCloudEncrypted(w, uuid)
	if !ok {
		return
	}

	rawBody, err := readCookieCloudRequestBytes(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	trimmed := strings.TrimSpace(string(rawBody))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		writeJSON(w, http.StatusOK, map[string]string{"encrypted": encrypted})
		return
	}

	var password string
	var hasPasswordField bool
	if strings.HasPrefix(trimmed, "{") {
		var bodyMap map[string]json.RawMessage
		if err := json.Unmarshal(rawBody, &bodyMap); err != nil {
			writeDetailError(w, http.StatusBadRequest, "解析请求体失败")
			return
		}
		if rawPwd, exists := bodyMap["password"]; exists {
			hasPasswordField = true
			_ = json.Unmarshal(rawPwd, &password)
		}
	} else {
		vals, perr := url.ParseQuery(trimmed)
		if perr == nil && vals.Has("password") {
			hasPasswordField = true
			password = vals.Get("password")
		}
	}

	if !hasPasswordField {
		writeJSON(w, http.StatusOK, map[string]string{"encrypted": encrypted})
		return
	}

	const decryptRateScope = "local_cookiecloud_decrypt"
	clientIP := clientIPFromRequest(r)
	if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
		if allowed, retry := s.deps.Auth.RateLimiter.Check(decryptRateScope, clientIP, uuid); !allowed {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "内置本地 CookieCloud 解密被防爆破限流拦截",
					"uuid", uuid,
					"client_ip", clientIP,
					"reason", "rate_limited",
					"retry_after", retry,
				)
			}
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeDetailError(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
			return
		}
	}

	passphrase := indexer.DeriveCookieCloudKey(uuid, password)
	plaintext, derr := indexer.DecryptCryptoJSAESCBC(encrypted, passphrase)
	if derr != nil {
		if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
			s.deps.Auth.RateLimiter.RecordFailure(decryptRateScope, clientIP, uuid)
		}
		writeDetailError(w, http.StatusBadRequest, "解密 CookieCloud 数据失败")
		return
	}
	var decoded map[string]any
	if err := json.Unmarshal(plaintext, &decoded); err != nil {
		if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
			s.deps.Auth.RateLimiter.RecordFailure(decryptRateScope, clientIP, uuid)
		}
		writeDetailError(w, http.StatusBadRequest, "解析解密后的 CookieCloud 数据失败")
		return
	}
	if _, hasCookieData := decoded["cookie_data"]; !hasCookieData {
		if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
			s.deps.Auth.RateLimiter.RecordFailure(decryptRateScope, clientIP, uuid)
		}
		writeDetailError(w, http.StatusBadRequest, "解密后的 CookieCloud 数据缺少 cookie_data")
		return
	}
	if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
		s.deps.Auth.RateLimiter.RecordSuccess(decryptRateScope, uuid)
	}
	writeJSON(w, http.StatusOK, decoded)
}
