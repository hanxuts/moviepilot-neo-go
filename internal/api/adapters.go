package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo/extmodel"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// ==================== 1. MCP KeyStore 适配器（直连 db.mcpapikey + db.user） ====================

type dbMCPKeyStore struct {
	db        *db.DB
	superuser string
}

// NewDBMCPKeyStore 构建对接真实数据库的 mcp.KeyStore。
func NewDBMCPKeyStore(database *db.DB, superuser string) mcp.KeyStore {
	return &dbMCPKeyStore{db: database, superuser: superuser}
}

func userOwnerIdentity(u *db.User) string {
	if u == nil {
		return ""
	}
	if id := strings.TrimSpace(u.NotificationIdentity); id != "" {
		return id
	}
	return fmt.Sprintf("uid:%d:%s", u.ID, u.Name)
}

func (s *dbMCPKeyStore) LookupByHash(ctx context.Context, keyHash string) (*mcp.PersonalKeyAuthRecord, error) {
	k, err := s.db.GetMcpApiKeyByHash(ctx, keyHash)
	if err != nil || k == nil {
		return nil, err
	}
	u, err := s.db.GetUserByID(ctx, k.UserID)
	if err != nil || u == nil {
		return nil, err
	}
	curOwnerID := userOwnerIdentity(u)
	// 强绑定 owner_identity，防止删号重建继承旧个人令牌
	if k.OwnerIdentity != "" && curOwnerID != "" && k.OwnerIdentity != curOwnerID {
		return nil, nil
	}
	return &mcp.PersonalKeyAuthRecord{
		KeyID:             k.KeyID,
		KeyHash:           k.KeyHash,
		KeyPrefix:         k.KeyPrefix,
		Name:              k.Name,
		Scopes:            append([]string(nil), k.Scopes...),
		OwnerIdentity:     k.OwnerIdentity,
		CreatedAt:         k.CreatedAt,
		ExpiresAt:         k.ExpiresAt,
		LastUsedAt:        k.LastUsedAt,
		UserID:            u.ID,
		Username:          u.Name,
		UserActive:        u.IsActive,
		UserSuperuser:     u.IsSuperuser && u.Name == s.superuser,
		UserOwnerIdentity: curOwnerID,
	}, nil
}

func (s *dbMCPKeyStore) TouchLastUsed(ctx context.Context, keyID string, usedAt time.Time) error {
	return s.db.TouchMcpApiKeyLastUsed(ctx, keyID, usedAt)
}

// ==================== 2. Scheduler HistoryStore 适配器 ====================

type dbSchedulerHistoryStore struct {
	db *db.DB
}

// NewDBSchedulerHistoryStore 构建对接存量 schedulerhistory 表的持久化存储（按 job_id 滚动留 20 条）。
func NewDBSchedulerHistoryStore(database *db.DB) scheduler.HistoryStore {
	return &dbSchedulerHistoryStore{db: database}
}

func (s *dbSchedulerHistoryStore) Record(ctx context.Context, rec scheduler.HistoryRecord, keepPerJob int) (scheduler.HistoryRecord, error) {
	err := s.db.RecordSchedulerHistory(ctx, db.SchedulerHistoryRecord{
		JobID:      rec.JobID,
		Name:       rec.Name,
		Provider:   rec.Provider,
		Status:     rec.Status,
		Success:    rec.Success,
		StartedAt:  rec.StartedAt,
		FinishedAt: rec.FinishedAt,
		Error:      rec.Error,
	}, keepPerJob)
	return rec, err
}

func (s *dbSchedulerHistoryStore) ListRecent(ctx context.Context, limit int, failedOnly bool) ([]scheduler.HistoryRecord, error) {
	rows, err := s.db.ListSchedulerHistory(ctx, limit, failedOnly)
	if err != nil {
		return nil, err
	}
	out := make([]scheduler.HistoryRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, scheduler.HistoryRecord{
			ID:         r.ID,
			JobID:      r.JobID,
			Name:       r.Name,
			Provider:   r.Provider,
			Status:     r.Status,
			Success:    r.Success,
			StartedAt:  r.StartedAt,
			FinishedAt: r.FinishedAt,
			Error:      r.Error,
		})
	}
	return out, nil
}

func (s *dbSchedulerHistoryStore) ListByJob(ctx context.Context, jobID string, limit int) ([]scheduler.HistoryRecord, error) {
	all, err := s.ListRecent(ctx, 500, false)
	if err != nil {
		return nil, err
	}
	out := make([]scheduler.HistoryRecord, 0, limit)
	for _, r := range all {
		if r.JobID == jobID {
			out = append(out, r)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// ==================== 3. Emby DeleteConfirmStore 适配器 ====================

type dbDeleteConfirmStore struct {
	db *db.DB
}

// NewDBDeleteConfirmStore 构建对接 emby_delete_confirm 扩展表的持久化存储。
func NewDBDeleteConfirmStore(database *db.DB) mediaserver.DeleteConfirmStore {
	return &dbDeleteConfirmStore{db: database}
}

func (s *dbDeleteConfirmStore) Create(ctx context.Context, rec *mediaserver.DeleteConfirmRecord) (int64, error) {
	row := &db.EmbyDeleteConfirmRecord{
		ServerName: rec.ServerName,
		ItemID:     rec.ItemID,
		ItemName:   rec.ItemName,
		ItemPath:   rec.ItemPath,
		CloudPath:  rec.CloudPath,
		StrmPath:   rec.StrmPath,
		EventRaw:   rec.EventRaw,
		Status:     rec.Status,
		TGMsgID:    rec.TGMsgID,
	}
	id, err := s.db.CreateEmbyDeleteConfirm(ctx, row)
	rec.ID = id
	rec.CreatedAt = row.CreatedAt
	return id, err
}

func (s *dbDeleteConfirmStore) GetByID(ctx context.Context, id int64) (*mediaserver.DeleteConfirmRecord, error) {
	r, err := s.db.GetEmbyDeleteConfirmByID(ctx, id)
	if err != nil || r == nil {
		return nil, err
	}
	return toMediaServerDeleteConfirm(*r), nil
}

func (s *dbDeleteConfirmStore) ListPending(ctx context.Context) ([]mediaserver.DeleteConfirmRecord, error) {
	rows, err := s.db.ListEmbyDeleteConfirms(ctx, "pending")
	if err != nil {
		return nil, err
	}
	out := make([]mediaserver.DeleteConfirmRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, *toMediaServerDeleteConfirm(r))
	}
	return out, nil
}

func (s *dbDeleteConfirmStore) ClaimPending(ctx context.Context, id int64, toStatus string) (*mediaserver.DeleteConfirmRecord, error) {
	ok, err := s.db.ClaimEmbyDeleteConfirm(ctx, id, "pending", toStatus)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, mediaserver.ErrDeleteNotPending
	}
	rec, err := s.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, mediaserver.ErrDeleteNotPending
	}
	return rec, nil
}

func (s *dbDeleteConfirmStore) UpdateStatus(ctx context.Context, id int64, status string, tgMsgID string) error {
	return s.db.UpdateEmbyDeleteConfirmStatus(ctx, id, status, tgMsgID)
}

func (s *dbDeleteConfirmStore) UpdateLastError(ctx context.Context, id int64, lastError string) error {
	return s.db.UpdateEmbyDeleteConfirmLastError(ctx, id, lastError)
}

func (s *dbDeleteConfirmStore) ResetAllExecuting(ctx context.Context) (int64, error) {
	return s.db.ResetExecutingEmbyDeleteConfirms(ctx)
}

func (s *dbDeleteConfirmStore) ResetStaleExecuting(ctx context.Context, olderThan time.Time, excludeIDs []int64) (int64, error) {
	return s.db.ResetStaleExecutingEmbyDeleteConfirms(ctx, olderThan, excludeIDs)
}

func toMediaServerDeleteConfirm(r db.EmbyDeleteConfirmRecord) *mediaserver.DeleteConfirmRecord {
	return &mediaserver.DeleteConfirmRecord{
		ID:          r.ID,
		ServerName:  r.ServerName,
		ItemID:      r.ItemID,
		ItemName:    r.ItemName,
		ItemPath:    r.ItemPath,
		CloudPath:   r.CloudPath,
		StrmPath:    r.StrmPath,
		EventRaw:    r.EventRaw,
		Status:      r.Status,
		TGMsgID:     r.TGMsgID,
		ExecutingAt: r.ExecutingAt,
		LastError:   r.LastError,
		CreatedAt:   r.CreatedAt,
	}
}

// ==================== 4. Cloud115 TreeStore / OfflineTaskStore 适配器 ====================

type dbCloudTreeStore struct {
	db *db.DB
}

// NewDBCloudTreeStore 将 cloud_file_cache 与 LifeEvent 游标持久化至数据库。
func NewDBCloudTreeStore(database *db.DB) cloud115.CloudTreeStore {
	return &dbCloudTreeStore{db: database}
}

func (s *dbCloudTreeStore) UpsertNode(ctx context.Context, n cloud115.CloudTreeNode) error {
	return s.db.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  n.StorageSlug,
		RemoteFileID: n.RemoteFileID,
		ParentCID:    n.ParentCID,
		PickCode:     n.PickCode,
		CloudPath:    n.CloudPath,
		SHA1:         n.SHA1,
		FileSize:     n.FileSize,
		IsDir:        n.IsDir,
	})
}

func (s *dbCloudTreeStore) UpsertNodesBatch(ctx context.Context, nodes []cloud115.CloudTreeNode) error {
	if len(nodes) == 0 {
		return nil
	}
	recs := make([]db.CloudFileCacheRecord, 0, len(nodes))
	for _, n := range nodes {
		recs = append(recs, db.CloudFileCacheRecord{
			StorageSlug:  n.StorageSlug,
			RemoteFileID: n.RemoteFileID,
			ParentCID:    n.ParentCID,
			PickCode:     n.PickCode,
			CloudPath:    n.CloudPath,
			SHA1:         n.SHA1,
			FileSize:     n.FileSize,
			IsDir:        n.IsDir,
			UpdatedAt:    n.UpdatedAt,
		})
	}
	return s.db.UpsertCloudFileCacheBatch(ctx, recs)
}

func (s *dbCloudTreeStore) DeleteNode(ctx context.Context, storageSlug, remoteFileID string) error {
	return s.db.DeleteCloudFileCache(ctx, storageSlug, remoteFileID)
}

func (s *dbCloudTreeStore) DeleteSubtree(ctx context.Context, storageSlug, dirPath string) error {
	return s.db.DeleteCloudFileCacheSubtree(ctx, storageSlug, dirPath)
}

func (s *dbCloudTreeStore) RenamePathPrefix(ctx context.Context, storageSlug, oldPrefix, newPrefix string) error {
	return s.db.RenameCloudFileCachePathPrefix(ctx, storageSlug, oldPrefix, newPrefix)
}

func (s *dbCloudTreeStore) GetByFileID(ctx context.Context, storageSlug, remoteFileID string) (*cloud115.CloudTreeNode, error) {
	r, err := s.db.GetCloudFileCacheByID(ctx, storageSlug, remoteFileID)
	if err != nil || r == nil {
		return nil, err
	}
	return &cloud115.CloudTreeNode{
		StorageSlug: r.StorageSlug, RemoteFileID: r.RemoteFileID, ParentCID: r.ParentCID,
		PickCode: r.PickCode, CloudPath: r.CloudPath, SHA1: r.SHA1, FileSize: r.FileSize, IsDir: r.IsDir, UpdatedAt: r.UpdatedAt,
	}, nil
}

func (s *dbCloudTreeStore) GetByPath(ctx context.Context, storageSlug, cloudPath string) (*cloud115.CloudTreeNode, error) {
	r, err := s.db.GetCloudFileCacheByPath(ctx, storageSlug, cloudPath)
	if err != nil || r == nil {
		return nil, err
	}
	return &cloud115.CloudTreeNode{
		StorageSlug: r.StorageSlug, RemoteFileID: r.RemoteFileID, ParentCID: r.ParentCID,
		PickCode: r.PickCode, CloudPath: r.CloudPath, SHA1: r.SHA1, FileSize: r.FileSize, IsDir: r.IsDir, UpdatedAt: r.UpdatedAt,
	}, nil
}

func (s *dbCloudTreeStore) ListChildren(ctx context.Context, storageSlug, parentCID string) ([]cloud115.CloudTreeNode, error) {
	rows, err := s.db.ListCloudFileCacheChildren(ctx, storageSlug, parentCID)
	if err != nil {
		return nil, err
	}
	out := make([]cloud115.CloudTreeNode, 0, len(rows))
	for _, r := range rows {
		out = append(out, cloud115.CloudTreeNode{
			StorageSlug: r.StorageSlug, RemoteFileID: r.RemoteFileID, ParentCID: r.ParentCID,
			PickCode: r.PickCode, CloudPath: r.CloudPath, SHA1: r.SHA1, FileSize: r.FileSize, IsDir: r.IsDir, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *dbCloudTreeStore) GetCursor(ctx context.Context, storageSlug string) (int64, error) {
	v, ok, err := s.db.GetConfig(ctx, "Cloud115LifeCursor:"+storageSlug)
	if err != nil || !ok || v == nil {
		return 0, err
	}
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case int64:
		return n, nil
	case string:
		i, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i, nil
	default:
		return 0, nil
	}
}

func (s *dbCloudTreeStore) SetCursor(ctx context.Context, storageSlug string, cursor int64) error {
	return s.db.SetConfig(ctx, "Cloud115LifeCursor:"+storageSlug, cursor)
}

type dbOfflineTaskStore struct {
	db *db.DB
}

// NewDBOfflineTaskStore 将 offline_task_track 持久化至数据库。
func NewDBOfflineTaskStore(database *db.DB) cloud115.OfflineTaskStore {
	return &dbOfflineTaskStore{db: database}
}

func (s *dbOfflineTaskStore) GetByInfoHash(ctx context.Context, storageSlug, infoHash string) (*cloud115.OfflineTaskRecord, error) {
	r, err := s.db.GetOfflineTaskTrack(ctx, storageSlug, infoHash)
	if err != nil || r == nil {
		return nil, err
	}
	st, _ := strconv.Atoi(strings.TrimSpace(r.Status))
	return &cloud115.OfflineTaskRecord{
		StorageSlug: r.StorageSlug, InfoHash: r.InfoHash, Name: r.Name, FileID: r.FileID, WPPathID: r.WPPathID,
		TargetCID: r.TargetCID, Status: st, Percent: r.Percent, TransferState: r.TransferState,
		Retries: r.Retries, LastError: r.LastError, UpdatedAt: r.UpdatedAt,
	}, nil
}

func (s *dbOfflineTaskStore) UpsertTask(ctx context.Context, rec cloud115.OfflineTaskRecord) error {
	return s.db.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug: rec.StorageSlug, InfoHash: rec.InfoHash, Name: rec.Name, FileID: rec.FileID, WPPathID: rec.WPPathID,
		TargetCID: rec.TargetCID, Status: strconv.Itoa(rec.Status), Percent: rec.Percent, TransferState: rec.TransferState,
		Retries: rec.Retries, LastError: rec.LastError, UpdatedAt: rec.UpdatedAt,
	})
}

func (s *dbOfflineTaskStore) ListTasks(ctx context.Context, storageSlug string) ([]cloud115.OfflineTaskRecord, error) {
	rows, err := s.db.ListOfflineTaskTracks(ctx, storageSlug)
	if err != nil {
		return nil, err
	}
	out := make([]cloud115.OfflineTaskRecord, 0, len(rows))
	for _, r := range rows {
		st, _ := strconv.Atoi(strings.TrimSpace(r.Status))
		out = append(out, cloud115.OfflineTaskRecord{
			StorageSlug: r.StorageSlug, InfoHash: r.InfoHash, Name: r.Name, FileID: r.FileID, WPPathID: r.WPPathID,
			TargetCID: r.TargetCID, Status: st, Percent: r.Percent, TransferState: r.TransferState,
			Retries: r.Retries, LastError: r.LastError, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *dbOfflineTaskStore) CountActive(ctx context.Context, storageSlug string) (int, error) {
	return s.db.CountActiveOfflineTaskTracks(ctx, storageSlug)
}

func (s *dbOfflineTaskStore) DeleteByInfoHash(ctx context.Context, storageSlug, infoHash string) error {
	return s.db.DeleteOfflineTaskTrackByHash(ctx, storageSlug, infoHash)
}

// ==================== 5. DashboardProvider 适配器 ====================

type runtimeDashboardProvider struct {
	dl    *downloader.MultiManager
	sched *scheduler.Scheduler
}

// NewDashboardProvider 组装下载器统计与调度器清单供 /api/v1/dashboard/* 使用。
func NewDashboardProvider(dl *downloader.MultiManager, sched *scheduler.Scheduler) DashboardProvider {
	return &runtimeDashboardProvider{dl: dl, sched: sched}
}

func (p *runtimeDashboardProvider) DownloaderSummary(ctx context.Context, name string) (dlSpeed, ulSpeed, dlSize, ulSize, freeSpace int64) {
	if p.dl == nil {
		return 0, 0, 0, 0, 0
	}
	names := p.dl.ListNames()
	if name != "" {
		names = []string{name}
	}
	// BUG-176：按下载器实例名去重后逐实例累加，严禁仅凭剩余空间差值 <64MiB 猜测共享磁盘导致独立下载器漏计
	seenInstances := make(map[string]struct{}, len(names))
	for _, n := range names {
		normName := strings.ToLower(strings.TrimSpace(n))
		if normName == "" {
			continue
		}
		if _, dup := seenInstances[normName]; dup {
			continue
		}
		seenInstances[normName] = struct{}{}
		drv, err := p.dl.Get(n)
		if err != nil || drv == nil {
			continue
		}
		st, err := drv.GetTransferStats(ctx)
		if err != nil || st == nil {
			continue
		}
		dlSpeed += st.DownloadSpeed
		ulSpeed += st.UploadSpeed
		dlSize += st.DownloadData
		ulSize += st.UploadData
		if (st.HasFreeSpace || st.FreeSpace > 0) && st.FreeSpace > 0 {
			freeSpace += st.FreeSpace
		}
	}
	return
}

func (p *runtimeDashboardProvider) ScheduleList(_ context.Context) []map[string]any {
	if p.sched == nil {
		return []map[string]any{}
	}
	jobs := p.sched.List()
	out := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, map[string]any{
			"id":       j.ID,
			"name":     j.Name,
			"provider": j.Provider,
			"status":   j.Status,
			"enabled":  j.Enabled,
			"disabled": !j.Enabled,
			"trigger":  j.Trigger,
			"next_run": j.NextRun,
		})
	}
	return out
}

// ==================== 6. PluginHost Capabilities 适配器 ====================

// NewPluginCapabilities 将 L1/L2/L3 能力安全封装为 pluginhost.Capabilities（插件零直连 DB）。
func NewPluginCapabilities(
	database *db.DB,
	logs *logging.Manager,
	bus domain.EventPublisher,
	dl *downloader.MultiManager,
	ms *mediaserver.Manager,
	subChain *chain.SubscribeChain,
	subRepo *chain.DBSubscribeRepository,
	notifier domain.NotificationSender,
) pluginhost.Capabilities {
	return pluginhost.Capabilities{
		KV:             &pluginKVAdapter{db: database},
		Config:         &pluginConfigAdapter{db: database},
		Downloader:     &pluginDownloaderAdapter{dl: dl, subChain: subChain},
		TransferSafety: pluginhost.DomainTransferSafetyAdapter{Checker: database},
		EmbyUsers:      &pluginEmbyUserAdapter{ms: ms, db: database},
		LocalUsers:     &pluginLocalUserAdapter{db: database},
		Subscribes:     &pluginSubscribeAdapter{db: database, chain: subChain, repo: subRepo},
		Notify:         pluginhost.DomainNotifyAdapter{Sender: notifier},
		Events:         bus,
		LogSink:        &pluginLogSinkAdapter{logs: logs},
	}
}

type pluginKVAdapter struct{ db *db.DB }

func (a *pluginKVAdapter) GetPluginData(ctx context.Context, pluginID, key string) (any, bool, error) {
	return a.db.GetPluginData(ctx, pluginID, key)
}
func (a *pluginKVAdapter) SetPluginData(ctx context.Context, pluginID, key string, value any) error {
	return a.db.SetPluginData(ctx, pluginID, key, value)
}
func (a *pluginKVAdapter) DeletePluginData(ctx context.Context, pluginID, key string) error {
	return a.db.DeletePluginData(ctx, pluginID, key)
}
func (a *pluginKVAdapter) DeleteAllPluginData(ctx context.Context, pluginID string) error {
	return a.db.DeletePluginData(ctx, pluginID, "")
}

type pluginConfigAdapter struct{ db *db.DB }

func parsePluginConfigMap(v any) (map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	switch raw := v.(type) {
	case map[string]any:
		return raw, true
	case string:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			return nil, false
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(trimmed), &m); err == nil && m != nil {
			return m, true
		}
	}
	return nil, false
}

func (a *pluginConfigAdapter) GetPluginConfig(ctx context.Context, pluginID string) (map[string]any, error) {
	if a.db == nil || strings.TrimSpace(pluginID) == "" {
		return map[string]any{}, nil
	}
	newKey := "PluginConfig:" + pluginID
	v, ok, err := a.db.GetConfig(ctx, newKey)
	if err != nil {
		return map[string]any{}, err
	}
	if ok {
		if m, isMap := parsePluginConfigMap(v); isMap && len(m) > 0 {
			return m, nil
		}
	}
	// 回退兼容 Python 老版 MoviePilot 插件配置键（如 plugin.SeedCleaner / plugin.EmbyUserManager）
	legacyKey := "plugin." + pluginID
	lv, lok, lerr := a.db.GetConfig(ctx, legacyKey)
	if lerr != nil {
		return map[string]any{}, lerr
	}
	if lok {
		if m, isMap := parsePluginConfigMap(lv); isMap && len(m) > 0 {
			// 热迁移同步一份至新键 PluginConfig:<ID>，同时完整保留旧键 plugin.<ID> 不破坏原配置
			_ = a.db.SetConfig(ctx, newKey, m)
			return m, nil
		}
	}
	if ok {
		if m, isMap := parsePluginConfigMap(v); isMap {
			return m, nil
		}
	}
	return map[string]any{}, nil
}
func (a *pluginConfigAdapter) SavePluginConfig(ctx context.Context, pluginID string, cfg map[string]any) error {
	return a.db.SetConfig(ctx, "PluginConfig:"+pluginID, cfg)
}
func (a *pluginConfigAdapter) DeletePluginConfig(ctx context.Context, pluginID string) error {
	return a.db.DeleteConfig(ctx, "PluginConfig:"+pluginID)
}

type pluginDownloaderAdapter struct {
	mu       sync.RWMutex
	dl       *downloader.MultiManager
	subChain *chain.SubscribeChain
}

func (a *pluginDownloaderAdapter) setSubChain(subChain *chain.SubscribeChain) {
	a.mu.Lock()
	a.subChain = subChain
	a.mu.Unlock()
}

func (a *pluginDownloaderAdapter) getSubChain() *chain.SubscribeChain {
	a.mu.RLock()
	sc := a.subChain
	a.mu.RUnlock()
	return sc
}

func (a *pluginDownloaderAdapter) ListDownloaders(ctx context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	if a.dl == nil {
		return []pluginsdk.DownloaderSnapshot{}, nil
	}
	names := a.dl.ListNames()
	out := make([]pluginsdk.DownloaderSnapshot, 0, len(names))
	for _, name := range names {
		drv, err := a.dl.Get(name)
		if err != nil || drv == nil {
			continue
		}
		snap := pluginsdk.DownloaderSnapshot{Name: name, Type: drv.Type()}
		if st, err := drv.GetTransferStats(ctx); err == nil && st != nil {
			if st.HasFreeSpace || st.FreeSpace > 0 {
				fs := float64(st.FreeSpace)
				snap.FreeSpace = &fs
			}
			snap.DownloadSpeed = float64(st.DownloadSpeed)
			snap.UploadSpeed = float64(st.UploadSpeed)
		}
		if items, err := drv.ListTorrents(ctx, downloader.ListFilter{}); err == nil {
			var trackerMsgs map[string]string
			if msgFetcher, ok := drv.(interface {
				FetchTrackerMessages(context.Context, []string) map[string]string
			}); ok {
				var missingTrackerHashes []string
				for _, t := range items {
					if strings.TrimSpace(t.Tracker) == "" && strings.TrimSpace(t.TrackerMsg) == "" {
						missingTrackerHashes = append(missingTrackerHashes, t.Hash)
					}
				}
				if len(missingTrackerHashes) > 0 {
					tCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
					trackerMsgs = msgFetcher.FetchTrackerMessages(tCtx, missingTrackerHashes)
					cancel()
				}
			}
			torrents := make([]map[string]any, 0, len(items))
			for _, t := range items {
				trackerMsg := strings.TrimSpace(t.TrackerMsg)
				if trackerMsg == "" && len(trackerMsgs) > 0 {
					trackerMsg = trackerMsgs[t.Hash]
				}
				state := t.State
				if strings.EqualFold(strings.TrimSpace(t.RawState), "stalledUP") {
					state = "stalled"
				}
				torrents = append(torrents, map[string]any{
					"hash":          t.Hash,
					"name":          t.Name,
					"size":          t.Size,
					"progress":      t.Progress,
					"ratio":         t.Ratio,
					"state":         state,
					"save_path":     t.SavePath,
					"content_path":  t.ContentPath,
					"tags":          t.Tags,
					"category":      t.Category,
					"added_on":      t.AddedOn,
					"completion_on": t.CompletionOn,
					"seeding_time":  t.SeedingTime,
					"upspeed":       t.UploadSpeed,
					"dlspeed":       t.DownloadSpeed,
					"tracker":       t.Tracker,
					"tracker_msg":   trackerMsg,
					"error_string":  t.ErrorString,
				})
			}
			snap.Torrents = torrents
		} else {
			snap.Error = err.Error()
		}
		out = append(out, snap)
	}
	return out, nil
}

func (a *pluginDownloaderAdapter) DeleteTorrent(ctx context.Context, req pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	if a.dl == nil {
		return false, "下载器未初始化", nil
	}
	normHash := downloader.NormalizeHash(req.Hash)
	if len(downloader.TorrentHashCandidates(normHash)) == 0 {
		return false, "非法的下载任务 hash", nil
	}
	drv, err := a.dl.Get(strings.TrimSpace(req.Downloader))
	if err != nil || drv == nil {
		return false, "未找到下载器: " + req.Downloader, nil
	}
	matchedItem, targetHash, found, lerr := findTorrentInDriver(ctx, drv, normHash)
	if lerr != nil {
		return false, lerr.Error(), lerr
	}
	if !found {
		return false, "下载任务不存在: " + normHash, nil
	}
	res, err := drv.RemoveTorrents(ctx, []string{targetHash}, req.DeleteFiles)
	if err != nil {
		return false, err.Error(), err
	}
	deleted := res != nil && res.DeletedCount > 0
	if deleted {
		releaseSubscribeLeasesForTorrent(a.getSubChain(), normHash, targetHash, matchedItem)
	}
	return deleted, "ok", nil
}

type pluginLocalUserAdapter struct{ db *db.DB }

func (a *pluginLocalUserAdapter) ListMPUsers(ctx context.Context) ([]pluginsdk.MPUserSummary, error) {
	users, err := a.db.ListAllUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.MPUserSummary, 0, len(users))
	for _, u := range users {
		out = append(out, pluginsdk.MPUserSummary{
			ID: u.ID, Name: u.Name, IsActive: u.IsActive, IsSuperuser: u.IsSuperuser,
		})
	}
	return out, nil
}
func (a *pluginLocalUserAdapter) SetMPUserStatus(ctx context.Context, username string, isActive bool) error {
	return a.db.SetUserActive(ctx, username, isActive)
}
func (a *pluginLocalUserAdapter) RenameMPUserCascade(ctx context.Context, oldUsername, newUsername string) error {
	return a.db.UpdateUserNameCascade(ctx, oldUsername, newUsername)
}
func (a *pluginLocalUserAdapter) DeleteMPUser(ctx context.Context, username string) error {
	return a.db.DeleteUserByName(ctx, username)
}

type pluginEmbyUserAdapter struct {
	ms *mediaserver.Manager
	db *db.DB
}

func (a *pluginEmbyUserAdapter) ListEmbyServers(ctx context.Context) ([]pluginsdk.EmbyServerInfo, error) {
	if a.ms == nil || a.db == nil {
		return []pluginsdk.EmbyServerInfo{}, nil
	}
	raw, ok, _ := a.db.GetConfig(ctx, "MediaServers")
	if !ok || raw == nil {
		return []pluginsdk.EmbyServerInfo{}, nil
	}
	arr, _ := raw.([]any)
	out := make([]pluginsdk.EmbyServerInfo, 0)
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		tp, _ := m["type"].(string)
		if name == "" || !strings.EqualFold(tp, mediaserver.ServerTypeEmby) {
			continue
		}
		cli, err := a.ms.GetClient(name)
		if err != nil || cli == nil {
			continue
		}
		info := pluginsdk.EmbyServerInfo{Name: name}
		if users, err := cli.ListUsers(ctx); err == nil {
			for _, u := range users {
				info.Users = append(info.Users, pluginsdk.EmbyUserSummary{
					ID: u.UserID, Name: u.Name, IsAdmin: u.IsAdmin, IsDisabled: u.IsDisabled,
				})
			}
		}
		if libs, err := cli.GetLibraries(ctx); err == nil {
			for _, l := range libs {
				info.Folders = append(info.Folders, pluginsdk.EmbyFolder{ID: l.ID, RawID: l.ID, Name: l.Name})
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func (a *pluginEmbyUserAdapter) GetEmbyUser(ctx context.Context, server, userID string) (string, *pluginsdk.EmbyUserSummary, []pluginsdk.EmbyFolder, error) {
	servers, err := a.ListEmbyServers(ctx)
	if err != nil {
		return "", nil, nil, err
	}
	for _, sv := range servers {
		if server != "" && sv.Name != server {
			continue
		}
		for i := range sv.Users {
			if sv.Users[i].ID == userID || sv.Users[i].Name == userID {
				u := sv.Users[i]
				return sv.Name, &u, sv.Folders, nil
			}
		}
	}
	return "", nil, nil, errors.New("未找到指定 Emby 用户")
}

func (a *pluginEmbyUserAdapter) resolveEmbyServer(ctx context.Context, server string) (string, mediaserver.ServerConfig, error) {
	if a.ms != nil && server != "" {
		if cli, err := a.ms.GetClient(server); err == nil && cli != nil {
			cfg := cli.Config()
			tp := strings.ToLower(strings.TrimSpace(cfg.Type))
			if (tp == "emby" || tp == "jellyfin") && strings.TrimSpace(cfg.Host) != "" && strings.TrimSpace(cfg.APIKey) != "" {
				return server, cfg, nil
			}
		}
	}
	if a.db == nil {
		return "", mediaserver.ServerConfig{}, errors.New("未找到可用的 Emby/Jellyfin 管理实例")
	}
	raw, ok, _ := a.db.GetConfig(ctx, "MediaServers")
	if !ok || raw == nil {
		return "", mediaserver.ServerConfig{}, errors.New("未找到可用的 Emby/Jellyfin 管理实例")
	}
	arr, _ := raw.([]any)
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		tp := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["type"])))
		if name == "" || (tp != "emby" && tp != "jellyfin") {
			continue
		}
		if server != "" && name != server {
			continue
		}
		if a.ms != nil {
			if cli, err := a.ms.GetClient(name); err == nil && cli != nil {
				cfg := cli.Config()
				if strings.TrimSpace(cfg.Host) != "" && strings.TrimSpace(cfg.APIKey) != "" {
					return name, cfg, nil
				}
			}
		}
		cfgMap, _ := m["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		host, _ := cfgMap["host"].(string)
		apiKey, _ := cfgMap["apikey"].(string)
		if apiKey == "" {
			apiKey, _ = cfgMap["token"].(string)
		}
		if strings.TrimSpace(host) != "" && strings.TrimSpace(apiKey) != "" {
			return name, mediaserver.ServerConfig{Name: name, Type: tp, Host: host, APIKey: apiKey}, nil
		}
	}
	return "", mediaserver.ServerConfig{}, errors.New("未找到可用的 Emby/Jellyfin 管理实例")
}

func (a *pluginEmbyUserAdapter) doEmbyAdminJSON(ctx context.Context, cfg mediaserver.ServerConfig, method, apiPath string, payload any, out any) error {
	base := strings.TrimRight(strings.TrimSpace(cfg.Host), "/")
	prefix := "/emby"
	if strings.EqualFold(cfg.Type, "jellyfin") {
		prefix = ""
	}
	endpoint := base + prefix + apiPath
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", cfg.APIKey)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cli := &http.Client{Timeout: timeout}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Emby/Jellyfin 管理接口返回 HTTP %d", resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
	}
	return nil
}

func (a *pluginEmbyUserAdapter) CreateEmbyUser(ctx context.Context, req pluginsdk.CreateEmbyUserRequest) (*pluginsdk.CreateEmbyUserResponse, error) {
	if strings.TrimSpace(req.Name) == "" {
		return &pluginsdk.CreateEmbyUserResponse{Success: false, Message: "用户名不能为空"}, nil
	}
	svName, cfg, err := a.resolveEmbyServer(ctx, req.Server)
	if err != nil {
		return &pluginsdk.CreateEmbyUserResponse{Success: false, Message: err.Error()}, nil
	}
	var created struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	createPayload := map[string]any{"Name": strings.TrimSpace(req.Name)}
	if strings.TrimSpace(req.CopyFromUserID) != "" {
		createPayload["CopyFromUserId"] = strings.TrimSpace(req.CopyFromUserID)
		createPayload["UserCopyOptions"] = []string{"UserPolicy", "UserConfiguration"}
	}
	if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/New", createPayload, &created); err != nil {
		return &pluginsdk.CreateEmbyUserResponse{Success: false, Message: err.Error()}, nil
	}
	if created.ID != "" && req.Password != "" {
		_ = a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+url.PathEscape(created.ID)+"/Password", map[string]any{
			"Id":            created.ID,
			"NewPw":         req.Password,
			"ResetPassword": false,
		}, nil)
	}
	if created.ID != "" && len(req.PolicyUpdates) > 0 {
		_ = a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+url.PathEscape(created.ID)+"/Policy", req.PolicyUpdates, nil)
	}
	if created.Name == "" {
		created.Name = strings.TrimSpace(req.Name)
	}
	return &pluginsdk.CreateEmbyUserResponse{
		Success: true,
		Server:  svName,
		User: &pluginsdk.EmbyUserSummary{
			ID:   created.ID,
			Name: created.Name,
		},
		Message: "创建 Emby 用户成功",
	}, nil
}

func (a *pluginEmbyUserAdapter) UpdateEmbyUser(ctx context.Context, req pluginsdk.UpdateEmbyUserRequest) error {
	if strings.TrimSpace(req.UserID) == "" {
		return errors.New("user_id 不能为空")
	}
	_, cfg, err := a.resolveEmbyServer(ctx, req.Server)
	if err != nil {
		return err
	}
	uid := url.PathEscape(strings.TrimSpace(req.UserID))
	if req.ChangePassword {
		if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+uid+"/Password", map[string]any{
			"Id":            req.UserID,
			"NewPw":         req.NewPassword,
			"ResetPassword": req.NewPassword == "",
		}, nil); err != nil {
			return err
		}
	}
	if len(req.PolicyUpdates) > 0 {
		if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+uid+"/Policy", req.PolicyUpdates, nil); err != nil {
			return err
		}
	}
	return nil
}

func (a *pluginEmbyUserAdapter) DeleteEmbyUser(ctx context.Context, server, userID string) error {
	if strings.TrimSpace(userID) == "" {
		return errors.New("user_id 不能为空")
	}
	_, cfg, err := a.resolveEmbyServer(ctx, server)
	if err != nil {
		return err
	}
	return a.doEmbyAdminJSON(ctx, cfg, http.MethodDelete, "/Users/"+url.PathEscape(strings.TrimSpace(userID)), nil, nil)
}

type pluginSubscribeAdapter struct {
	mu         sync.RWMutex
	db         *db.DB
	chain      *chain.SubscribeChain
	repo       *chain.DBSubscribeRepository
	libChecker chain.LibraryChecker
}

// BindPluginSubscribeChain 在 SubscribeChain 完成构造后延迟绑定至插件宿主能力集合。
func BindPluginSubscribeChain(caps pluginhost.Capabilities, subChain *chain.SubscribeChain) {
	if adapter, ok := caps.Subscribes.(*pluginSubscribeAdapter); ok && adapter != nil {
		adapter.mu.Lock()
		adapter.chain = subChain
		adapter.mu.Unlock()
	}
	if dlAdapter, ok := caps.Downloader.(*pluginDownloaderAdapter); ok && dlAdapter != nil {
		dlAdapter.setSubChain(subChain)
	}
}

func (a *pluginSubscribeAdapter) ListSubscribes(ctx context.Context, username string) ([]pluginsdk.SubscribeItem, error) {
	if a.repo == nil {
		return []pluginsdk.SubscribeItem{}, nil
	}
	list, err := a.repo.ListActiveSubscribesLite(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.SubscribeItem, 0, len(list))
	for _, s := range list {
		if username != "" && s.Username != username {
			continue
		}
		se := s.Season
		tot := s.TotalEpisode
		lack := s.LackEpisode
		epGroup := ""
		if s.EpisodeGroup != nil {
			epGroup = *s.EpisodeGroup
		}
		out = append(out, pluginsdk.SubscribeItem{
			ID:                  s.ID,
			Name:                s.Name,
			Year:                s.Year,
			Type:                string(s.Type),
			TMDBID:              s.TMDBID,
			DoubanID:            s.DoubanID,
			BangumiID:           s.BangumiID,
			Season:              &se,
			EpisodeGroup:        epGroup,
			Poster:              s.Poster,
			Vote:                s.Vote,
			State:               s.State,
			TotalEpisode:        &tot,
			LackEpisode:         &lack,
			BestVersion:         s.BestVersion,
			BestVersionFull:     s.BestVersionFull,
			ReplaceOldOnUpgrade: s.ReplaceOldOnUpgrade,
			HoldForBestVersion:  s.HoldForBestVersion,
			UserNote:            s.UserNote,
			Date:                s.Date,
			LastUpdate:          s.LastUpdate,
			Username:            s.Username,
		})
	}
	return out, nil
}

func normalizePluginEpisodeGroup(ep *string) string {
	if ep == nil {
		return ""
	}
	return strings.TrimSpace(*ep)
}

func (a *pluginSubscribeAdapter) UserHasSubscribe(ctx context.Context, req pluginsdk.SubscribeExistsRequest) (bool, error) {
	if a.repo == nil {
		return false, nil
	}
	// 使用 Lite 列表避免扫描巨型 decision_summary，并覆盖暂停态（S/P）与 SubscribeChain.findDuplicateSubscribe 保持一致
	list, err := a.repo.ListAllSubscribesLite(ctx)
	if err != nil {
		return false, err
	}
	wantType := domain.NormalizeMediaType(req.Type)
	wantDouban := strings.TrimSpace(req.DoubanID)
	wantEpGrp := strings.TrimSpace(req.EpisodeGroup)
	wantSeason := req.Season
	if wantSeason == nil && wantType == domain.MediaTypeTV {
		s1 := 1
		wantSeason = &s1
	}
	for _, s := range list {
		if req.Username != "" && s.Username != req.Username {
			continue
		}
		if wantType != "" && wantType != domain.MediaTypeUnknown && s.Type != domain.MediaTypeUnknown && s.Type != wantType {
			continue
		}
		if wantEpGrp != "" && normalizePluginEpisodeGroup(s.EpisodeGroup) != wantEpGrp {
			continue
		}
		if req.TMDBID != nil && *req.TMDBID > 0 && s.TMDBID == *req.TMDBID {
			if wantType == domain.MediaTypeMovie || wantSeason == nil || s.Season == *wantSeason {
				return true, nil
			}
		}
		if wantDouban != "" && strings.TrimSpace(s.DoubanID) == wantDouban {
			if wantType == domain.MediaTypeMovie || wantSeason == nil || s.Season == *wantSeason {
				return true, nil
			}
		}
		if req.BangumiID != nil && *req.BangumiID > 0 && s.BangumiID == *req.BangumiID {
			if wantType == domain.MediaTypeMovie || wantSeason == nil || s.Season == *wantSeason {
				return true, nil
			}
		}
	}
	return false, nil
}

func validatePluginSubscribeSavePath(ctx context.Context, database *db.DB, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", errors.New("save_path 含非法空字节")
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", errors.New("save_path 必须为绝对路径")
	}
	for _, seg := range strings.Split(strings.ReplaceAll(trimmed, "\\", "/"), "/") {
		if seg == ".." {
			return "", errors.New("save_path 禁止包含上级目录穿越 ..")
		}
	}
	cleaned := filepath.ToSlash(filepath.Clean(trimmed))
	for _, forbidden := range []string{"/etc", "/proc", "/sys", "/dev", "/root", "/boot", "/usr", "/bin", "/sbin"} {
		if cleaned == forbidden || strings.HasPrefix(cleaned, forbidden+"/") {
			return "", fmt.Errorf("save_path 禁止指向系统受保护目录: %s", cleaned)
		}
	}
	// 若宿主已配置 Directories，约束 save_path 必须落在任一已配置下载/媒体库目录根内
	if database != nil {
		if rawDirs, ok, err := database.GetConfig(ctx, "Directories"); err == nil && ok && rawDirs != nil {
			if arr, ok := rawDirs.([]any); ok && len(arr) > 0 {
				roots := make([]string, 0, len(arr)*2)
				for _, item := range arr {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					for _, k := range []string{"download_path", "library_path", "dir_src_path", "dir_dest_path"} {
						if p, ok := m[k].(string); ok && strings.HasPrefix(strings.TrimSpace(p), "/") {
							roots = append(roots, filepath.ToSlash(filepath.Clean(strings.TrimSpace(p))))
						}
					}
				}
				if len(roots) > 0 {
					allowed := false
					for _, r := range roots {
						if r == "/" {
							continue
						}
						if cleaned == r || strings.HasPrefix(cleaned, r+"/") {
							allowed = true
							break
						}
					}
					if !allowed {
						return "", fmt.Errorf("save_path (%s) 未落在系统已配置的下载或媒体库根目录内", cleaned)
					}
				}
			}
		}
	}
	return cleaned, nil
}

func (a *pluginSubscribeAdapter) AddSubscribe(ctx context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error) {
	a.mu.RLock()
	sc := a.chain
	libChk := a.libChecker
	a.mu.RUnlock()
	if sc == nil {
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: "订阅链未初始化"}, nil
	}
	safeSavePath, perr := validatePluginSubscribeSavePath(ctx, a.db, req.SavePath)
	if perr != nil {
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: perr.Error()}, nil
	}
	var epGroup *string
	if strings.TrimSpace(req.EpisodeGroup) != "" {
		g := strings.TrimSpace(req.EpisodeGroup)
		epGroup = &g
	}
	rec := &chain.SubscribeRecord{
		Name:                req.Title,
		Year:                req.Year,
		Type:                domain.NormalizeMediaType(req.Type),
		Keyword:             strings.TrimSpace(req.Keyword),
		IMDBID:              strings.TrimSpace(req.IMDBID),
		DoubanID:            strings.TrimSpace(req.DoubanID),
		Poster:              strings.TrimSpace(req.Poster),
		Backdrop:            strings.TrimSpace(req.Backdrop),
		Description:         strings.TrimSpace(req.Description),
		Username:            req.Username,
		Sites:               append([]int64(nil), req.Sites...),
		FilterGroups:        append([]string(nil), req.FilterGroups...),
		Downloader:          strings.TrimSpace(req.Downloader),
		SavePath:            safeSavePath,
		TargetStorage:       strings.TrimSpace(req.TargetStorage),
		Quality:             strings.TrimSpace(req.Quality),
		Resolution:          strings.TrimSpace(req.Resolution),
		Effect:              strings.TrimSpace(req.Effect),
		ReleaseGroup:        strings.TrimSpace(req.ReleaseGroup),
		Include:             strings.TrimSpace(req.Include),
		Exclude:             strings.TrimSpace(req.Exclude),
		CustomWords:         strings.TrimSpace(req.CustomWords),
		BestVersion:         req.BestVersion != 0,
		BestVersionFull:     req.BestVersionFull,
		HoldForBestVersion:  req.HoldForBestVersion,
		ReplaceOldOnUpgrade: req.ReplaceOldOnUpgrade,
		SearchIMDBID:        req.SearchIMDBID,
		SkipLibraryCheck:    req.SkipLibraryCheck,
		SkipNotify:          req.SkipNotify,
		UserNote:            strings.TrimSpace(req.UserNote),
		EpisodeGroup:        epGroup,
		State:               chain.SubscribeStateNew,
	}
	if req.Vote != nil {
		rec.Vote = *req.Vote
	}
	if req.TMDBID != nil {
		rec.TMDBID = *req.TMDBID
	}
	if req.BangumiID != nil {
		rec.BangumiID = *req.BangumiID
	}
	if req.Season != nil {
		rec.Season = *req.Season
	}
	if req.TotalEpisode != nil {
		rec.TotalEpisode = *req.TotalEpisode
	}
	if req.StartEpisode != nil {
		rec.StartEpisode = *req.StartEpisode
	}
	// 宿主侧二次入库防重兜底：当调用方未显式放行 ExistOK/SkipLibraryCheck 时，拦截媒体库已完整存在的影视
	if !req.ExistOK && !req.SkipLibraryCheck && libChk != nil {
		if pres, perr := libChk.CheckLibraryPresence(ctx, rec); perr == nil {
			if rec.Type == domain.MediaTypeMovie && pres.MovieExists {
				return &pluginsdk.AddSubscribeResponse{Success: false, Message: "该电影已在媒体库中，已跳过重复订阅"}, nil
			}
			if rec.Type == domain.MediaTypeTV && rec.TotalEpisode > 0 {
				targetSeason := rec.Season
				if targetSeason <= 0 {
					targetSeason = 1
				}
				eps := pres.SeasonEpisodes[targetSeason]
				if len(eps) >= rec.TotalEpisode {
					epSet := make(map[int]bool, len(eps))
					for _, e := range eps {
						epSet[e] = true
					}
					allCovered := true
					for ep := 1; ep <= rec.TotalEpisode; ep++ {
						if !epSet[ep] {
							allCovered = false
							break
						}
					}
					if allCovered {
						return &pluginsdk.AddSubscribeResponse{
							Success: false,
							Message: fmt.Sprintf("该剧集第 %d 季已在媒体库完整存在（%d/%d 集），已跳过重复订阅", targetSeason, len(eps), rec.TotalEpisode),
						}, nil
					}
				}
			}
		}
	}
	// triggerImmediate 固定为 false，由后台 JobNewSubscribeSearch 异步补搜，避免在插件 UDS RPC 内同步跑 PT 搜索触发 35s 超时
	id, err := sc.AddSubscribe(ctx, rec, req.SkipIntercept, false)
	if err != nil {
		if req.ExistOK && strings.Contains(err.Error(), "已存在") {
			return &pluginsdk.AddSubscribeResponse{Success: true, Message: err.Error()}, nil
		}
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: err.Error()}, nil
	}
	return &pluginsdk.AddSubscribeResponse{Success: true, SubscribeID: id}, nil
}

func (a *pluginSubscribeAdapter) SetSubscribeState(ctx context.Context, req pluginsdk.SetSubscribeStateRequest) (*pluginsdk.SetSubscribeStateResponse, error) {
	if a.repo == nil {
		return &pluginsdk.SetSubscribeStateResponse{}, nil
	}
	targetState := chain.NormalizeSubscribeState(req.State)
	if targetState != chain.SubscribeStateRunning && targetState != chain.SubscribeStatePaused {
		return nil, fmt.Errorf("不支持的订阅状态: %s", req.State)
	}
	res := &pluginsdk.SetSubscribeStateResponse{}
	for _, id := range req.IDs {
		if id <= 0 {
			continue
		}
		sub, err := a.repo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			if res.FailedIDs == nil {
				res.FailedIDs = make(map[int64]string)
			}
			res.FailedIDs[id] = "订阅不存在"
			continue
		}
		sub.State = targetState
		if err := a.repo.SaveSubscribe(ctx, sub); err != nil {
			if res.FailedIDs == nil {
				res.FailedIDs = make(map[int64]string)
			}
			res.FailedIDs[id] = err.Error()
			continue
		}
		res.UpdatedIDs = append(res.UpdatedIDs, id)
	}
	return res, nil
}

func (a *pluginSubscribeAdapter) RemoveSubscribes(ctx context.Context, ids []int64) (*pluginsdk.RemoveSubscribesResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	res := &pluginsdk.RemoveSubscribesResponse{}
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if sc != nil {
			sc.ReleaseLeasesBySubscribeID(id)
		}
		if err := a.db.DeleteSubscribeByID(ctx, id); err != nil {
			if res.FailedIDs == nil {
				res.FailedIDs = make(map[int64]string)
			}
			res.FailedIDs[id] = err.Error()
			continue
		}
		if a.repo != nil {
			a.repo.InvalidateCompactDecisionCache(id)
		}
		res.DeletedIDs = append(res.DeletedIDs, id)
	}
	return res, nil
}

func (a *pluginSubscribeAdapter) AddSubscribeHistory(ctx context.Context, req pluginsdk.AddSubscribeRequest) error {
	if a.repo == nil {
		return nil
	}
	var epGroup *string
	if strings.TrimSpace(req.EpisodeGroup) != "" {
		g := strings.TrimSpace(req.EpisodeGroup)
		epGroup = &g
	}
	rec := &chain.SubscribeRecord{
		Name: req.Title, Year: req.Year, Type: domain.NormalizeMediaType(req.Type),
		Username: req.Username, EpisodeGroup: epGroup,
	}
	if req.TMDBID != nil {
		rec.TMDBID = *req.TMDBID
	}
	if req.Season != nil {
		rec.Season = *req.Season
	}
	return a.repo.ArchiveSubscribe(ctx, rec)
}

var _ pluginhost.SubscribeHistoryReader = (*pluginSubscribeAdapter)(nil)

func (a *pluginSubscribeAdapter) ListSubscribeHistory(ctx context.Context, limit int) ([]pluginsdk.SubscribeHistoryItem, error) {
	if a.db == nil {
		return []pluginsdk.SubscribeHistoryItem{}, nil
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := a.db.Query(
		ctx,
		`SELECT id, COALESCE(name,''), COALESCE(year,''), COALESCE(type,''), COALESCE(tmdbid,0), COALESCE(season,0),
		 COALESCE(poster,''), COALESCE(backdrop,''), COALESCE(date,''), COALESCE(username,''), COALESCE(episode_group,''), COALESCE(total_episode,0)
		 FROM subscribehistory ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]pluginsdk.SubscribeHistoryItem, 0, 32)
	for rows.Next() {
		var it pluginsdk.SubscribeHistoryItem
		if err := rows.Scan(
			&it.ID, &it.Name, &it.Year, &it.Type, &it.TMDBID, &it.Season,
			&it.Poster, &it.Backdrop, &it.Date, &it.Username, &it.EpisodeGroup, &it.TotalEpisode,
		); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (a *pluginSubscribeAdapter) DeleteUserSubscribes(ctx context.Context, username string) (*pluginsdk.DeleteUserSubscribesResponse, error) {
	items, err := a.ListSubscribes(ctx, username)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, it := range items {
		if err := a.db.DeleteSubscribeByID(ctx, it.ID); err == nil {
			if a.repo != nil {
				a.repo.InvalidateCompactDecisionCache(it.ID)
			}
			ids = append(ids, it.ID)
		}
	}
	return &pluginsdk.DeleteUserSubscribesResponse{DeletedCount: len(ids), DeletedIDs: ids}, nil
}

type pluginLogSinkAdapter struct{ logs *logging.Manager }

func (a *pluginLogSinkAdapter) WritePluginLog(scope string, level string, msg string, fields map[string]any) {
	if a.logs == nil {
		return
	}
	lvl, err := logging.ParseSlogLevel(level)
	if err != nil {
		lvl = slog.LevelInfo
	}
	a.logs.EmitDirect(context.Background(), scope, lvl, msg, fields)
}

// ==================== 7. Telegram 双向交互统一回调分发（对齐 #34/#35 提醒） ====================

// NewTelegramInteractionHandler 构建兼容旧签名的 TG 交互回调分发器（底层统一复用 NewTelegramBotHandler）。
func NewTelegramInteractionHandler(
	logs *logging.Manager,
	bus domain.EventPublisher,
	webhookProc *mediaserver.WebhookProcessor,
	cloud *cloud115.Client,
	pluginMgr *pluginhost.Manager,
) *notify.TelegramInteractionHandler {
	return NewTelegramBotHandler(TelegramBotDeps{
		Logs:        logs,
		Bus:         bus,
		WebhookProc: webhookProc,
		Cloud115:    cloud,
		PluginMgr:   pluginMgr,
	})
}

func dispatchEmbyDeleteCallback(ctx context.Context, proc *mediaserver.WebhookProcessor, idStr, action string) (*notify.CallbackResponse, error) {
	if proc == nil {
		return &notify.CallbackResponse{ToastText: "删片审批处理器未启用"}, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		return &notify.CallbackResponse{ToastText: "无效的删片确认单 ID"}, nil
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "strm", "confirm_strm":
		rec, err := proc.ApproveDelete(ctx, id, false)
		if err != nil {
			return &notify.CallbackResponse{ToastText: "执行失败: " + err.Error()}, nil
		}
		if rec != nil && rec.Status == "executing" {
			return &notify.CallbackResponse{
				ToastText:    "正在后台删除本地 STRM",
				UpdateCard:   true,
				UpdatedTitle: "Emby 删片执行中（仅 STRM）",
				UpdatedText:  fmt.Sprintf("删片确认 #%d（%s）正在后台清理本地 STRM，完成后状态将自动更新。", rec.ID, rec.ItemName),
			}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已仅删除本地 STRM",
			UpdateCard:   true,
			UpdatedTitle: "Emby 删片已确认（仅 STRM）",
			UpdatedText:  fmt.Sprintf("已执行删片确认 #%d（%s）：仅删除本地 STRM，已保留 115 云端源文件。", rec.ID, rec.ItemName),
		}, nil
	case "both", "confirm_both", "cloud":
		rec, err := proc.ApproveDelete(ctx, id, true)
		if err != nil {
			return &notify.CallbackResponse{ToastText: "执行失败: " + err.Error()}, nil
		}
		if rec != nil && rec.Status == "executing" {
			return &notify.CallbackResponse{
				ToastText:    "正在后台删除 STRM 与云端文件",
				UpdateCard:   true,
				UpdatedTitle: "Emby 删片执行中（含云端）",
				UpdatedText:  fmt.Sprintf("删片确认 #%d（%s）正在后台清理本地 STRM 及云端文件，完成后状态将自动更新。", rec.ID, rec.ItemName),
			}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已删除 STRM 与 115 云端文件",
			UpdateCard:   true,
			UpdatedTitle: "Emby 删片已确认（含云端）",
			UpdatedText:  fmt.Sprintf("已执行删片确认 #%d（%s）：已清理本地 STRM 及 115 云端文件。", rec.ID, rec.ItemName),
		}, nil
	case "reject", "cancel", "ignore":
		rec, err := proc.RejectDelete(ctx, id)
		if err != nil {
			return &notify.CallbackResponse{ToastText: "操作失败: " + err.Error()}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已忽略删片请求",
			UpdateCard:   true,
			UpdatedTitle: "Emby 删片已忽略",
			UpdatedText:  fmt.Sprintf("已忽略删片确认 #%d（%s）：所有本地与云端文件均保持完好。", rec.ID, rec.ItemName),
		}, nil
	default:
		return &notify.CallbackResponse{ToastText: "未知删片动作: " + action}, nil
	}
}

// ==================== 8. MCP 2.0 Backend 适配器 ====================

// NewMCPBackend 将真实 L2/L3 能力注入 MCP 2.0 Server（支撑全部 26 工具 / 4 资源 / 3 提示词）。
func NewMCPBackend(deps Dependencies) *mcp.Backend {
	superuser := "admin"
	if deps.Config != nil && deps.Config.Bootstrap != nil && deps.Config.Bootstrap.Superuser != "" {
		superuser = deps.Config.Bootstrap.Superuser
	}
	return &mcp.Backend{
		Version:   config.AppVersion,
		Superuser: superuser,
		TVRenameFormatHasVariant: func() bool {
			if deps.Config == nil {
				return false
			}
			return strings.Contains(deps.Config.GetString(context.Background(), "TV_RENAME_FORMAT", ""), "variant")
		},
		Media:     &mcpMediaAdapter{deps: deps},
		Torrent:   &mcpTorrentAdapter{deps: deps},
		Subscribe: &mcpSubscribeAdapter{deps: deps},
		Download:  &mcpDownloadAdapter{deps: deps, httpPool: &sharedProxyTransportPool{}},
		Transfer:  &mcpTransferAdapter{deps: deps},
		Site:      &mcpSiteAdapter{deps: deps},
		Workflow:  &mcpWorkflowAdapter{deps: deps},
		Logs:      &mcpLogAdapter{logs: deps.Logs},
		Cloud:     newMCPCloudAdapter(deps),
		Events:    deps.Bus,
		Plugins:   NewMCPPluginToolAdapter(deps.PluginManager),
	}
}

type mcpMediaAdapter struct{ deps Dependencies }

func (a *mcpMediaAdapter) Search(ctx context.Context, title, source string) (*domain.ParsedMedia, []domain.MediaInfo, error) {
	return a.SearchWithType(ctx, title, source, domain.MediaTypeUnknown)
}

func (a *mcpMediaAdapter) SearchWithType(ctx context.Context, title, source string, explicitType domain.MediaType) (*domain.ParsedMedia, []domain.MediaInfo, error) {
	if a.deps.MediaChain == nil && a.deps.Metadata == nil {
		return nil, []domain.MediaInfo{}, nil
	}
	normSource := strings.ToLower(strings.TrimSpace(source))
	if normSource != "" && !metadata.IsValidSearchSource(normSource) {
		return nil, nil, fmt.Errorf("%w: %s", metadata.ErrUnsupportedSearchSource, source)
	}
	rawTitle := strings.TrimSpace(title)
	if rawTitle == "" {
		return nil, []domain.MediaInfo{}, nil
	}
	searchCtx := metadata.WithSearchMode(ctx)

	var (
		parsed     *domain.ParsedMedia
		recognized *domain.MediaInfo
	)
	// 指定单一 source 时仅做本地词法解析，严禁走全源 Recognize 混入异源结果或吞掉指定源报错
	if normSource == "" && a.deps.MediaChain != nil {
		parsed, recognized, _ = a.deps.MediaChain.Recognize(searchCtx, rawTitle, "", nil, false)
	} else if a.deps.Recognizer != nil {
		parsed, _ = a.deps.Recognizer.Parse(ctx, rawTitle, "", nil, false)
	}

	searchKeyword := resolveMCPSearchKeyword(rawTitle, parsed, recognized)
	searchType := resolveMCPSearchMediaType(explicitType, parsed, recognized)

	runSearch := func(kw string, mt domain.MediaType) ([]domain.MediaInfo, error) {
		if normSource != "" {
			if a.deps.Metadata != nil {
				return a.deps.Metadata.SearchBySource(searchCtx, normSource, kw, mt, 1)
			}
			return []domain.MediaInfo{}, nil
		}
		if a.deps.MediaChain != nil {
			return a.deps.MediaChain.Search(searchCtx, kw, mt, 1)
		}
		if a.deps.Metadata != nil {
			return a.deps.Metadata.SearchBySource(searchCtx, normSource, kw, mt, 1)
		}
		return []domain.MediaInfo{}, nil
	}

	items, err := runSearch(searchKeyword, searchType)
	if errors.Is(err, metadata.ErrNoMetadataResult) {
		err = nil
	}
	// 若使用解析后片名搜空、输入并非发布名格式且解析词与原始词不同，回退原词兜底防止召回退化
	if err == nil && len(items) == 0 && !hasReleaseNameSignals(parsed) && !strings.EqualFold(searchKeyword, rawTitle) {
		fallbackType := domain.MediaTypeUnknown
		if isConcreteMediaType(explicitType) {
			fallbackType = explicitType
		}
		fbItems, fbErr := runSearch(rawTitle, fallbackType)
		if errors.Is(fbErr, metadata.ErrNoMetadataResult) {
			fbErr = nil
		}
		if fbErr == nil && len(fbItems) > 0 {
			items, err = fbItems, nil
		} else if fbErr != nil {
			err = fbErr
		}
	}

	if err != nil {
		// 指定 source 出错或不支持时必须显式返回错误，不得被其它源结果掩盖
		if normSource != "" || errors.Is(err, metadata.ErrUnsupportedSearchSource) {
			return parsed, nil, err
		}
	}

	merged := mergeMCPSearchResults(recognized, explicitType, items)
	if len(merged) > 0 {
		return parsed, merged, nil
	}
	if err != nil {
		return parsed, nil, err
	}
	return parsed, []domain.MediaInfo{}, nil
}

func isConcreteMediaType(mt domain.MediaType) bool {
	return mt == domain.MediaTypeMovie || mt == domain.MediaTypeTV
}

func isMeaningfulSearchKeyword(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	for _, r := range trimmed {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

func hasReleaseNameSignals(parsed *domain.ParsedMedia) bool {
	if parsed == nil {
		return false
	}
	return parsed.ResourcePix != "" ||
		parsed.ResourceType != "" ||
		parsed.ResourceEffect != "" ||
		parsed.VideoEncode != "" ||
		parsed.AudioEncode != "" ||
		parsed.ResourceTeam != "" ||
		parsed.WebSource != "" ||
		parsed.BeginSeason != nil ||
		parsed.BeginEpisode != nil
}

func resolveMCPSearchKeyword(rawTitle string, parsed *domain.ParsedMedia, recognized *domain.MediaInfo) string {
	if parsed != nil {
		for _, cand := range []string{parsed.Title, parsed.CNName, parsed.ENName, parsed.OriginalName} {
			if s := strings.TrimSpace(cand); isMeaningfulSearchKeyword(s) {
				return s
			}
		}
	}
	if recognized != nil {
		for _, cand := range []string{recognized.Title, recognized.OriginalTitle, recognized.EnTitle} {
			if s := strings.TrimSpace(cand); isMeaningfulSearchKeyword(s) {
				return s
			}
		}
	}
	return strings.TrimSpace(rawTitle)
}

func resolveMCPSearchMediaType(explicitType domain.MediaType, parsed *domain.ParsedMedia, recognized *domain.MediaInfo) domain.MediaType {
	if isConcreteMediaType(explicitType) {
		return explicitType
	}
	if parsed != nil && isConcreteMediaType(parsed.Type) {
		return parsed.Type
	}
	if hasReleaseNameSignals(parsed) && recognized != nil && isConcreteMediaType(recognized.Type) {
		return recognized.Type
	}
	return domain.MediaTypeUnknown
}

func sameMediaSearchItem(a, b domain.MediaInfo) bool {
	if a.TMDBID > 0 && b.TMDBID > 0 {
		if a.TMDBID != b.TMDBID {
			return false
		}
		if isConcreteMediaType(a.Type) && isConcreteMediaType(b.Type) {
			return a.Type == b.Type
		}
		return true
	}
	if da, db := strings.TrimSpace(a.DoubanID), strings.TrimSpace(b.DoubanID); da != "" && db != "" {
		return da == db
	}
	if a.BangumiID > 0 && b.BangumiID > 0 {
		return a.BangumiID == b.BangumiID
	}
	if ia, ib := strings.TrimSpace(a.IMDBID), strings.TrimSpace(b.IMDBID); ia != "" && ib != "" {
		return strings.EqualFold(ia, ib)
	}
	return false
}

func mergeMCPSearchResults(recognized *domain.MediaInfo, explicitType domain.MediaType, items []domain.MediaInfo) []domain.MediaInfo {
	out := make([]domain.MediaInfo, 0, len(items)+1)
	appendUnique := func(cand domain.MediaInfo) {
		for _, existing := range out {
			if sameMediaSearchItem(existing, cand) {
				return
			}
		}
		out = append(out, cand)
	}
	if recognized != nil && recognized.TMDBID > 0 {
		typeCompatible := !isConcreteMediaType(explicitType) ||
			!isConcreteMediaType(recognized.Type) ||
			recognized.Type == explicitType
		if typeCompatible {
			appendUnique(*recognized)
		}
	}
	for _, it := range items {
		appendUnique(it)
	}
	return out
}

func (a *mcpMediaAdapter) Recognize(ctx context.Context, title, subtitle, source string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	normSource := strings.ToLower(strings.TrimSpace(source))
	if normSource != "" && !metadata.IsValidSearchSource(normSource) {
		return nil, nil, fmt.Errorf("%w: %s", metadata.ErrUnsupportedSearchSource, source)
	}
	// 指定单一元数据来源时，严格仅查该源（禁止退化为全源 TMDB 覆盖指定 source）
	if normSource != "" {
		var (
			parsed *domain.ParsedMedia
			err    error
		)
		if a.deps.Recognizer != nil {
			parsed, err = a.deps.Recognizer.Parse(ctx, title, subtitle, nil, false)
			if err != nil {
				return nil, nil, err
			}
		} else {
			parsed = &domain.ParsedMedia{OrgString: title, Title: strings.TrimSpace(title), Type: domain.MediaTypeUnknown}
		}
		if a.deps.Metadata == nil {
			return parsed, nil, nil
		}
		searchCtx := metadata.WithSearchMode(ctx)
		kw := resolveMCPSearchKeyword(title, parsed, nil)
		mtype := resolveMCPSearchMediaType(domain.MediaTypeUnknown, parsed, nil)
		items, serr := a.deps.Metadata.SearchBySource(searchCtx, normSource, kw, mtype, 1)
		if errors.Is(serr, metadata.ErrNoMetadataResult) {
			return parsed, nil, nil
		}
		if serr != nil {
			return parsed, nil, serr
		}
		rawTitle := strings.TrimSpace(title)
		if len(items) == 0 && !hasReleaseNameSignals(parsed) && rawTitle != "" && !strings.EqualFold(kw, rawTitle) {
			fbItems, fbErr := a.deps.Metadata.SearchBySource(searchCtx, normSource, rawTitle, domain.MediaTypeUnknown, 1)
			if errors.Is(fbErr, metadata.ErrNoMetadataResult) {
				return parsed, nil, nil
			}
			if fbErr != nil {
				return parsed, nil, fbErr
			}
			items = fbItems
		}
		if len(items) == 0 {
			return parsed, nil, nil
		}
		best := pickBestSourceRecognizeCandidate(items, kw, parsed)
		return parsed, &best, nil
	}

	if a.deps.MediaChain != nil {
		parsed, media, err := a.deps.MediaChain.Recognize(ctx, title, subtitle, nil, false)
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			return parsed, nil, nil
		}
		return parsed, media, err
	}
	if a.deps.Recognizer != nil {
		p, err := a.deps.Recognizer.Parse(ctx, title, subtitle, nil, false)
		return p, nil, err
	}
	return &domain.ParsedMedia{OrgString: title, Title: title, Type: domain.MediaTypeUnknown}, nil, nil
}

func pickBestSourceRecognizeCandidate(items []domain.MediaInfo, keyword string, parsed *domain.ParsedMedia) domain.MediaInfo {
	best := items[0]
	bestScore := -1
	wantYear := ""
	wantType := domain.MediaTypeUnknown
	if parsed != nil {
		wantYear = strings.TrimSpace(parsed.Year)
		wantType = parsed.Type
	}
	kwLower := strings.ToLower(strings.TrimSpace(keyword))
	for _, it := range items {
		score := 0
		if wantYear != "" && strings.TrimSpace(it.Year) == wantYear {
			score += 4
		}
		if isConcreteMediaType(wantType) && isConcreteMediaType(it.Type) && it.Type == wantType {
			score += 2
		}
		for _, candTitle := range []string{it.Title, it.OriginalTitle, it.EnTitle} {
			if t := strings.ToLower(strings.TrimSpace(candTitle)); t != "" && t == kwLower {
				score += 3
				break
			}
		}
		if score > bestScore {
			bestScore = score
			best = it
		}
	}
	return best
}

func (a *mcpMediaAdapter) resolveServerType(ctx context.Context, serverName string) string {
	sn := strings.TrimSpace(serverName)
	if sn == "" {
		return ""
	}
	if a.deps.MediaServer != nil {
		if cli, err := a.deps.MediaServer.GetClient(sn); err == nil && cli != nil {
			if tp := strings.TrimSpace(cli.Config().Type); tp != "" {
				return strings.ToLower(tp)
			}
		}
	}
	if a.deps.DB != nil {
		if raw, ok, err := a.deps.DB.GetConfig(ctx, "MediaServers"); err == nil && ok && raw != nil {
			if arr, ok := raw.([]any); ok {
				for _, it := range arr {
					m, ok := it.(map[string]any)
					if !ok {
						continue
					}
					cfgName, _ := m["name"].(string)
					if strings.EqualFold(strings.TrimSpace(cfgName), sn) {
						if tp, ok := m["type"].(string); ok && strings.TrimSpace(tp) != "" {
							return strings.ToLower(strings.TrimSpace(tp))
						}
					}
				}
			}
		}
	}
	switch strings.ToLower(sn) {
	case "emby", "jellyfin", "plex":
		return strings.ToLower(sn)
	}
	return ""
}

func parseMCPSeasonInfoJSON(raw string) map[int][]int {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "{}" {
		return nil
	}
	var m map[string][]int
	if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
		return nil
	}
	out := make(map[int][]int, len(m))
	for k, eps := range m {
		sNum, err := strconv.Atoi(strings.TrimSpace(k))
		if err != nil {
			continue
		}
		if len(eps) > 0 {
			cp := make([]int, len(eps))
			copy(cp, eps)
			out[sNum] = cp
		} else {
			out[sNum] = []int{}
		}
	}
	return out
}

func (a *mcpMediaAdapter) Exists(ctx context.Context, title string, tmdbID int, mtype domain.MediaType, season *int, server string) (*mcp.MediaExistResult, error) {
	if a.deps.DB == nil {
		return &mcp.MediaExistResult{Exists: false, Recognized: tmdbID > 0}, nil
	}
	normTitle := strings.TrimSpace(title)
	normServer := strings.TrimSpace(server)
	normType := domain.NormalizeMediaType(string(mtype))

	// 构造带 type/server 精确过滤的查询条件（BUG-072）
	var conds []string
	var args []any
	if tmdbID > 0 {
		conds = append(conds, `tmdbid = ?`)
		args = append(args, tmdbID)
	} else if normTitle != "" {
		conds = append(conds, `(LOWER(COALESCE(title,'')) = LOWER(?) OR LOWER(COALESCE(original_title,'')) = LOWER(?))`)
		args = append(args, normTitle, normTitle)
	} else {
		return &mcp.MediaExistResult{Exists: false, Recognized: false}, nil
	}
	switch normType {
	case domain.MediaTypeMovie:
		conds = append(conds, `item_type IN ('电影','Movie','movie')`)
	case domain.MediaTypeTV:
		conds = append(conds, `item_type IN ('电视剧','Series','TV','tv','show')`)
	}
	if normServer != "" {
		conds = append(conds, `LOWER(COALESCE(server,'')) = LOWER(?)`)
		args = append(args, normServer)
	}

	q := `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(item_type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE ` + strings.Join(conds, " AND ")
	rows, err := a.deps.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		matched       bool
		firstSrv      string
		firstItemID   string
		firstItemType string
		firstTitle    string
		firstYear     string
		firstTMDB     int
		seasons       = make(map[int][]int)
	)
	for rows.Next() {
		var srvName, itemID, itemType, rowTitle, rowYear, seasonRaw string
		var rowTMDB int
		if serr := rows.Scan(&srvName, &itemID, &itemType, &rowTitle, &rowYear, &rowTMDB, &seasonRaw); serr != nil {
			continue
		}
		if itemID == "" {
			continue
		}
		parsedSeasons := parseMCPSeasonInfoJSON(seasonRaw)
		if season != nil {
			// 若指定季号：仅匹配包含该季的记录
			if _, ok := parsedSeasons[*season]; !ok {
				continue
			}
		}
		if !matched {
			matched = true
			firstSrv = srvName
			firstItemID = itemID
			firstItemType = itemType
			firstTitle = rowTitle
			firstYear = rowYear
			firstTMDB = rowTMDB
		}
		for sNum, eps := range parsedSeasons {
			if season != nil && sNum != *season {
				continue
			}
			epSet := make(map[int]struct{}, len(seasons[sNum])+len(eps))
			for _, e := range seasons[sNum] {
				epSet[e] = struct{}{}
			}
			for _, e := range eps {
				if _, dup := epSet[e]; !dup {
					epSet[e] = struct{}{}
					seasons[sNum] = append(seasons[sNum], e)
				}
			}
			if _, ok := seasons[sNum]; !ok {
				seasons[sNum] = []int{}
			}
		}
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, rerr
	}

	if matched {
		resolvedType := domain.NormalizeMediaType(firstItemType)
		if resolvedType == domain.MediaTypeUnknown {
			resolvedType = normType
		}
		return &mcp.MediaExistResult{
			Exists:     true,
			Recognized: true,
			Server:     firstSrv,
			ServerType: a.resolveServerType(ctx, firstSrv),
			ItemID:     firstItemID,
			Media: &domain.MediaInfo{
				Title:  firstTitle,
				Year:   firstYear,
				Type:   resolvedType,
				TMDBID: firstTMDB,
			},
			Seasons: seasons,
		}, nil
	}

	// 未命中库内记录：若提供 tmdbID 或可通过 MediaChain 识别则标记 Recognized=true, Exists=false
	var media *domain.MediaInfo
	recognized := tmdbID > 0
	if !recognized && normTitle != "" && a.deps.MediaChain != nil {
		if _, mi, rerr := a.deps.MediaChain.Recognize(ctx, normTitle, "", nil, false); rerr == nil && mi != nil {
			recognized = true
			media = mi
		}
	}
	return &mcp.MediaExistResult{
		Exists:     false,
		Recognized: recognized,
		Media:      media,
	}, nil
}

type mcpTorrentAdapter struct{ deps Dependencies }

func (a *mcpTorrentAdapter) Search(ctx context.Context, req mcp.TorrentSearchRequest) ([]mcp.TorrentSearchItem, error) {
	if a.deps.SearchChain == nil {
		return []mcp.TorrentSearchItem{}, nil
	}
	title := strings.TrimSpace(req.Title)
	doubanID := strings.TrimSpace(req.DoubanID)
	if title == "" && req.TMDBID <= 0 && doubanID == "" && req.BangumiID <= 0 {
		return nil, errors.New("title、tmdbid、doubanid、bangumiid 至少提供一个有效搜索条件")
	}

	var kws []string
	if title != "" {
		kws = append(kws, title)
	}

	// BUG-094：透传 tmdbid/doubanid/bangumiid 并尝试通过元数据聚合成完整 MediaInfo；透传 rule_groups
	var mediaInfo *domain.MediaInfo
	if req.TMDBID > 0 || doubanID != "" || req.BangumiID > 0 {
		if a.deps.Metadata != nil {
			qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			res, err := a.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
				TMDBID:        req.TMDBID,
				DoubanID:      doubanID,
				BangumiID:     req.BangumiID,
				MediaType:     req.Type,
				Title:         title,
				RecognizeMode: true,
			})
			cancel()
			if err == nil && res != nil && res.Media != nil {
				mediaInfo = res.Media
			}
		}
		if mediaInfo == nil {
			mediaInfo = &domain.MediaInfo{
				Title:     title,
				Type:      req.Type,
				TMDBID:    req.TMDBID,
				DoubanID:  doubanID,
				BangumiID: req.BangumiID,
			}
		} else {
			if mediaInfo.TMDBID == 0 && req.TMDBID > 0 {
				mediaInfo.TMDBID = req.TMDBID
			}
			if mediaInfo.DoubanID == "" && doubanID != "" {
				mediaInfo.DoubanID = doubanID
			}
			if mediaInfo.BangumiID == 0 && req.BangumiID > 0 {
				mediaInfo.BangumiID = req.BangumiID
			}
		}
	}

	// 严格防护：若最终没有任何可用关键词（且元数据也未解析出片名/原名/IMDBID），严禁退化为空关键词全站泛搜
	hasSearchKey := len(kws) > 0
	if !hasSearchKey && mediaInfo != nil {
		if strings.TrimSpace(mediaInfo.Title) != "" ||
			strings.TrimSpace(mediaInfo.OriginalTitle) != "" ||
			strings.TrimSpace(mediaInfo.EnTitle) != "" ||
			strings.TrimSpace(mediaInfo.IMDBID) != "" {
			hasSearchKey = true
		}
	}
	if !hasSearchKey {
		return nil, errors.New("无法根据提供的媒体 ID 解析有效搜索关键词，已拒绝空关键词全站泛搜")
	}

	params := chain.SearchChainParams{
		Keywords:  kws,
		Media:     mediaInfo,
		MediaType: req.Type,
		Season:    req.Season,
		SiteIDs:   req.Sites,
	}
	if len(req.RuleGroups) > 0 {
		params.FilterProfileNames = append([]string(nil), req.RuleGroups...)
		params.FilterProfileName = req.RuleGroups[0]
	}

	items, err := a.deps.SearchChain.SearchStream(ctx, params, nil)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.TorrentSearchItem, 0, len(items))
	for _, it := range items {
		out = append(out, mcp.TorrentSearchItem{
			Torrent: it.Torrent,
			Meta:    it.Parsed,
		})
	}
	return out, nil
}

type mcpSubscribeAdapter struct{ deps Dependencies }

func (a *mcpSubscribeAdapter) pathGuardOptions() domain.PathGuardOptions {
	var opts domain.PathGuardOptions
	if a.deps.Config != nil && a.deps.Config.Bootstrap != nil {
		if cd := strings.TrimSpace(a.deps.Config.Bootstrap.ConfigDir); cd != "" {
			opts.ProtectedDirs = append(opts.ProtectedDirs, cd)
		}
		if dbp := strings.TrimSpace(a.deps.Config.Bootstrap.DBSQLitePath); dbp != "" {
			opts.ProtectedFiles = append(opts.ProtectedFiles, dbp, dbp+"-wal", dbp+"-shm")
		}
	}
	return opts
}

func (a *mcpSubscribeAdapter) validateSavePath(raw string) (string, error) {
	sp := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(sp), "local:") {
		sp = strings.TrimSpace(sp[len("local:"):])
	}
	if sp == "" {
		return "", nil
	}
	opts := a.pathGuardOptions()
	clean, status, msg := domain.ValidateSafeLocalPath(sp, opts)
	if status != domain.PathStatusOK {
		return "", fmt.Errorf("无效或不安全的保存路径 save_path: %s", msg)
	}
	if domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", errors.New("禁止将敏感系统或配置目录设为订阅保存路径")
	}
	return clean, nil
}

func mcpArgInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	case float64:
		if x == math.Trunc(x) && !math.IsInf(x, 0) && !math.IsNaN(x) {
			return int(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func mcpArgBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case int:
		return x != 0, true
	case int64:
		return x != 0, true
	case json.Number:
		n, err := x.Int64()
		return n != 0, err == nil
	case float64:
		return x != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off", "":
			return false, true
		}
	}
	return false, false
}

func mcpArgStringSlice(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	switch arr := v.(type) {
	case []string:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(arr))
		for _, it := range arr {
			s, ok := it.(string)
			if !ok {
				return nil, errors.New("期望字符串数组")
			}
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	default:
		return nil, errors.New("期望字符串数组")
	}
}

func mcpArgInt64Slice(v any) ([]int64, error) {
	if v == nil {
		return nil, nil
	}
	switch arr := v.(type) {
	case []int64:
		out := make([]int64, 0, len(arr))
		for _, n := range arr {
			if n <= 0 {
				return nil, errors.New("站点 ID 必须为正整数")
			}
			out = append(out, n)
		}
		return out, nil
	case []int:
		out := make([]int64, 0, len(arr))
		for _, n := range arr {
			if n <= 0 {
				return nil, errors.New("站点 ID 必须为正整数")
			}
			out = append(out, int64(n))
		}
		return out, nil
	case []any:
		out := make([]int64, 0, len(arr))
		for _, it := range arr {
			n, ok := mcpArgInt(it)
			if !ok || n <= 0 {
				return nil, errors.New("站点 ID 必须为正整数")
			}
			out = append(out, int64(n))
		}
		return out, nil
	default:
		return nil, errors.New("期望正整数数组")
	}
}

func (a *mcpSubscribeAdapter) List(ctx context.Context, state string) ([]mcp.SubscribeRecord, error) {
	if a.deps.SubscribeRepo == nil {
		return []mcp.SubscribeRecord{}, nil
	}
	var (
		list []*chain.SubscribeRecord
		err  error
	)
	if lister, ok := any(a.deps.SubscribeRepo).(allSubscribeLister); ok {
		list, err = lister.ListAllSubscribes(ctx)
	} else {
		list, err = a.deps.SubscribeRepo.ListActiveSubscribes(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]mcp.SubscribeRecord, 0, len(list))
	for _, s := range list {
		if s == nil {
			continue
		}
		if state != "" && s.State != state {
			continue
		}
		out = append(out, toMCPSubscribe(s))
	}
	return out, nil
}

func (a *mcpSubscribeAdapter) Get(ctx context.Context, id int64) (*mcp.SubscribeRecord, error) {
	if a.deps.SubscribeRepo == nil {
		return nil, nil
	}
	s, err := a.deps.SubscribeRepo.GetSubscribe(ctx, id)
	if err != nil || s == nil {
		return nil, err
	}
	r := toMCPSubscribe(s)
	return &r, nil
}

func (a *mcpSubscribeAdapter) Add(ctx context.Context, username string, args map[string]any) (int64, string, error) {
	if a.deps.SubscribeChain == nil {
		return 0, "订阅链未初始化", errors.New("订阅链未初始化")
	}
	name, _ := args["title"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		alt, _ := args["name"].(string)
		name = strings.TrimSpace(alt)
	}
	if name == "" {
		return 0, "订阅名称不能为空", errors.New("订阅名称不能为空")
	}

	rawType, _ := args["type"].(string)
	normType := domain.NormalizeMediaType(rawType)
	if normType == domain.MediaTypeUnknown {
		return 0, "媒体类型无效，仅支持 电影 或 电视剧", errors.New("媒体类型无效，仅支持 电影 或 电视剧")
	}

	var year string
	if rawY, ok := args["year"]; ok && rawY != nil {
		switch y := rawY.(type) {
		case string:
			year = strings.TrimSpace(y)
		default:
			if n, ok := mcpArgInt(rawY); ok && n > 0 {
				year = strconv.Itoa(n)
			}
		}
	}

	rec := &chain.SubscribeRecord{
		Name:     name,
		Year:     year,
		Type:     normType,
		Username: username,
		State:    chain.SubscribeStateNew,
	}

	if rawTMDB, exists := args["tmdbid"]; exists && rawTMDB != nil {
		n, ok := mcpArgInt(rawTMDB)
		if !ok || n < 0 {
			return 0, "tmdbid 必须为非负整数", errors.New("tmdbid 必须为非负整数")
		}
		rec.TMDBID = n
	}
	if rawDouban, exists := args["doubanid"]; exists && rawDouban != nil {
		switch d := rawDouban.(type) {
		case string:
			rec.DoubanID = strings.TrimSpace(d)
		default:
			if n, ok := mcpArgInt(rawDouban); ok && n > 0 {
				rec.DoubanID = strconv.Itoa(n)
			}
		}
	}
	if rawBgm, exists := args["bangumiid"]; exists && rawBgm != nil {
		n, ok := mcpArgInt(rawBgm)
		if !ok || n < 0 {
			return 0, "bangumiid 必须为非负整数", errors.New("bangumiid 必须为非负整数")
		}
		rec.BangumiID = n
	}
	if rawIMDB, ok := args["imdbid"].(string); ok {
		rec.IMDBID = strings.TrimSpace(rawIMDB)
	}
	// 兼容 media_source + media_id 组合映射
	mediaSource, _ := args["media_source"].(string)
	mediaID, _ := args["media_id"].(string)
	mediaSource = strings.ToLower(strings.TrimSpace(mediaSource))
	mediaID = strings.TrimSpace(mediaID)
	if mediaID != "" {
		switch mediaSource {
		case "themoviedb", "tmdb":
			if rec.TMDBID == 0 {
				if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
					rec.TMDBID = n
				}
			}
		case "douban":
			if rec.DoubanID == "" {
				rec.DoubanID = mediaID
			}
		case "bangumi":
			if rec.BangumiID == 0 {
				if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
					rec.BangumiID = n
				}
			}
		}
	}

	if rawSeason, exists := args["season"]; exists && rawSeason != nil {
		n, ok := mcpArgInt(rawSeason)
		if !ok || n < 0 {
			return 0, "season 必须为非负整数", errors.New("season 必须为非负整数")
		}
		rec.Season = n
		if n == 0 && normType == domain.MediaTypeTV {
			rec.Note = map[string]any{"explicit_season_zero": true}
		}
	}
	if rawTotal, exists := args["total_episode"]; exists && rawTotal != nil {
		n, ok := mcpArgInt(rawTotal)
		if !ok || n < 0 {
			return 0, "total_episode 必须为非负整数", errors.New("total_episode 必须为非负整数")
		}
		rec.TotalEpisode = n
	}
	if rawStart, exists := args["start_episode"]; exists && rawStart != nil {
		n, ok := mcpArgInt(rawStart)
		if !ok || n < 0 {
			return 0, "start_episode 必须为非负整数", errors.New("start_episode 必须为非负整数")
		}
		rec.StartEpisode = n
	}

	if v, ok := args["quality"].(string); ok {
		rec.Quality = strings.TrimSpace(v)
	}
	if v, ok := args["resolution"].(string); ok {
		rec.Resolution = strings.TrimSpace(v)
	}
	if v, ok := args["effect"].(string); ok {
		rec.Effect = strings.TrimSpace(v)
	}
	if v, ok := args["include"].(string); ok {
		rec.Include = v
	}
	if v, ok := args["exclude"].(string); ok {
		rec.Exclude = v
	}
	if rawFG, exists := args["filter_groups"]; exists && rawFG != nil {
		fg, err := mcpArgStringSlice(rawFG)
		if err != nil {
			return 0, "filter_groups 格式无效: " + err.Error(), err
		}
		rec.FilterGroups = fg
	}
	if rawSites, exists := args["sites"]; exists && rawSites != nil {
		sites, err := mcpArgInt64Slice(rawSites)
		if err != nil {
			return 0, "sites 格式无效: " + err.Error(), err
		}
		rec.Sites = sites
	}
	if v, ok := args["downloader"].(string); ok {
		rec.Downloader = strings.TrimSpace(v)
	}
	if rawSP, exists := args["save_path"]; exists && rawSP != nil {
		spStr, ok := rawSP.(string)
		if !ok {
			return 0, "save_path 必须为字符串", errors.New("save_path 必须为字符串")
		}
		cleanSP, err := a.validateSavePath(spStr)
		if err != nil {
			return 0, err.Error(), err
		}
		rec.SavePath = cleanSP
	}
	if rawBV, exists := args["best_version"]; exists && rawBV != nil {
		b, ok := mcpArgBool(rawBV)
		if !ok {
			return 0, "best_version 必须为布尔值或 0/1", errors.New("best_version 必须为布尔值或 0/1")
		}
		rec.BestVersion = b
	}
	if rawBVF, exists := args["best_version_full"]; exists && rawBVF != nil {
		b, ok := mcpArgBool(rawBVF)
		if !ok {
			return 0, "best_version_full 必须为布尔值或 0/1", errors.New("best_version_full 必须为布尔值或 0/1")
		}
		rec.BestVersionFull = b
	}
	if rawIV, exists := args["include_variants"]; exists && rawIV != nil {
		b, ok := mcpArgBool(rawIV)
		if !ok {
			return 0, "include_variants 必须为布尔值或 0/1", errors.New("include_variants 必须为布尔值或 0/1")
		}
		rec.IncludeVariants = b
	}
	if rawIVT, exists := args["include_variant_types"]; exists && rawIVT != nil {
		ivt, err := mcpArgStringSlice(rawIVT)
		if err != nil {
			return 0, "include_variant_types 格式无效: " + err.Error(), err
		}
		rec.IncludeVariantTypes = ivt
	}
	if rawSIMDB, exists := args["search_imdbid"]; exists && rawSIMDB != nil {
		b, ok := mcpArgBool(rawSIMDB)
		if !ok {
			return 0, "search_imdbid 必须为布尔值或 0/1", errors.New("search_imdbid 必须为布尔值或 0/1")
		}
		rec.SearchIMDBID = b
	}
	if rawSN, exists := args["skip_notify"]; exists && rawSN != nil {
		b, ok := mcpArgBool(rawSN)
		if !ok {
			return 0, "skip_notify 必须为布尔值或 0/1", errors.New("skip_notify 必须为布尔值或 0/1")
		}
		rec.SkipNotify = b
	}
	if v, ok := args["custom_words"].(string); ok {
		rec.CustomWords = v
	}
	if v, ok := args["keyword"].(string); ok {
		rec.Keyword = strings.TrimSpace(v)
	}
	if v, ok := args["media_category"].(string); ok {
		rec.MediaCategory = strings.TrimSpace(v)
	}
	if rawEG, exists := args["episode_group"]; exists && rawEG != nil {
		eg, ok := rawEG.(string)
		if !ok {
			return 0, "episode_group 必须为字符串", errors.New("episode_group 必须为字符串")
		}
		egTrim := strings.TrimSpace(eg)
		rec.EpisodeGroup = &egTrim
	}

	isSuper := false
	if mp, ok := mcp.PrincipalFromContext(ctx); ok && mp != nil {
		isSuper = mp.IsAdmin
	} else if ap, ok := PrincipalFromContext(ctx); ok && ap != nil {
		isSuper = ap.IsAdmin()
	}

	id, err := a.deps.SubscribeChain.AddSubscribe(ctx, rec, isSuper, true)
	if err != nil {
		return 0, err.Error(), err
	}
	return id, "添加订阅成功", nil
}

func (a *mcpSubscribeAdapter) Update(ctx context.Context, id int64, safePatch map[string]any) (*mcp.SubscribeRecord, error) {
	if a.deps.SubscribeRepo == nil {
		return nil, errors.New("订阅仓储未初始化")
	}
	if a.deps.SubscribeChain != nil {
		unlock, lerr := a.deps.SubscribeChain.AcquireSubscribeLock(ctx, id)
		if lerr != nil {
			return nil, fmt.Errorf("获取订阅锁失败: %w", lerr)
		}
		defer unlock()
	}
	s, err := a.deps.SubscribeRepo.GetSubscribe(ctx, id)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errors.New("订阅不存在")
	}

	for k, val := range safePatch {
		switch k {
		case "state":
			st, ok := val.(string)
			st = strings.ToUpper(strings.TrimSpace(st))
			if !ok || (st != "N" && st != "R" && st != "P" && st != "S" && st != "H") {
				return nil, errors.New("state 仅支持 N/R/P/S/H")
			}
			s.State = st
		case "keyword":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("keyword 必须为字符串")
			}
			s.Keyword = strings.TrimSpace(v)
		case "save_path":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("save_path 必须为字符串")
			}
			cleanSP, err := a.validateSavePath(v)
			if err != nil {
				return nil, err
			}
			s.SavePath = cleanSP
		case "best_version":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("best_version 必须为布尔值或 0/1")
			}
			s.BestVersion = b
		case "best_version_full":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("best_version_full 必须为布尔值或 0/1")
			}
			s.BestVersionFull = b
		case "include_variants":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("include_variants 必须为布尔值或 0/1")
			}
			s.IncludeVariants = b
		case "include_variant_types":
			ivt, err := mcpArgStringSlice(val)
			if err != nil {
				return nil, fmt.Errorf("include_variant_types 格式无效: %w", err)
			}
			s.IncludeVariantTypes = ivt
		case "search_imdbid":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("search_imdbid 必须为布尔值或 0/1")
			}
			s.SearchIMDBID = b
		case "quality":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("quality 必须为字符串")
			}
			s.Quality = strings.TrimSpace(v)
		case "resolution":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("resolution 必须为字符串")
			}
			s.Resolution = strings.TrimSpace(v)
		case "effect":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("effect 必须为字符串")
			}
			s.Effect = strings.TrimSpace(v)
		case "include":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("include 必须为字符串")
			}
			s.Include = v
		case "exclude":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("exclude 必须为字符串")
			}
			s.Exclude = v
		case "filter_groups":
			fg, err := mcpArgStringSlice(val)
			if err != nil {
				return nil, fmt.Errorf("filter_groups 格式无效: %w", err)
			}
			s.FilterGroups = fg
		case "sites":
			sites, err := mcpArgInt64Slice(val)
			if err != nil {
				return nil, fmt.Errorf("sites 格式无效: %w", err)
			}
			s.Sites = sites
		case "downloader":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("downloader 必须为字符串")
			}
			s.Downloader = strings.TrimSpace(v)
		case "total_episode":
			n, ok := mcpArgInt(val)
			if !ok || n < 0 {
				return nil, errors.New("total_episode 必须为非负整数")
			}
			s.TotalEpisode = n
		case "start_episode":
			n, ok := mcpArgInt(val)
			if !ok || n < 0 {
				return nil, errors.New("start_episode 必须为非负整数")
			}
			s.StartEpisode = n
		case "lack_episode":
			n, ok := mcpArgInt(val)
			if !ok || n < 0 {
				return nil, errors.New("lack_episode 必须为非负整数")
			}
			s.LackEpisode = n
		case "custom_words":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("custom_words 必须为字符串")
			}
			s.CustomWords = v
		case "media_category":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("media_category 必须为字符串")
			}
			s.MediaCategory = strings.TrimSpace(v)
		case "episode_group":
			if val == nil {
				s.EpisodeGroup = nil
			} else {
				v, ok := val.(string)
				if !ok {
					return nil, errors.New("episode_group 必须为字符串")
				}
				egTrim := strings.TrimSpace(v)
				s.EpisodeGroup = &egTrim
			}
		}
	}

	if err := a.deps.SubscribeRepo.SaveSubscribe(ctx, s); err != nil {
		return nil, err
	}
	// 保存后重新从数据库查询最新持久化记录，确保返回视图与 GET /api/v1/subscribe/{id} 100% 一致
	fresh, ferr := a.deps.SubscribeRepo.GetSubscribe(ctx, id)
	if ferr == nil && fresh != nil {
		r := toMCPSubscribe(fresh)
		return &r, nil
	}
	r := toMCPSubscribe(s)
	return &r, nil
}

func (a *mcpSubscribeAdapter) Delete(ctx context.Context, id int64) error {
	err := a.deps.DB.DeleteSubscribeByID(ctx, id)
	if err == nil && a.deps.SubscribeRepo != nil {
		a.deps.SubscribeRepo.InvalidateCompactDecisionCache(id)
	}
	return err
}

func (a *mcpSubscribeAdapter) TriggerSearch(ctx context.Context, id *int64, forceSearch bool) error {
	if a.deps.SubscribeChain == nil {
		return errors.New("订阅搜索链未初始化，无法触发搜索")
	}
	trigger := "schedule"
	if forceSearch {
		trigger = "manual"
	}
	if id != nil {
		// 指定单个订阅搜索时，手动触发始终允许搜索（forceSearch 显式透传）
		singleTrigger := "manual"
		_, err := a.deps.SubscribeChain.ExecuteSubscribeSearch(ctx, *id, singleTrigger, nil)
		return err
	}
	// BUG-074：无 id 时执行真实全量订阅后台搜索并透传 force_search，未配置仓储或查无待搜订阅时拒绝返回空操作假成功
	if a.deps.SubscribeRepo == nil {
		return errors.New("订阅仓储未初始化，无法触发全量订阅搜索")
	}
	var (
		subs []*chain.SubscribeRecord
		err  error
	)
	if forceSearch {
		if lister, ok := any(a.deps.SubscribeRepo).(allSubscribeLister); ok {
			subs, err = lister.ListAllSubscribes(ctx)
		} else {
			subs, err = a.deps.SubscribeRepo.ListActiveSubscribes(ctx)
		}
	} else {
		subs, err = a.deps.SubscribeRepo.ListActiveSubscribes(ctx)
	}
	if err != nil {
		return fmt.Errorf("查询待搜索订阅列表失败: %w", err)
	}
	targetIDs := make([]int64, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || sub.ID <= 0 {
			continue
		}
		st := strings.ToUpper(strings.TrimSpace(sub.State))
		if !forceSearch && (st == "P" || st == "S" || st == "H") {
			continue
		}
		targetIDs = append(targetIDs, sub.ID)
	}
	if len(targetIDs) == 0 {
		return errors.New("当前没有可触发搜索的订阅")
	}
	subChain := a.deps.SubscribeChain
	go func(ids []int64, trig string) {
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		for _, sid := range ids {
			if bgCtx.Err() != nil {
				return
			}
			_, _ = subChain.ExecuteSubscribeSearch(bgCtx, sid, trig, nil)
		}
	}(targetIDs, trigger)
	return nil
}

func toMCPSubscribe(s *chain.SubscribeRecord) mcp.SubscribeRecord {
	se := s.Season
	bv := 0
	if s.BestVersion {
		bv = 1
	}
	bvf := 0
	if s.BestVersionFull {
		bvf = 1
	}
	iv := 0
	if s.IncludeVariants {
		iv = 1
	}
	simdb := 0
	if s.SearchIMDBID {
		simdb = 1
	}
	var eg string
	if s.EpisodeGroup != nil {
		eg = *s.EpisodeGroup
	}
	var mediaSource, mediaID string
	switch {
	case s.TMDBID > 0:
		mediaSource = "themoviedb"
		mediaID = strconv.Itoa(s.TMDBID)
	case s.DoubanID != "":
		mediaSource = "douban"
		mediaID = s.DoubanID
	case s.BangumiID > 0:
		mediaSource = "bangumi"
		mediaID = strconv.Itoa(s.BangumiID)
	default:
		mediaSource = strings.TrimSpace(s.MediaSource)
		mediaID = strings.TrimSpace(s.MediaID)
	}
	return mcp.SubscribeRecord{
		ID:                  s.ID,
		Name:                s.Name,
		Year:                s.Year,
		Type:                string(s.Type),
		Season:              &se,
		TMDBID:              s.TMDBID,
		DoubanID:            s.DoubanID,
		BangumiID:           s.BangumiID,
		IMDBID:              s.IMDBID,
		MediaSource:         mediaSource,
		MediaID:             mediaID,
		SearchIMDBID:        simdb,
		Username:            s.Username,
		State:               s.State,
		TotalEpisode:        s.TotalEpisode,
		StartEpisode:        s.StartEpisode,
		LackEpisode:         s.LackEpisode,
		BestVersion:         bv,
		BestVersionFull:     bvf,
		IncludeVariants:     iv,
		IncludeVariantTypes: s.IncludeVariantTypes,
		Quality:             s.Quality,
		Resolution:          s.Resolution,
		Effect:              s.Effect,
		Include:             s.Include,
		Exclude:             s.Exclude,
		FilterGroups:        s.FilterGroups,
		Sites:               s.Sites,
		SavePath:            s.SavePath,
		Downloader:          s.Downloader,
		CustomWords:         s.CustomWords,
		Keyword:             s.Keyword,
		EpisodeGroup:        eg,
		MediaCategory:       s.MediaCategory,
		LastUpdate:          s.LastUpdate,
	}
}

type mcpDownloadAdapter struct {
	deps     Dependencies
	httpPool *sharedProxyTransportPool
}

func (a *mcpDownloadAdapter) List(ctx context.Context, dlName string) ([]mcp.DownloadItem, error) {
	if a.deps.Downloader == nil {
		return []mcp.DownloadItem{}, nil
	}
	names := a.deps.Downloader.ListNames()
	if dlName != "" {
		names = []string{dlName}
	}
	out := make([]mcp.DownloadItem, 0)
	for _, n := range names {
		items, err := a.deps.Downloader.ListTorrents(ctx, n, downloader.ListFilter{
			Tags: a.deps.Downloader.RequiredTags(),
		})
		if err != nil {
			continue
		}
		for _, t := range items {
			out = append(out, mcp.DownloadItem{
				Hash: t.Hash, Name: t.Name, Title: t.Name, State: t.State, Progress: t.Progress,
				Size: t.Size, Downloader: n, SavePath: t.SavePath,
			})
		}
	}
	return out, nil
}

// findTorrentInDriver 委托 L2 downloader.FindTorrentInDriver 按 BEP-52 Hybrid/v2 兼容口径定位真实种子与主索引 Hash。
func findTorrentInDriver(ctx context.Context, drv downloader.Downloader, rawHash string) (downloader.TorrentItem, string, bool, error) {
	return downloader.FindTorrentInDriver(ctx, drv, rawHash)
}

// releaseSubscribeLeasesForTorrent 释放入参 hash、真实索引 targetHash 及 Hybrid v1/v2 关联 hash 上的全部订阅在途租约。
func releaseSubscribeLeasesForTorrent(subChain *chain.SubscribeChain, inputHash, targetHash string, item downloader.TorrentItem) {
	if subChain == nil {
		return
	}
	rawList := []string{inputHash, targetHash, item.Hash, item.InfoHashV1, item.InfoHashV2}
	if v2 := downloader.NormalizeHash(item.InfoHashV2); len(v2) == 64 {
		rawList = append(rawList, v2[:40])
	}
	if in := downloader.NormalizeHash(inputHash); len(in) == 64 {
		rawList = append(rawList, in[:40])
	}
	seen := make(map[string]struct{}, len(rawList))
	for _, raw := range rawList {
		nh := downloader.NormalizeHash(raw)
		if nh == "" {
			continue
		}
		if _, dup := seen[nh]; dup {
			continue
		}
		seen[nh] = struct{}{}
		subChain.ReleaseLeasesByHash(nh)
	}
}

func (a *mcpDownloadAdapter) Control(ctx context.Context, hash, action, dlName string) (bool, error) {
	if a.deps.Downloader == nil {
		return false, errors.New("下载器未初始化")
	}
	normHash := downloader.NormalizeHash(hash)
	if len(downloader.TorrentHashCandidates(normHash)) == 0 {
		return false, errors.New("非法的下载任务 hash")
	}
	normAction := strings.ToLower(strings.TrimSpace(action))
	switch normAction {
	case "start", "resume", "stop", "pause", "delete", "remove":
	default:
		return false, fmt.Errorf("不支持的下载控制操作: %s", strings.TrimSpace(action))
	}

	targetDL := strings.TrimSpace(dlName)
	names := a.deps.Downloader.ListNames()
	if targetDL != "" {
		if _, err := a.deps.Downloader.Get(targetDL); err != nil {
			return false, fmt.Errorf("下载器实例不存在: %s", targetDL)
		}
		names = []string{targetDL}
	}

	availableDrivers := 0
	foundHash := false
	var lastOpErr error
	for _, n := range names {
		drv, err := a.deps.Downloader.Get(n)
		if err != nil || drv == nil {
			continue
		}
		availableDrivers++
		matchedItem, targetHash, found, lerr := findTorrentInDriver(ctx, drv, normHash)
		if lerr != nil {
			lastOpErr = lerr
			continue
		}
		if !found {
			continue
		}
		foundHash = true
		switch normAction {
		case "start", "resume":
			err = drv.StartTorrents(ctx, []string{targetHash})
		case "stop", "pause":
			err = drv.StopTorrents(ctx, []string{targetHash})
		case "delete", "remove":
			_, err = drv.RemoveTorrents(ctx, []string{targetHash}, false)
			if err == nil {
				releaseSubscribeLeasesForTorrent(a.deps.SubscribeChain, normHash, targetHash, matchedItem)
			}
		}
		if err == nil {
			return true, nil
		}
		lastOpErr = err
	}
	if !foundHash {
		if availableDrivers == 0 && lastOpErr == nil {
			return false, errors.New("没有可用的下载器实例")
		}
		if lastOpErr == nil {
			return false, fmt.Errorf("下载任务不存在: %s", normHash)
		}
		return false, lastOpErr
	}
	if lastOpErr != nil {
		return false, lastOpErr
	}
	return false, errors.New("操作下载任务失败")
}

func decodeMCPTorrentContent(raw string) ([]byte, error) {
	cleaned := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, raw)
	if cleaned == "" {
		return nil, errors.New("torrent_content 不能为空")
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(cleaned); err == nil && len(b) > 0 {
			return b, nil
		}
	}
	return nil, errors.New("torrent_content 不是有效的 Base64 编码")
}

func (a *mcpDownloadAdapter) Add(ctx context.Context, username string, args map[string]any) (bool, string, any, error) {
	if a.deps.Downloader == nil {
		return false, "下载器未初始化", nil, errors.New("下载器未初始化")
	}
	enclosureRaw, _ := args["enclosure"].(string)
	enclosure := strings.TrimSpace(enclosureRaw)
	torrentContentRaw, _ := args["torrent_content"].(string)
	torrentContent := strings.TrimSpace(torrentContentRaw)
	// BUG-075：禁止空 URL 与空种子任务，必须至少提供有效 enclosure 或 torrent_content
	if enclosure == "" && torrentContent == "" {
		return false, "enclosure 与 torrent_content 不能同时为空", nil, errors.New("enclosure 与 torrent_content 不能同时为空")
	}
	dlNameHint, _ := args["downloader"].(string)
	rawSavePath, _ := args["save_path"].(string)
	title, _ := args["title"].(string)
	description, _ := args["description"].(string)
	category, _ := args["category"].(string)
	pageURL, _ := args["page_url"].(string)
	siteNameHint, _ := args["site_name"].(string)
	mediaSource, _ := args["media_source"].(string)
	mediaID, _ := args["media_id"].(string)
	tmdbID, _ := mcpArgInt(args["tmdbid"])

	// 1. 站点参数优先读取 Schema 声明的 site，向后兼容历史调用方传入的 site_id
	siteIDRaw := args["site"]
	if siteIDRaw == nil {
		siteIDRaw = args["site_id"]
	}
	siteRow := matchSiteForDownloadWithDB(ctx, a.deps.DB, enclosure, pageURL, siteIDRaw, siteNameHint)

	// 2. 复用 ResolveTargetStrict：显式指定 > 站点绑定下载器 > 公开 BT 站 bt_default (+bt_save_path) > 系统默认 > 首个可用
	siteDownloader := ""
	sitePublic := false
	if siteRow != nil {
		siteDownloader = strings.TrimSpace(siteRow.Downloader)
		sitePublic = siteRow.Public != 0
	}
	explicitDL := strings.TrimSpace(dlNameHint)
	dlName, btSavePath, resolveErr := a.deps.Downloader.ResolveTargetStrict(explicitDL, siteDownloader, sitePublic)
	if resolveErr != nil {
		if explicitDL != "" {
			msg := fmt.Sprintf("指定的下载器不存在: %s", explicitDL)
			return false, msg, nil, errors.New(msg)
		}
		return false, "未找到可用下载器", nil, errors.New("未找到可用下载器")
	}
	drv, err := a.deps.Downloader.Get(dlName)
	if err != nil || drv == nil {
		return false, "未找到可用下载器", nil, errors.New("未找到可用下载器")
	}

	// 3. 轻量识别媒体上下文（供自动分配下载目录、downloadhistory 落库与 EventDownloadAdded 通知使用）
	var (
		mediaTitle  = strings.TrimSpace(title)
		mediaYear   string
		mediaType   = "未知"
		mediaCat    string
		seasons     string
		episodes    string
		posterURL   string
		backdropURL string
		parsed      *domain.ParsedMedia
		resolved    *domain.MediaInfo
	)
	if a.deps.Recognizer != nil && mediaTitle != "" {
		if pm, perr := a.deps.Recognizer.Parse(ctx, mediaTitle, description, nil, false); perr == nil && pm != nil {
			parsed = pm
			if pm.Type != "" && pm.Type != domain.MediaTypeUnknown {
				mediaType = string(pm.Type)
			}
			if pm.Year != "" {
				mediaYear = pm.Year
			}
			if domain.NormalizeMediaType(mediaType) == domain.MediaTypeTV {
				pS, pE := formatParsedSeasonEpisodes(pm)
				seasons = pS
				episodes = pE
			}
		}
	}
	if a.deps.MediaChain != nil && (tmdbID > 0 || (strings.TrimSpace(mediaSource) != "" && strings.TrimSpace(mediaID) != "")) {
		qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var med *domain.MediaInfo
		if strings.TrimSpace(mediaSource) != "" && strings.TrimSpace(mediaID) != "" {
			med, _ = a.deps.MediaChain.GetDetail(qCtx, strings.TrimSpace(mediaSource), strings.TrimSpace(mediaID), domain.NormalizeMediaType(mediaType))
		} else if tmdbID > 0 {
			med, _ = a.deps.MediaChain.GetDetail(qCtx, "themoviedb", strconv.Itoa(tmdbID), domain.NormalizeMediaType(mediaType))
		}
		cancel()
		if med != nil {
			resolved = med
			if strings.TrimSpace(med.Title) != "" {
				mediaTitle = strings.TrimSpace(med.Title)
			}
			if strings.TrimSpace(med.Year) != "" {
				mediaYear = strings.TrimSpace(med.Year)
			}
			if med.Type != "" && med.Type != domain.MediaTypeUnknown {
				mediaType = string(med.Type)
			}
			if strings.TrimSpace(med.Category) != "" {
				mediaCat = strings.TrimSpace(med.Category)
			}
			if med.TMDBID > 0 {
				tmdbID = med.TMDBID
			}
			posterURL = strings.TrimSpace(med.PosterPath)
			backdropURL = strings.TrimSpace(med.BackdropPath)
			if backdropURL == "" {
				backdropURL = posterURL
			}
		}
	}
	if parsed != nil {
		if inv, ok := a.deps.PluginHost.(domain.MediaCorrectionHookInvoker); ok && tmdbID > 0 {
			if resolved == nil {
				resolved = &domain.MediaInfo{TMDBID: tmdbID, Type: domain.NormalizeMediaType(mediaType), Title: mediaTitle, Year: mediaYear}
			} else if resolved.TMDBID <= 0 {
				cp := *resolved
				cp.TMDBID, cp.Type, cp.Title, cp.Year = tmdbID, domain.NormalizeMediaType(mediaType), mediaTitle, mediaYear
				resolved = &cp
			}
			cp := *parsed
			parsed = &cp
			if domain.ApplyMediaCorrection(ctx, inv, parsed, resolved, "search", strings.TrimSpace(title), strings.TrimSpace(description), "", nil) {
				seasons, episodes = formatParsedSeasonEpisodes(parsed)
			}
		}
	}

	// 4. save_path 安全守卫（拦截敏感目录与 ..），为空时回退 btSavePath -> Directories 自动目录分配
	savePath := ""
	if strings.TrimSpace(rawSavePath) != "" {
		cleanSP, spErr := validateSafeSavePathForDeps(a.deps, rawSavePath)
		if spErr != nil {
			return false, spErr.Error(), nil, spErr
		}
		savePath = cleanSP
	} else {
		if btSavePath != "" {
			savePath = btSavePath
		}
		if savePath == "" && a.deps.DB != nil {
			mType := ""
			if mediaType != "" && mediaType != "未知" {
				mType = normalizeMediaTypeLabel(mediaType)
			}
			savePath = resolveDownloadPathFromDirectories(ctx, a.deps.DB, mType, mediaCat)
		}
	}

	var extraTags []string
	if rawTags, exists := args["tags"]; exists && rawTags != nil {
		if tags, terr := mcpArgStringSlice(rawTags); terr == nil {
			extraTags = tags
		}
	}
	opts := downloader.AddOptions{
		SavePath: strings.TrimSpace(savePath),
		Category: strings.TrimSpace(category),
		Tags:     a.deps.Downloader.MergeTorrentTags(extraTags),
	}
	if rawPaused, exists := args["paused"]; exists && rawPaused != nil {
		if b, ok := mcpArgBool(rawPaused); ok {
			opts.Paused = b
		}
	}

	// 5. 解码并校验 torrent_content Bencode 合法性，或带站点认证与代理 Transport 预拉 HTTP(S) .torrent
	if torrentContent != "" {
		rawBytes, derr := decodeMCPTorrentContent(torrentContent)
		if derr != nil {
			return false, derr.Error(), nil, derr
		}
		if _, verr := downloader.ExtractRawInfoBytes(rawBytes); verr != nil {
			msg := fmt.Sprintf("torrent_content 不是有效的 .torrent 文件: %v", verr)
			return false, msg, nil, errors.New(msg)
		}
		opts.TorrentBytes = rawBytes
		fn := strings.TrimSpace(title)
		if fn == "" {
			fn = "upload.torrent"
		} else if !strings.HasSuffix(strings.ToLower(fn), ".torrent") {
			fn += ".torrent"
		}
		opts.FileName = fn
	}
	if enclosure != "" && len(opts.TorrentBytes) == 0 {
		if strings.HasPrefix(strings.ToLower(enclosure), "magnet:") {
			opts.Magnet = enclosure
		} else if strings.HasPrefix(strings.ToLower(enclosure), "http://") || strings.HasPrefix(strings.ToLower(enclosure), "https://") {
			cookie := ""
			apiKey := ""
			ua := ""
			referer := strings.TrimSpace(pageURL)
			siteName := strings.TrimSpace(siteNameHint)
			useProxy := false
			hasSiteCtx := siteRow != nil || strings.TrimSpace(siteNameHint) != "" || siteIDRaw != nil
			isPublicSite := false
			if siteRow != nil {
				cookie = siteRow.Cookie
				apiKey = strings.TrimSpace(siteRow.APIKey)
				if apiKey == "" {
					apiKey = strings.TrimSpace(siteRow.Token)
				}
				ua = siteRow.UA
				useProxy = siteRow.Proxy > 0
				if referer == "" {
					referer = siteRow.URL
				}
				if siteName == "" {
					siteName = siteRow.Name
				}
				isPublicSite = siteRow.Public != 0
			}
			pool := a.httpPool
			if pool == nil {
				pool = &sharedProxyTransportPool{}
			}
			httpCli := pool.newHTTPClient(ctx, a.deps, 25*time.Second, useProxy)
			fetched, ferr := fetchTorrentWithSiteClient(ctx, httpCli, indexer.TorrentFetchOptions{
				URL:      enclosure,
				Cookie:   cookie,
				APIKey:   apiKey,
				UA:       ua,
				Referer:  referer,
				SiteName: siteName,
			})
			if ferr != nil {
				if indexer.ShouldBlockDirectURLFallback(indexer.FallbackBlockCheck{
					URL:        enclosure,
					Cookie:     cookie,
					APIKey:     apiKey,
					HasSite:    hasSiteCtx,
					SitePublic: isPublicSite,
					FetchErr:   ferr,
				}) {
					if a.deps.Logs != nil {
						a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 预拉取私有站点种子失败，禁止回退裸链",
							"channel", "MCP", "downloader", dlName, "site", siteName, "title", strings.TrimSpace(title), "error", ferr.Error())
					}
					return false, ferr.Error(), nil, ferr
				}
				opts.URL = enclosure
			} else if fetched.Magnet != "" {
				opts.Magnet = fetched.Magnet
			} else if len(fetched.TorrentBytes) > 0 {
				opts.TorrentBytes = fetched.TorrentBytes
				fn := strings.TrimSpace(title)
				if fn == "" {
					fn = "moviepilot.torrent"
				} else if !strings.HasSuffix(strings.ToLower(fn), ".torrent") {
					fn += ".torrent"
				}
				opts.FileName = fn
			} else {
				opts.URL = enclosure
			}
		} else {
			opts.URL = enclosure
		}
	}

	submittedRemoteURLOnly := len(opts.TorrentBytes) == 0 && strings.TrimSpace(opts.Magnet) == "" && strings.TrimSpace(opts.URL) != ""
	preHashes, _ := downloader.ExtractInfoHashes(opts.TorrentBytes, firstNonEmptyAPI(opts.Magnet, opts.URL))
	preHashCandidates := preHashes.Candidates()
	unlockDownloadAdd, lockedDownloadKeys := sharedDownloadAddLocker.LockAll(dlName, preHashCandidates...)
	defer func() {
		if unlockDownloadAdd != nil {
			unlockDownloadAdd()
		}
	}()

	preVerifiedOwned := false
	if len(preHashCandidates) > 0 {
		preCheck := checkExistingTorrentOwnershipForAPI(ctx, a.deps.Downloader, drv, a.deps.DB, dlName, opts, preHashCandidates, false)
		if preCheck.Found {
			if preCheck.ForeignOwned {
				msg := "下载器中已存在相同任务但归属/保存路径不属于当前实例，已拒绝接管以免串扰原任务"
				if a.deps.Logs != nil {
					a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 推送下载命中外部实例同 hash 任务，已拒绝接管且未修改原任务标签",
						"channel", "MCP",
						"downloader", dlName,
						"title", strings.TrimSpace(title),
						"hash", preCheck.MatchedHash,
						"existing_save_path", preCheck.Existing.SavePath,
						"existing_tags", strings.Join(preCheck.Existing.Tags, ","),
						"expected_save_path", opts.SavePath,
						"reason", preCheck.Ownership.Reason,
					)
				}
				return false, msg, map[string]any{
					"downloader":    dlName,
					"hash":          preCheck.MatchedHash,
					"foreign_owned": true,
					"reason":        preCheck.Ownership.Reason,
				}, fmt.Errorf("%w: %s", downloader.ErrTorrentOwnedByForeignInstance, preCheck.Ownership.Reason)
			}
			preVerifiedOwned = true
		}
	}

	startAt := time.Now()
	res, err := drv.AddTorrent(ctx, opts)
	if err != nil {
		return false, err.Error(), nil, err
	}
	resHash := ""
	resName := ""
	resAlreadyExists := false
	resUnconfirmed := false
	if res != nil {
		resHash = strings.TrimSpace(res.Hash)
		resName = strings.TrimSpace(res.Name)
		resAlreadyExists = res.AlreadyExists
		resUnconfirmed = res.Unconfirmed
	}
	if (submittedRemoteURLOnly && resHash == "" && !resAlreadyExists) || (resUnconfirmed && resHash == "" && !resAlreadyExists) {
		msg := "链接已提交给下载器，但未确认下载任务创建（目标链接可能无法访问或不是有效的 .torrent 文件）"
		if a.deps.Logs != nil {
			a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 下载链接已提交但未确认下载器创建任务，跳过历史落库与开始下载通知",
				"channel", "MCP", "downloader", dlName, "title", strings.TrimSpace(title), "reason", "download_task_unconfirmed",
				"span_ms", time.Since(startAt).Milliseconds())
		}
		return false, msg, res, errors.New(msg)
	}
	if resAlreadyExists {
		if !preVerifiedOwned {
			var postHashes []string
			if resHash != "" {
				postHashes = append(postHashes, resHash)
			}
			postHashes = append(postHashes, preHashCandidates...)
			postCheck := checkExistingTorrentOwnershipForAPI(ctx, a.deps.Downloader, drv, a.deps.DB, dlName, opts, postHashes, true)
			if postCheck.Err != nil || !postCheck.Found {
				verifyReason := "下载器未返回该已存在任务的详细信息，无法核验归属"
				if postCheck.Err != nil {
					verifyReason = postCheck.Err.Error()
				}
				msg := "下载器中已存在相同任务但归属核验失败，已拒绝接管以免串扰外部任务"
				if a.deps.Logs != nil {
					a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 推送下载返回已存在任务但 Post-Add 归属校验失败，已 Fail-Closed 拒绝修改标签与落库",
						"channel", "MCP",
						"downloader", dlName,
						"title", strings.TrimSpace(title),
						"hash", resHash,
						"reason", verifyReason,
					)
				}
				var retErr error
				if postCheck.Err != nil {
					retErr = fmt.Errorf("%s: %w", msg, postCheck.Err)
				} else {
					retErr = fmt.Errorf("%s: %s", msg, verifyReason)
				}
				return false, msg, map[string]any{
					"downloader":           dlName,
					"hash":                 resHash,
					"ownership_unverified": true,
					"reason":               verifyReason,
				}, retErr
			}
			if postCheck.ForeignOwned {
				msg := "下载器中已存在相同任务但归属/保存路径不属于当前实例，已拒绝接管以免串扰原任务"
				if a.deps.Logs != nil {
					a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 推送下载返回已存在外部实例同 hash 任务，已拒绝修改标签与落库",
						"channel", "MCP",
						"downloader", dlName,
						"title", strings.TrimSpace(title),
						"hash", postCheck.MatchedHash,
						"existing_save_path", postCheck.Existing.SavePath,
						"existing_tags", strings.Join(postCheck.Existing.Tags, ","),
						"expected_save_path", opts.SavePath,
						"reason", postCheck.Ownership.Reason,
					)
				}
				return false, msg, map[string]any{
					"downloader":    dlName,
					"hash":          postCheck.MatchedHash,
					"foreign_owned": true,
					"reason":        postCheck.Ownership.Reason,
				}, fmt.Errorf("%w: %s", downloader.ErrTorrentOwnedByForeignInstance, postCheck.Ownership.Reason)
			}
		}
		if resHash != "" {
			if len(opts.Tags) > 0 {
				_ = drv.SetTorrentTags(ctx, []string{resHash}, opts.Tags, true)
			}
			// 已有种子重新下单时移除旧「已整理」标签，使自动整理巡检可重新接管入库
			_ = downloader.RemoveTorrentTags(ctx, drv, []string{resHash}, []string{downloader.TransferredTag})
		}
	}

	// 6. 写入 downloadhistory 表、广播 EventDownloadAdded 并记录 ScopeDownload 结构化日志
	if resHash != "" {
		resLockKey := strings.ToLower(strings.TrimSpace(dlName)) + "\x00" + strings.ToLower(resHash)
		if _, alreadyLocked := lockedDownloadKeys[resLockKey]; !alreadyLocked {
			if unlockDownloadAdd != nil {
				unlockDownloadAdd()
			}
			unlockDownloadAdd, lockedDownloadKeys = sharedDownloadAddLocker.LockAll(dlName, resHash)
		}
	}
	torrentName := strings.TrimSpace(title)
	if torrentName == "" {
		torrentName = resName
	}
	if mediaTitle == "" {
		mediaTitle = torrentName
	}
	torrentSite := strings.TrimSpace(siteNameHint)
	if torrentSite == "" && siteRow != nil {
		torrentSite = siteRow.Name
	}
	histSavePath := opts.SavePath
	if histSavePath == "" {
		histSavePath = "/"
	}
	skipHistInsert := false
	if a.deps.DB != nil {
		histCheckHashes := make([]string, 0, 1+len(preHashCandidates))
		if resHash != "" {
			histCheckHashes = append(histCheckHashes, resHash)
		}
		histCheckHashes = append(histCheckHashes, preHashCandidates...)
		skipHistInsert = hasExistingDownloadHistoryLocked(ctx, a.deps.DB, dlName, resAlreadyExists, histCheckHashes...)
		if !skipHistInsert {
			_, _ = a.deps.DB.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
				Path:               histSavePath,
				Type:               mediaType,
				Title:              mediaTitle,
				Year:               mediaYear,
				TMDBID:             tmdbID,
				Seasons:            seasons,
				Episodes:           episodes,
				Image:              backdropURL,
				Poster:             posterURL,
				Downloader:         dlName,
				DownloadHash:       resHash,
				TorrentName:        torrentName,
				TorrentDescription: strings.TrimSpace(description),
				TorrentSite:        torrentSite,
				Username:           strings.TrimSpace(username),
				Channel:            "MCP",
			})
		}
	}
	if a.deps.Bus != nil && !resAlreadyExists && !skipHistInsert {
		titleYear := mediaTitle
		if mediaYear != "" && !strings.Contains(titleYear, mediaYear) {
			titleYear = fmt.Sprintf("%s (%s)", mediaTitle, mediaYear)
		}
		dlPayload := map[string]any{
			"title_year":        titleYear,
			"type":              mediaType,
			"category":          mediaCat,
			"season_fmt":        seasons,
			"season_episode":    strings.TrimSpace(seasons + episodes),
			"download_episodes": episodes,
			"site_name":         torrentSite,
			"original_name":     torrentName,
			"torrent_title":     torrentName,
			"page_url":          strings.TrimSpace(pageURL),
			"description":       indexer.CleanTorrentDescriptionForDisplay(description, torrentName, mediaTitle),
			"image":             backdropURL,
			"username":          strings.TrimSpace(username),
			"channel":           "MCP",
		}
		if tmdbID > 0 {
			dlPayload["tmdbid"] = tmdbID
		}
		a.deps.Bus.Publish(ctx, domain.EventDownloadAdded, dlPayload)
	}
	if a.deps.Logs != nil {
		a.deps.Logs.Logger(domain.ScopeDownload).InfoContext(ctx, fmt.Sprintf("MCP 已推送下载任务至 %s", dlName),
			"channel", "MCP",
			"downloader", dlName,
			"site", torrentSite,
			"title", torrentName,
			"hash", resHash,
			"save_path", opts.SavePath,
			"category", opts.Category,
			"tags", strings.Join(opts.Tags, ","),
			"username", strings.TrimSpace(username),
			"span_ms", time.Since(startAt).Milliseconds(),
		)
	}
	return true, "已添加下载任务", res, nil
}

func (a *mcpDownloadAdapter) History(ctx context.Context, page, count int) ([]mcp.DownloadHistoryItem, error) {
	rows, err := a.deps.DB.ListDownloadHistory(ctx, page, count)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.DownloadHistoryItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, mcp.DownloadHistoryItem{
			ID: r.ID, Title: r.Title, Type: r.Type, Year: r.Year,
			Downloader: r.Downloader, DownloadHash: r.DownloadHash, Date: r.Date,
		})
	}
	return out, nil
}

type mcpTransferAdapter struct{ deps Dependencies }

func (a *mcpTransferAdapter) Preview(ctx context.Context, args map[string]any) (bool, string, any, error) {
	// BUG-073：统一支持 Schema 声明的 title/subtitle/custom_words/media_source/media_id/type（同时向后兼容 path）
	title, _ := args["title"].(string)
	title = strings.TrimSpace(title)
	if title == "" {
		pathStr, _ := args["path"].(string)
		title = strings.TrimSpace(pathStr)
	}
	if title == "" {
		return false, "缺少必填参数 title", nil, errors.New("缺少必填参数 title")
	}
	subtitle, _ := args["subtitle"].(string)
	subtitle = strings.TrimSpace(subtitle)
	customWordsRaw, _ := args["custom_words"].(string)
	mediaSource, _ := args["media_source"].(string)
	mediaSource = strings.ToLower(strings.TrimSpace(mediaSource))
	mediaID, _ := args["media_id"].(string)
	mediaID = strings.TrimSpace(mediaID)
	rawType, _ := args["type"].(string)
	explicitType := domain.NormalizeMediaType(rawType)

	var dirChain []string
	baseInput := title
	looksLikePath := metainfo.LooksLikeFilePath(title)
	if looksLikePath {
		dirChain = extractDirChain(title)
		if strings.Contains(title, "/") {
			baseInput = filepath.Base(title)
		}
	}
	isFile := metainfo.ExtractSafeMediaExt(title) != "" || looksLikePath

	var (
		parsed *domain.ParsedMedia
		media  *domain.MediaInfo
	)

	// 若提供了临时 custom_words，使用临时词法引擎叠加自定义识别词解析
	if strings.TrimSpace(customWordsRaw) != "" {
		opts := LoadNeoLexOptions(ctx, a.deps.DB)
		for _, ln := range strings.Split(customWordsRaw, "\n") {
			noCR := strings.TrimRight(ln, "\r\n")
			if strings.TrimSpace(noCR) == "" {
				continue
			}
			if strings.Contains(noCR, "=>") {
				opts.CustomIdentifiers = append(opts.CustomIdentifiers, strings.TrimLeft(noCR, " \t"))
			} else {
				opts.CustomIdentifiers = append(opts.CustomIdentifiers, strings.TrimSpace(noCR))
			}
		}
		tmpEngine := metainfo.NewEngine(opts)
		parsed, _ = tmpEngine.Parse(ctx, baseInput, subtitle, dirChain, isFile)
	}

	// 按 media_source + media_id 精准获取媒体元数据
	if mediaID != "" && a.deps.Metadata != nil {
		sq := metadata.ScrapeQuery{
			MediaType:     explicitType,
			RecognizeMode: true,
		}
		switch mediaSource {
		case "", "themoviedb", "tmdb":
			if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
				sq.TMDBID = n
			}
		case "douban":
			sq.DoubanID = mediaID
		case "bangumi":
			if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
				sq.BangumiID = n
			}
		}
		if sq.TMDBID > 0 || sq.DoubanID != "" || sq.BangumiID > 0 {
			qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			if res, err := a.deps.Metadata.Scrape(qCtx, sq); err == nil && res != nil && res.Media != nil {
				media = res.Media
			}
			cancel()
		}
	}

	if parsed == nil || (media == nil && mediaID == "") {
		if a.deps.MediaChain != nil {
			qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			p, m, _ := a.deps.MediaChain.Recognize(qCtx, baseInput, subtitle, dirChain, isFile)
			cancel()
			if parsed == nil {
				parsed = p
			}
			if media == nil {
				media = m
			}
		} else if parsed == nil && a.deps.Recognizer != nil {
			parsed, _ = a.deps.Recognizer.Parse(ctx, baseInput, subtitle, dirChain, isFile)
		}
	}
	if parsed == nil {
		// 兜底使用内置默认词法解析器，确保无外部依赖时依然能正确解析标题
		parsed, _ = metainfo.NewEngine(metainfo.ParseOptions{}).Parse(ctx, baseInput, subtitle, dirChain, isFile)
	}

	mType := domain.MediaTypeUnknown
	if parsed != nil {
		mType = parsed.Type
	}
	if media != nil && media.Type != "" && media.Type != domain.MediaTypeUnknown {
		mType = media.Type
	}
	if explicitType != domain.MediaTypeUnknown {
		mType = explicitType
	}
	if mType == "" || mType == domain.MediaTypeUnknown {
		mType = domain.MediaTypeMovie
	}

	if media == nil {
		tName := title
		year := ""
		if parsed != nil {
			if strings.TrimSpace(parsed.Title) != "" {
				tName = parsed.Title
			}
			year = parsed.Year
		}
		media = &domain.MediaInfo{
			Title: tName,
			Year:  year,
			Type:  mType,
		}
	} else if explicitType != domain.MediaTypeUnknown {
		cp := *media
		cp.Type = explicitType
		media = &cp
	}
	if media.Category == "" && a.deps.CategoryMatcher != nil {
		media.Category = strings.TrimSpace(a.deps.CategoryMatcher.MatchMediaInfo(media))
	}
	var remapInvoker domain.EpisodeRemapHookInvoker
	if a.deps.PluginManager != nil {
		remapInvoker = a.deps.PluginManager
	} else if inv, ok := a.deps.PluginHost.(domain.EpisodeRemapHookInvoker); ok {
		remapInvoker = inv
	} else if a.deps.TransferChain != nil {
		remapInvoker = a.deps.TransferChain.EpisodeRemapHook()
	}
	if remapInvoker != nil && parsed != nil {
		parsed, _ = chain.ApplyTransferEpisodeRemap(ctx, remapInvoker, title, "", parsed, media, 0, nil, strings.TrimSpace(parsed.EpisodeGroup))
	}

	ext := metainfo.ExtractSafeMediaExt(title)
	if ext == "" {
		ext = ".mkv"
	}
	fmtKey := "MOVIE_RENAME_FORMAT"
	tpl := metainfo.MovieLibraryFormat
	if mType == domain.MediaTypeTV {
		fmtKey = "TV_RENAME_FORMAT"
		tpl = metainfo.TVLibraryFormat
	}
	if a.deps.DB != nil {
		for _, dbKey := range []string{"Env:" + fmtKey, fmtKey} {
			if v, ok, _ := a.deps.DB.GetConfig(ctx, dbKey); ok {
				if str, isStr := v.(string); isStr && strings.TrimSpace(str) != "" {
					tpl = strings.TrimSpace(str)
					break
				}
			}
		}
	}
	if a.deps.Config != nil && (tpl == metainfo.MovieLibraryFormat || tpl == metainfo.TVLibraryFormat) {
		if v := strings.TrimSpace(a.deps.Config.GetString(ctx, fmtKey, "")); v != "" {
			tpl = v
		}
	}
	ctxMap := metainfo.BuildRenameContext(parsed, media, ext)
	rendered, rerr := metainfo.RenderRenamePath(tpl, ctxMap, "")
	if rerr != nil {
		return false, rerr.Error(), nil, rerr
	}
	if a.deps.PluginManager != nil {
		rendered = metainfo.ApplyTransferRenameHook(ctx, a.deps.PluginManager, tpl, ctxMap, media, rendered, "", metainfo.RenameContextOptions{
			DryRun: true,
			Stage:  "preview",
		})
	} else if inv, ok := a.deps.PluginHost.(domain.TransferRenameHookInvoker); ok {
		rendered = metainfo.ApplyTransferRenameHook(ctx, inv, tpl, ctxMap, media, rendered, "", metainfo.RenameContextOptions{
			DryRun: true,
			Stage:  "preview",
		})
	}
	rendered = filepath.ToSlash(rendered)
	variant := ""
	if parsed != nil {
		variant = string(parsed.ContentVariant)
	}
	return true, "ok", map[string]any{
		"title":           title,
		"path":            rendered,
		"dir":             filepath.ToSlash(filepath.Dir(rendered)),
		"filename":        filepath.Base(rendered),
		"type":            string(mType),
		"category":        strings.TrimSpace(media.Category),
		"content_variant": variant,
		"parsed":          parsed,
		"media":           media,
	}, nil
}

func (a *mcpTransferAdapter) History(ctx context.Context, title string, status *bool, page, count int) ([]mcp.TransferHistoryItem, error) {
	rows, _, err := a.deps.DB.ListTransferHistory(ctx, title, status, page, count)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.TransferHistoryItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, mcp.TransferHistoryItem{
			ID: r.ID, Src: r.Src, Dest: r.Dest, Mode: r.Mode, Type: r.Type,
			Title: r.Title, Status: r.Status, ErrMsg: r.ErrMsg, Date: r.Date,
		})
	}
	return out, nil
}

func (a *mcpTransferAdapter) Queue(_ context.Context) ([]mcp.TransferQueueJob, error) {
	if a.deps.TransferChain == nil {
		return []mcp.TransferQueueJob{}, nil
	}
	active := a.deps.TransferChain.ActiveTasks()
	if len(active) == 0 {
		return []mcp.TransferQueueJob{}, nil
	}
	type groupKey struct {
		title     string
		hasSeason bool
		season    int
	}
	jobs := make([]mcp.TransferQueueJob, 0, len(active))
	indexByKey := make(map[groupKey]int, len(active))
	for _, t := range active {
		title := strings.TrimSpace(t.Title)
		src := strings.TrimSpace(t.Src)
		if title == "" && src != "" {
			title = filepath.Base(src)
		}
		if title == "" {
			title = strings.TrimSpace(t.Key)
		}
		var seasonPtr *int
		var gk groupKey
		gk.title = title
		if t.SeasonNum > 0 {
			sn := t.SeasonNum
			seasonPtr = &sn
			gk.hasSeason = true
			gk.season = sn
		} else if sn, ok := parseMCPTransferSeasonNum(t.Seasons); ok {
			seasonPtr = &sn
			gk.hasSeason = true
			gk.season = sn
		}
		maskedSrc := maskSensitiveURLCredentials(src)
		taskName := filepath.Base(maskedSrc)
		if u, uerr := url.Parse(maskedSrc); uerr == nil && u.Scheme != "" && u.Path != "" {
			taskName = filepath.Base(u.Path)
		}
		if maskedSrc == "" || taskName == "." || taskName == "/" {
			taskName = title
		}
		task := mcp.TransferQueueTask{
			Name:       taskName,
			Path:       maskedSrc,
			Size:       t.TotalBytes,
			State:      strings.TrimSpace(t.State),
			Mode:       strings.TrimSpace(t.Mode),
			Progress:   t.Progress,
			StageLabel: strings.TrimSpace(t.StageLabel),
		}
		if idx, exists := indexByKey[gk]; exists {
			jobs[idx].Tasks = append(jobs[idx].Tasks, task)
		} else {
			indexByKey[gk] = len(jobs)
			jobs = append(jobs, mcp.TransferQueueJob{
				Title:  title,
				Season: seasonPtr,
				Tasks:  []mcp.TransferQueueTask{task},
			})
		}
	}
	return jobs, nil
}

func parseMCPTransferSeasonNum(raw string) (int, bool) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" {
		return 0, false
	}
	s = strings.TrimPrefix(s, "S")
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (a *mcpTransferAdapter) RunAsync(ctx context.Context) error {
	if a.deps.Scheduler != nil {
		return a.deps.Scheduler.TriggerAsync(scheduler.JobTransfer)
	}
	return nil
}

type mcpSiteAdapter struct{ deps Dependencies }

func (a *mcpSiteAdapter) List(ctx context.Context, activeOnly bool) ([]mcp.SiteSummary, error) {
	if a.deps.DB == nil {
		return []mcp.SiteSummary{}, nil
	}
	rows, err := a.deps.DB.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.SiteSummary, 0, len(rows))
	for _, r := range rows {
		if activeOnly && !r.IsActive {
			continue
		}
		out = append(out, mcp.SiteSummary{
			ID: r.ID, Name: r.Name, Domain: r.Domain,
			Pri: r.Pri, IsActive: r.IsActive, Public: r.Public != 0,
			RSSConfigured: r.RSS != "", CookieConfigured: r.Cookie != "",
		})
	}
	return out, nil
}

type mcpWorkflowAdapter struct{ deps Dependencies }

func (a *mcpWorkflowAdapter) List(ctx context.Context) ([]mcp.WorkflowSummary, error) {
	rows, err := a.deps.DB.ListWorkflows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.WorkflowSummary, 0, len(rows))
	for _, w := range rows {
		out = append(out, mcp.WorkflowSummary{
			ID: w.ID, Name: w.Name, Description: w.Description, TriggerType: w.TriggerType,
			Timer: w.Timer, EventType: w.EventType, State: w.State, RunCount: w.RunCount,
			Result: w.Result, CurrentAction: w.CurrentAction,
		})
	}
	return out, nil
}

func (a *mcpWorkflowAdapter) Get(ctx context.Context, id int64) (*mcp.WorkflowSummary, error) {
	w, err := a.deps.DB.GetWorkflowByID(ctx, id)
	if err != nil || w == nil {
		return nil, err
	}
	return &mcp.WorkflowSummary{
		ID: w.ID, Name: w.Name, Description: w.Description, TriggerType: w.TriggerType,
		Timer: w.Timer, EventType: w.EventType, State: w.State, RunCount: w.RunCount,
		Result: w.Result, CurrentAction: w.CurrentAction,
	}, nil
}

func (a *mcpWorkflowAdapter) Run(ctx context.Context, id int64, fromBegin bool) (bool, string, error) {
	if a.deps.WorkflowEngine == nil {
		return false, "工作流引擎未初始化", nil
	}
	row, err := a.deps.DB.GetWorkflowByID(ctx, id)
	if err != nil || row == nil {
		return false, "工作流不存在", nil
	}
	wf, err := decodeWorkflowFromRow(row)
	if err != nil {
		return false, err.Error(), err
	}
	res := a.deps.WorkflowEngine.Execute(ctx, wf, fromBegin, nil)
	return res.Success, res.ErrMsg, res.Err
}

type mcpLogAdapter struct{ logs *logging.Manager }

func (a *mcpLogAdapter) Query(_ context.Context, params domain.LogQueryParams) (*mcp.LogQueryResult, error) {
	if a.logs == nil {
		return &mcp.LogQueryResult{Items: []domain.LogRecord{}}, nil
	}
	res, err := a.logs.Query(params)
	if err != nil {
		return nil, err
	}
	return &mcp.LogQueryResult{
		HasMore: res.HasMore, Items: res.Items,
	}, nil
}

func decodeWorkflowFromRow(row *db.WorkflowRow) (*workflow.Workflow, error) {
	raw, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	var wf workflow.Workflow
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, err
	}
	return &wf, nil
}

// ==================== 9. Phase 2 配置加载辅助（NeoLex v2 / TSLM / StructuredFilterProfiles） ====================

// DefaultCategoryYAML 提供二级分类 category.yaml 的标准内置兜底模板。
const DefaultCategoryYAML = `movie:
  动画电影:
    genre_ids: '16'
  华语电影:
    original_language: 'zh,cn,bo,za'
  外语电影:

tv:
  国漫:
    genre_ids: '16'
    origin_country: 'CN,TW,HK'
  日番:
    genre_ids: '16'
    origin_country: 'JP'
  国产剧:
    origin_country: 'CN,TW,HK'
  欧美剧:
    origin_country: 'US,FR,GB,DE,ES,IT,NL,PT,RU,UK'
  日韩剧:
    origin_country: 'JP,KP,KR,TH,IN,SG'
  未分类:
`

// LoadNeoLexOptions 从数据库 systemconfig 读取 NeoLex v2 词表与变体/集数规则配置。
func LoadNeoLexOptions(ctx context.Context, database *db.DB) metainfo.ParseOptions {
	var opts metainfo.ParseOptions
	if database == nil {
		return opts
	}
	readStrings := func(key string, preserveReplaceTrailingSpace bool) []string {
		raw, ok, err := database.GetConfig(ctx, key)
		if err != nil || !ok || raw == nil {
			return nil
		}
		cleanLine := func(s string) (string, bool) {
			noCR := strings.TrimRight(s, "\r\n")
			trimmed := strings.TrimSpace(noCR)
			if trimmed == "" {
				return "", false
			}
			if preserveReplaceTrailingSpace && strings.Contains(noCR, "=>") {
				return strings.TrimLeft(noCR, " \t"), true
			}
			return trimmed, true
		}
		switch v := raw.(type) {
		case []string:
			out := make([]string, 0, len(v))
			for _, it := range v {
				if s, ok := cleanLine(it); ok {
					out = append(out, s)
				}
			}
			return out
		case []any:
			out := make([]string, 0, len(v))
			for _, it := range v {
				if s, ok := cleanLine(fmt.Sprint(it)); ok {
					out = append(out, s)
				}
			}
			return out
		case string:
			lines := strings.Split(v, "\n")
			out := make([]string, 0, len(lines))
			for _, ln := range lines {
				if s, ok := cleanLine(ln); ok {
					out = append(out, s)
				}
			}
			return out
		}
		return nil
	}
	opts.CustomIdentifiers = readStrings("CustomIdentifiers", true)
	opts.CustomReleaseGroups = readStrings("CustomReleaseGroups", false)
	opts.ContentVariantRules = readStrings("ContentVariantRules", false)
	opts.CustomizationMarkers = readStrings("Customization", false)
	if len(opts.CustomizationMarkers) == 0 {
		opts.CustomizationMarkers = readStrings("CustomizationMarkers", false)
	}
	if raw, ok, err := database.GetConfig(ctx, "EpisodeFormatRules"); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			var rules []metainfo.EpisodeFormatRule
			if json.Unmarshal(b, &rules) == nil {
				opts.EpisodeFormatRules = rules
			}
		}
	}
	if raw, ok, err := database.GetConfig(ctx, "WordsSyncSources"); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			var srcs []metainfo.WordsSyncSource
			if json.Unmarshal(b, &srcs) == nil {
				opts.WordsSyncSources = srcs
			}
		}
	}
	return opts
}

// LoadStructuredFilterProfiles 从数据库 systemconfig 加载全部三层过滤洗版规则组（兼容 JSON 字符串与局部损坏条目容错）。
func LoadStructuredFilterProfiles(ctx context.Context, database *db.DB) []domain.StructuredFilterProfile {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "StructuredFilterProfiles")
	if err != nil || !ok || raw == nil {
		return nil
	}
	var b []byte
	if s, isStr := raw.(string); isStr {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		b = []byte(s)
	} else {
		b, err = json.Marshal(raw)
		if err != nil {
			return nil
		}
	}
	var profiles []domain.StructuredFilterProfile
	if err := json.Unmarshal(b, &profiles); err == nil {
		return profiles
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(b, &rawItems); err != nil {
		return nil
	}
	for _, item := range rawItems {
		var p domain.StructuredFilterProfile
		if json.Unmarshal(item, &p) == nil && strings.TrimSpace(p.Name) != "" {
			profiles = append(profiles, p)
		}
	}
	return profiles
}

// LoadCustomFilterRules 从数据库 systemconfig 加载全部可复用自定义原子规则（兼容 JSON 字符串与局部损坏条目容错）。
func LoadCustomFilterRules(ctx context.Context, database *db.DB) []domain.CustomFilterRule {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "CustomFilterRules")
	if err != nil || !ok || raw == nil {
		return nil
	}
	var b []byte
	if s, isStr := raw.(string); isStr {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		b = []byte(s)
	} else {
		b, err = json.Marshal(raw)
		if err != nil {
			return nil
		}
	}
	var rules []domain.CustomFilterRule
	if err := json.Unmarshal(b, &rules); err == nil {
		return rules
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(b, &rawItems); err != nil {
		return nil
	}
	for _, item := range rawItems {
		var r domain.CustomFilterRule
		if json.Unmarshal(item, &r) == nil && (strings.TrimSpace(r.ID) != "" || strings.TrimSpace(r.Name) != "") {
			rules = append(rules, r)
		}
	}
	return rules
}

// LoadSceneFilterRuleGroups 从数据库 systemconfig 读取指定场景（Search/Subscribe/BestVersion）的有序过滤规则组名称列表。
func LoadSceneFilterRuleGroups(ctx context.Context, database *db.DB, configKey string) []string {
	if database == nil || strings.TrimSpace(configKey) == "" {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, configKey)
	if err != nil || !ok || raw == nil {
		return nil
	}
	var names []string
	switch v := raw.(type) {
	case []string:
		names = v
	case []any:
		for _, it := range v {
			if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
				names = append(names, strings.TrimSpace(s))
			}
		}
	case string:
		for _, s := range strings.Split(v, ",") {
			if t := strings.TrimSpace(s); t != "" {
				names = append(names, t)
			}
		}
	default:
		if b, merr := json.Marshal(raw); merr == nil {
			_ = json.Unmarshal(b, &names)
		}
	}
	return names
}

// SyncAllSceneFilterRuleGroups 将搜索、订阅与洗版三套全局有序规则组同步加载至过滤引擎。
func SyncAllSceneFilterRuleGroups(ctx context.Context, database *db.DB, eng *filter.Engine) {
	if database == nil || eng == nil {
		return
	}
	eng.SetSceneRuleGroups("search", LoadSceneFilterRuleGroups(ctx, database, "SearchFilterRuleGroups"))
	eng.SetSceneRuleGroups("subscribe", LoadSceneFilterRuleGroups(ctx, database, "SubscribeFilterRuleGroups"))
	eng.SetSceneRuleGroups("best_version", LoadSceneFilterRuleGroups(ctx, database, "BestVersionFilterRuleGroups"))
}

// LoadExtModelConfig 从数据库 systemconfig 读取外置 TSLM v1/v2 网关配置（默认 mode=off 零额外延迟）。
func LoadExtModelConfig(ctx context.Context, database *db.DB) extmodel.Config {
	cfg := extmodel.Config{
		Mode:                extmodel.ModeOff,
		ConfidenceThreshold: 0.85,
		Timeout:             3 * time.Second,
		BatchSize:           32,
	}
	if database == nil {
		return cfg
	}
	raw, ok, err := database.GetConfig(ctx, "ExtModelConfig")
	if err != nil || !ok || raw == nil {
		return cfg
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return cfg
	}
	if ep, ok := m["endpoint"].(string); ok {
		cfg.Endpoint = strings.TrimSpace(ep)
	}
	if tok, ok := m["bearer_token"].(string); ok && tok != "" {
		cfg.BearerToken = tok
	} else if tok, ok := m["token"].(string); ok && tok != "" {
		cfg.BearerToken = tok
	}
	if mode, ok := m["mode"].(string); ok && strings.TrimSpace(mode) != "" {
		cfg.Mode = extmodel.Mode(strings.TrimSpace(mode))
	}
	if th, ok := m["confidence_threshold"].(float64); ok && th > 0 && th <= 1 {
		cfg.ConfidenceThreshold = th
	}
	return cfg
}
