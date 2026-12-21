package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func (s *Server) currentStrmRuntimeConfig(r *http.Request) StrmRuntimeConfig {
	return LoadStrmRuntimeConfig(r.Context(), s.deps.DB, s.deps.DefaultStrmRoot, s.deps.DefaultRedirectBaseURL)
}

func (s *Server) strmOutputDirGuardOptions() domain.PathGuardOptions {
	opts := s.localPathGuardOptions(false, false)
	if defRoot := strings.TrimSpace(s.deps.DefaultStrmRoot); defRoot != "" && !domain.HasDotDotSegment(defRoot) {
		cleanDef := filepath.Clean(defRoot)
		if filepath.IsAbs(cleanDef) && cleanDef != "/" && cleanDef != "." {
			isExactProtected := strings.EqualFold(filepath.ToSlash(cleanDef), "/config")
			for _, pd := range opts.ProtectedDirs {
				if strings.EqualFold(filepath.Clean(pd), cleanDef) {
					isExactProtected = true
					break
				}
			}
			if !isExactProtected {
				opts.AllowedSubtrees = []string{cleanDef}
			}
		}
	}
	return opts
}

func (s *Server) validateSafeStrmOutputDir(rawDir string) (string, int, string) {
	opts := s.strmOutputDirGuardOptions()
	clean, status, msg := domain.ValidateSafeLocalPath(rawDir, opts)
	if status != domain.PathStatusOK {
		return "", status, msg
	}
	if domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", http.StatusForbidden, "禁止将受保护的系统或配置目录及其上级目录设为 STRM 输出目录"
	}
	return clean, 0, ""
}

func (s *Server) handleCloudStrmOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rtCfg := s.currentStrmRuntimeConfig(r)

	var totalStrm, miReady, miPending, miFailed int64
	if s.deps.DB != nil {
		totalStrm, _ = s.deps.DB.CountStrmRecords(ctx)
		miReady, miPending, miFailed, _ = s.deps.DB.CountStrmRecordMediaInfoStats(ctx)
	}

	var genStatus strm.GenerateStatus
	if s.deps.StrmGenerator != nil {
		genStatus = s.deps.StrmGenerator.Status()
	}

	sampleURL := ""
	if s.deps.StrmWriter != nil {
		sampleRel, _ := domain.NewMediaRelPath("电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv")
		sampleStorage := NormalizeCloudStorageSlug(r.URL.Query().Get("storage"))
		if sampleStorage == "" {
			sampleStorage = "u115"
		}
		sampleInput := strm.WriteInput{
			MediaRelPath: sampleRel,
			StorageSlug:  sampleStorage,
			CloudPath:    "/media/电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv",
		}
		if sampleStorage == "u139" {
			sampleInput.RemoteFileID = "Y3B2f139demofileid8899"
		} else {
			sampleInput.PickCode = "ea1b2c3d4e5f"
		}
		if qTpl, hasParam := r.URL.Query()["template"]; hasParam {
			rawTpl := qTpl[0]
			if err := strm.ValidateURLTemplate(rawTpl, s.deps.StrmWriter.HasSigningSecret()); err != nil {
				writeDetailError(w, http.StatusBadRequest, err.Error())
				return
			}
			tpl := strings.TrimSpace(rawTpl)
			effBase := ResolveEffectiveRedirectBaseURL(ctx, s.deps.DB, tpl, s.deps.DefaultRedirectBaseURL)
			sampleURL = s.deps.StrmWriter.PreviewRedirectURL(effBase, tpl, sampleInput)
		} else {
			sampleURL = s.deps.StrmWriter.PreviewRedirectURL(rtCfg.EffectiveRedirectURL, rtCfg.StrmURLTemplate, sampleInput)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": map[string]any{
			"config":            rtCfg,
			"mappings":          rtCfg.EffectiveMappings,
			"custom_mappings":   rtCfg.CustomMappings,
			"total_strm":        totalStrm,
			"mediainfo_ready":   miReady,
			"mediainfo_pending": miPending,
			"mediainfo_failed":  miFailed,
			"sample_strm_url":   sampleURL,
			"generate_status":   genStatus,
		},
	})
}

func (s *Server) handleCloudStrmSaveMappings(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusInternalServerError, "数据库未初始化")
		return
	}
	var rawBody json.RawMessage
	if err := decodeJSONBody(r, &rawBody); err != nil {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数无效")
		return
	}
	trimmedRaw := bytes.TrimSpace(rawBody)
	if len(trimmedRaw) == 0 || bytes.Equal(trimmedRaw, []byte("null")) || trimmedRaw[0] != '{' {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数必须为非空 JSON 对象")
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmedRaw, &rawFields); err != nil {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数无效")
		return
	}
	if rawCM, hasCM := rawFields["custom_mappings"]; hasCM && bytes.Equal(bytes.TrimSpace(rawCM), []byte("null")) {
		writeDetailError(w, http.StatusBadRequest, "custom_mappings 不能为 null（清空请显式传入 []）")
		return
	}
	if rawSP, hasSP := rawFields["staging_prefixes"]; hasSP && bytes.Equal(bytes.TrimSpace(rawSP), []byte("null")) {
		writeDetailError(w, http.StatusBadRequest, "staging_prefixes 不能为 null（清空请显式传入 []）")
		return
	}
	var req struct {
		CustomMappings  *[]strm.SyncMapping `json:"custom_mappings"`
		StagingPrefixes *[]string           `json:"staging_prefixes"`
	}
	if err := json.Unmarshal(trimmedRaw, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数无效")
		return
	}
	ctx := r.Context()
	// 合并写回 U115StrmConfig，保留原有其他字段
	merged := make(map[string]any)
	if raw, ok, err := s.deps.DB.GetConfig(ctx, U115StrmConfigKey); err == nil && ok && raw != nil {
		if m, isM := raw.(map[string]any); isM {
			for k, v := range m {
				merged[k] = v
			}
		} else if b, merr := json.Marshal(raw); merr == nil {
			_ = json.Unmarshal(b, &merged)
		}
	}
	rtCfg := s.currentStrmRuntimeConfig(r)
	effectiveStaging := rtCfg.StagingPrefixes
	var cleanStaging []string
	if req.StagingPrefixes != nil {
		cleanStaging = make([]string, 0, len(*req.StagingPrefixes))
		for _, sp := range *req.StagingPrefixes {
			if t := strings.TrimSpace(sp); t != "" {
				cleanStaging = append(cleanStaging, t)
			}
		}
		effectiveStaging = cleanStaging
	}
	if req.CustomMappings != nil {
		cleanCustom := make([]strm.SyncMapping, 0, len(*req.CustomMappings))
		for i, m := range *req.CustomMappings {
			cDir := normalizeCloudDir(m.CloudDir)
			if cDir == "" {
				continue
			}
			if strm.IsStagingCloudPath(cDir, effectiveStaging) {
				writeJSON(w, http.StatusOK, APIResponse{
					Success: false,
					Message: fmt.Sprintf("禁止将中转目录 %s 添加为 STRM 同步目录", cDir),
				})
				return
			}
			strmDir := strings.TrimSpace(m.StrmDir)
			if strmDir == "" {
				strmDir = DeriveMirrorStrmDir(rtCfg.StrmOutputDir, "/media", cDir)
			}
			cleanStrmDir, status, msg := s.validateSafeStrmOutputDir(strmDir)
			if status != 0 {
				writeDetailError(w, status, fmt.Sprintf("非法的本地 STRM 输出目录(%s): %s", strmDir, msg))
				return
			}
			strmDir = cleanStrmDir
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = cDir
			}
			rawSlug := strings.TrimSpace(m.StorageSlug)
			slug := "u115"
			if rawSlug != "" {
				slug = NormalizeCloudStorageSlug(rawSlug)
				if !IsSupportedCloudStorage(slug) {
					writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的云盘存储标识: %s（仅支持 u115 / u139）", rawSlug))
					return
				}
			}
			id := strings.TrimSpace(m.ID)
			if id == "" {
				id = fmt.Sprintf("custom-%d", i+1)
			}
			cleanCustom = append(cleanCustom, strm.SyncMapping{
				ID:          id,
				Name:        name,
				Source:      "custom",
				StorageSlug: slug,
				CloudDir:    cDir,
				StrmDir:     strmDir,
				Enabled:     m.Enabled,
				AutoSync:    m.AutoSync,
			})
		}
		merged["custom_mappings"] = cleanCustom
	}
	if req.StagingPrefixes != nil {
		merged["staging_prefixes"] = cleanStaging
	}
	if err := s.deps.DB.SetConfig(ctx, U115StrmConfigKey, merged); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "保存 STRM 映射失败")
		return
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": U115StrmConfigKey})
	}
	updated := s.currentStrmRuntimeConfig(r)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "STRM 同步映射已保存并热生效",
		Data:    updated,
	})
}

func (s *Server) handleCloudStrmGenerate(w http.ResponseWriter, r *http.Request) {
	if s.deps.StrmGenerator == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "STRM 生成器未初始化"})
		return
	}
	var req struct {
		CloudDir    string `json:"cloud_dir"`
		StrmDir     string `json:"strm_dir"`
		StorageSlug string `json:"storage_slug"`
		Mode        string `json:"mode"` // incremental | overwrite | sync_clean
		Sync        bool   `json:"sync"` // 可选同步执行（单测/小目录）
	}
	if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("STRM 生成请求参数无效: %v", err))
		return
	}

	rtCfg := s.currentStrmRuntimeConfig(r)
	rawMode := strings.ToLower(strings.TrimSpace(req.Mode))
	mode := strm.GenerateModeIncremental
	switch strm.GenerateMode(rawMode) {
	case "", strm.GenerateModeIncremental:
		mode = strm.GenerateModeIncremental
	case strm.GenerateModeOverwrite:
		mode = strm.GenerateModeOverwrite
	case strm.GenerateModeSyncClean:
		mode = strm.GenerateModeSyncClean
	default:
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的 STRM 生成模式: %s（仅支持 incremental / overwrite / sync_clean）", req.Mode))
		return
	}

	var targets []strm.SyncMapping
	if cDir := normalizeCloudDir(req.CloudDir); cDir != "" {
		if strm.IsStagingCloudPath(cDir, rtCfg.StagingPrefixes) {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "拒绝为中转目录生成 STRM：" + cDir})
			return
		}
		strmDir := strings.TrimSpace(req.StrmDir)
		if strmDir == "" {
			for _, m := range rtCfg.EffectiveMappings {
				if strings.EqualFold(normalizeCloudDir(m.CloudDir), cDir) && strings.TrimSpace(m.StrmDir) != "" {
					strmDir = m.StrmDir
					break
				}
			}
		}
		if strmDir == "" {
			strmDir = DeriveMirrorStrmDir(rtCfg.StrmOutputDir, "/media", cDir)
		}
		rawSlug := strings.TrimSpace(req.StorageSlug)
		slug := "u115"
		if rawSlug != "" {
			slug = NormalizeCloudStorageSlug(rawSlug)
			if !IsSupportedCloudStorage(slug) {
				writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的云盘存储标识: %s（仅支持 u115 / u139）", rawSlug))
				return
			}
		}
		targets = []strm.SyncMapping{{
			ID:          "adhoc",
			Name:        cDir,
			Source:      "custom",
			StorageSlug: slug,
			CloudDir:    cDir,
			StrmDir:     strmDir,
			Enabled:     true,
			AutoSync:    true,
		}}
	} else {
		for _, m := range rtCfg.EffectiveMappings {
			if m.Enabled && strings.TrimSpace(m.CloudDir) != "" {
				targets = append(targets, m)
			}
		}
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "没有可用的云盘目录映射，请先配置整理目录或自定义监控目录"})
		return
	}
	var allowedForWriter []string
	if defRoot := strings.TrimSpace(s.deps.DefaultStrmRoot); defRoot != "" {
		allowedForWriter = append(allowedForWriter, filepath.Clean(defRoot))
	}
	if rtOut := strings.TrimSpace(rtCfg.StrmOutputDir); rtOut != "" {
		if cleanOut, st, _ := s.validateSafeStrmOutputDir(rtOut); st == 0 {
			allowedForWriter = append(allowedForWriter, cleanOut)
		}
	}
	for _, m := range rtCfg.EffectiveMappings {
		if m.Enabled && strings.TrimSpace(m.StrmDir) != "" {
			if cleanDir, st, _ := s.validateSafeStrmOutputDir(m.StrmDir); st == 0 {
				allowedForWriter = append(allowedForWriter, cleanDir)
			}
		}
	}
	for i := range targets {
		cleanStrmDir, status, msg := s.validateSafeStrmOutputDir(targets[i].StrmDir)
		if status != 0 {
			writeDetailError(w, status, fmt.Sprintf("非法的本地 STRM 输出目录(%s): %s", targets[i].StrmDir, msg))
			return
		}
		targets[i].StrmDir = cleanStrmDir
		allowedForWriter = append(allowedForWriter, cleanStrmDir)
	}
	if s.deps.StrmWriter != nil {
		cfgDirs, dbFiles := s.protectedConfigAndDBPaths()
		// B-09：以并集方式确保本次目标目录与全部生效映射目录在白名单中，严禁单目录生成覆写缩小全局白名单
		s.deps.StrmWriter.EnsureAllowedStrmRoots(allowedForWriter, cfgDirs, dbFiles)
	}

	genReq := strm.GenerateRequest{
		Mappings:        targets,
		AllMappings:     rtCfg.EffectiveMappings,
		Mode:            mode,
		StagingPrefixes: rtCfg.StagingPrefixes,
	}
	var (
		status strm.GenerateStatus
		err    error
	)
	if req.Sync {
		status, err = s.deps.StrmGenerator.RunSync(r.Context(), genReq)
	} else {
		status, err = s.deps.StrmGenerator.StartAsync(r.Context(), genReq)
	}
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error(), Data: status})
		return
	}
	// BUG-236: 同步模式下即使 RunSync 未返回顶层 err，只要存在写入/索引错误（尤其全部失败），
	// 严禁返回误导性的 success=true，必须返回 success=false 并附带失败统计与错误详情。
	if req.Sync && status.Errors > 0 {
		var errMsg string
		if status.Created == 0 && status.Updated == 0 && status.Unchanged == 0 {
			errMsg = fmt.Sprintf("STRM 扫描生成失败：写入全部失败（失败 %d）", status.Errors)
		} else {
			errMsg = fmt.Sprintf("STRM 扫描生成存在失败：新建 %d / 更新 %d / 未变 %d / 失败 %d", status.Created, status.Updated, status.Unchanged, status.Errors)
		}
		if lastErr := strings.TrimSpace(status.LastError); lastErr != "" {
			errMsg += "：" + lastErr
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: errMsg,
			Data:    status,
		})
		return
	}
	msg := fmt.Sprintf("已启动 STRM 扫描生成（共 %d 个目录映射）", len(targets))
	if req.Sync {
		msg = fmt.Sprintf("STRM 扫描生成完成：新建 %d / 更新 %d / 未变 %d", status.Created, status.Updated, status.Unchanged)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data:    status,
	})
}

func (s *Server) handleCloudStrmGenerateStatus(w http.ResponseWriter, _ *http.Request) {
	var status strm.GenerateStatus
	if s.deps.StrmGenerator != nil {
		status = s.deps.StrmGenerator.Status()
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: status})
}

func (s *Server) handleCloudStrmGenerateCancel(w http.ResponseWriter, _ *http.Request) {
	if s.deps.StrmGenerator == nil || !s.deps.StrmGenerator.Cancel() {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "当前没有运行中的 STRM 生成任务"})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已发送取消指令"})
}

func (s *Server) handleCloudStrmRewrite(w http.ResponseWriter, r *http.Request) {
	if s.deps.StrmWriter == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "STRM 写入器未初始化"})
		return
	}
	var req struct {
		StrmURLTemplate *string `json:"strm_url_template"`
		SaveTemplate    bool    `json:"save_template"`
	}
	if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("STRM 模板转换参数无效: %v", err))
		return
	}
	if req.StrmURLTemplate != nil {
		if err := strm.ValidateURLTemplate(*req.StrmURLTemplate, s.deps.StrmWriter.HasSigningSecret()); err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	ctx := r.Context()

	if req.SaveTemplate && req.StrmURLTemplate != nil && s.deps.DB != nil {
		merged := make(map[string]any)
		if raw, ok, err := s.deps.DB.GetConfig(ctx, U115StrmConfigKey); err == nil && ok && raw != nil {
			if m, isM := raw.(map[string]any); isM {
				for k, v := range m {
					merged[k] = v
				}
			} else if b, merr := json.Marshal(raw); merr == nil {
				_ = json.Unmarshal(b, &merged)
			}
		}
		merged["strm_url_template"] = strings.TrimSpace(*req.StrmURLTemplate)
		if err := s.deps.DB.SetConfig(ctx, U115StrmConfigKey, merged); err != nil {
			writeDetailError(w, http.StatusInternalServerError, "保存 STRM 格式配置失败")
			return
		}
		if s.deps.Bus != nil {
			s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": U115StrmConfigKey})
		}
	}

	rtCfg := s.currentStrmRuntimeConfig(r)
	effectiveTpl := rtCfg.StrmURLTemplate
	effectiveBase := rtCfg.EffectiveRedirectURL
	if req.SaveTemplate && req.StrmURLTemplate != nil {
		s.deps.StrmWriter.UpdateConfig(s.deps.StrmWriter.Projector(), effectiveBase, effectiveTpl)
	} else if !req.SaveTemplate && req.StrmURLTemplate != nil {
		// B-09：save_template=false 仅在本次请求局部副本生效，严禁调用 UpdateConfig 污染全局共享模板
		effectiveTpl = strings.TrimSpace(*req.StrmURLTemplate)
		effectiveBase = ResolveEffectiveRedirectBaseURL(ctx, s.deps.DB, effectiveTpl, s.deps.DefaultRedirectBaseURL)
	}

	stats, err := s.deps.StrmWriter.RewriteExistingKeepMtimeWithTemplate(ctx, effectiveBase, effectiveTpl)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: fmt.Sprintf("批量转换 STRM 失败: %v", err)})
		return
	}

	sampleRel, _ := domain.NewMediaRelPath("电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv")
	sampleURL := s.deps.StrmWriter.PreviewRedirectURL(effectiveBase, effectiveTpl, strm.WriteInput{
		MediaRelPath: sampleRel,
		StorageSlug:  "u115",
		PickCode:     "ea1b2c3d4e5f",
		CloudPath:    "/media/电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv",
	})

	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("存量 STRM 转换完成（保留修改时间）：更新 %d / 未变 %d / 缺失 %d / 失败 %d",
			stats.Updated, stats.Unchanged, stats.SkippedMissing, stats.Failed),
		Data: map[string]any{
			"stats":           stats,
			"sample_strm_url": sampleURL,
		},
	})
}

func (s *Server) handleCloudStrmMediaInfoBackfill(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil || s.deps.StrmProber == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "MediaInfo 探测器未初始化"})
		return
	}
	var req struct {
		Limit int `json:"limit"`
	}
	_ = decodeJSONBody(r, &req)
	limit := req.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	ctx := r.Context()
	pending, err := s.deps.DB.ListPendingMediaInfoStrms(ctx, limit)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询待补全 STRM 列表失败")
		return
	}
	probed, failed := 0, 0
	for i := range pending {
		rec := pending[i]
		if _, perr := s.deps.StrmProber.BackfillCloudMediaInfo(ctx, &rec); perr != nil {
			failed++
			continue
		}
		probed++
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("P2 MediaInfo 补全完成：成功 %d 条，失败 %d 条", probed, failed),
		Data: map[string]any{
			"total_checked": len(pending),
			"probed":        probed,
			"failed":        failed,
		},
	})
}

func (s *Server) handleCloudStrmRecordAction(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusInternalServerError, "数据库未初始化")
		return
	}
	var req struct {
		ID       int64  `json:"id"`
		StrmPath string `json:"strm_path"`
		Action   string `json:"action"` // preview | heal | probe | delete
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "操作参数无效")
		return
	}
	ctx := r.Context()
	var (
		rec *domain.StrmRecord
		err error
	)
	if req.ID > 0 {
		rec, err = s.deps.DB.GetStrmByID(ctx, req.ID)
	} else if strings.TrimSpace(req.StrmPath) != "" {
		rec, err = s.deps.DB.GetStrmByPath(ctx, strings.TrimSpace(req.StrmPath))
	}
	if err != nil || rec == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未找到对应的 STRM 记录"})
		return
	}

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "preview":
		content := ""
		exists := false
		if raw, rerr := os.ReadFile(rec.StrmPath); rerr == nil {
			content = strings.TrimSpace(string(raw))
			exists = true
		}
		companions := listSiblingLocalCompanions(rec.StrmPath)
		var mi *domain.StrmMediaInfo
		if rec.MediaRelPath != "" {
			mi, _ = s.deps.DB.GetStrmMediaInfoByRelPath(ctx, rec.MediaRelPath)
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Data: map[string]any{
				"record":     rec,
				"exists":     exists,
				"content":    content,
				"companions": companions,
				"mediainfo":  mi,
			},
		})
	case "heal":
		if s.deps.PlayHealth == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "自愈引擎未初始化"})
			return
		}
		res, herr := s.deps.PlayHealth.Heal(ctx, rec.StrmPath)
		if herr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: herr.Error()})
			return
		}
		msg := "云端文件健康"
		switch res.Action {
		case "refreshed_pickcode":
			msg = "已刷新 pick_code 并原子重建 STRM"
		case "dead_link":
			msg = "云端源文件已不存在（判定为死链）"
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: res})
	case "probe":
		if s.deps.StrmProber == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "MediaInfo 探测器未初始化"})
			return
		}
		mi, perr := s.deps.StrmProber.BackfillCloudMediaInfo(ctx, rec)
		if perr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: perr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "MediaInfo 探测已更新", Data: mi})
	case "delete":
		if s.deps.StrmWriter == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "STRM 写入器未初始化"})
			return
		}
		if derr := s.deps.StrmWriter.SafeDeleteStrm(ctx, rec.StrmPath); derr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: derr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已安全删除 STRM（伴生字幕与 NFO 已保护保留）"})
	default:
		writeDetailError(w, http.StatusBadRequest, "不支持的操作类型")
	}
}

func listSiblingLocalCompanions(strmPath string) []string {
	dir := filepath.Dir(strmPath)
	stem := strings.TrimSuffix(filepath.Base(strmPath), filepath.Ext(strmPath))
	if stem == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strm.IsProtectedCompanionPath(name) {
			continue
		}
		if len(name) > len(stem) && strings.EqualFold(name[:len(stem)], stem) {
			out = append(out, name)
		}
	}
	return out
}
