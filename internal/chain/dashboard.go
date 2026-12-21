package chain

import (
	"context"
	"time"
)

// DashboardSnapshot 对应前端 Bento 仪表盘全量实时指标聚合。
type DashboardSnapshot struct {
	GeneratedAt        time.Time             `json:"generated_at"`
	Storage            StorageMetric         `json:"storage"`
	MediaLibrary       MediaLibraryMetric    `json:"media_library"`
	Download           DownloadMetric        `json:"download"`
	PendingApprovals   PendingApprovalMetric `json:"pending_approvals"`
	RecentTransfers    []RecentTransferItem  `json:"recent_transfers"`
	ActiveSubscribes   int                   `json:"active_subscribes"`
	SiteCircuitOpenCnt int                   `json:"site_circuit_open_count"`
}

type StorageMetric struct {
	TotalBytes int64 `json:"total_bytes"`
	UsedBytes  int64 `json:"used_bytes"`
	FreeBytes  int64 `json:"free_bytes"`
}

type MediaLibraryMetric struct {
	MovieCount   int64 `json:"movie_count"`
	TVCount      int64 `json:"tv_count"`
	EpisodeCount int64 `json:"episode_count"`
	UserCount    int64 `json:"user_count"`
}

type DownloadMetric struct {
	ActiveCount     int   `json:"active_count"`
	DownloadSpeedBS int64 `json:"download_speed_bps"`
	UploadSpeedBS   int64 `json:"upload_speed_bps"`
}

type PendingApprovalMetric struct {
	SubscribeApproval int `json:"subscribe_approval"`
}

type RecentTransferItem struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	SeasonEpisode string `json:"season_episode,omitempty"`
	DestStorage   string `json:"dest_storage"`
	Status        bool   `json:"status"`
	Date          string `json:"date"`
}

// DashboardDataSource 抽象仪表盘各维度的只读聚合接口（由 L4 注入各模块提供器）。
type DashboardDataSource interface {
	GetStorageMetric(ctx context.Context) StorageMetric
	GetMediaLibraryMetric(ctx context.Context) MediaLibraryMetric
	GetDownloadMetric(ctx context.Context) DownloadMetric
	GetPendingApprovals(ctx context.Context) PendingApprovalMetric
	ListRecentTransfers(ctx context.Context, limit int) []RecentTransferItem
	CountActiveSubscribes(ctx context.Context) int
	CountOpenSiteCircuits(ctx context.Context) int
}

// DashboardChain 聚合全站仪表盘实时数据。
type DashboardChain struct {
	source DashboardDataSource
}

// NewDashboardChain 创建仪表盘编排链。
func NewDashboardChain(source DashboardDataSource) *DashboardChain {
	return &DashboardChain{source: source}
}

// Snapshot 生成实时仪表盘快照。
func (c *DashboardChain) Snapshot(ctx context.Context) DashboardSnapshot {
	snap := DashboardSnapshot{GeneratedAt: time.Now().UTC()}
	if c.source == nil {
		return snap
	}
	snap.Storage = c.source.GetStorageMetric(ctx)
	snap.MediaLibrary = c.source.GetMediaLibraryMetric(ctx)
	snap.Download = c.source.GetDownloadMetric(ctx)
	snap.PendingApprovals = c.source.GetPendingApprovals(ctx)
	snap.RecentTransfers = c.source.ListRecentTransfers(ctx, 10)
	snap.ActiveSubscribes = c.source.CountActiveSubscribes(ctx)
	snap.SiteCircuitOpenCnt = c.source.CountOpenSiteCircuits(ctx)
	return snap
}
