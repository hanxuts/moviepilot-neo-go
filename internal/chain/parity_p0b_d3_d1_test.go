package chain

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

// TestParityP0B_D3_01_DispatchDownloadWritesSubscribeIDAndVersionRuleID 验证 D3-01：
// 1. DispatchDownload 写入 downloadhistory 时准确持久化 SubscribeID（非 nil）与 VersionRuleID；
// 2. 重复推送命中已有种子（AlreadyExists）且旧记录缺 SubscribeID 时原地安全补填。
func TestParityP0B_D3_01_DispatchDownloadWritesSubscribeIDAndVersionRuleID(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "parity_d3_01.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	stubDrv := &partialWantedStubDriver{
		returnedHash: "ABCDEF1234567890ABCDEF1234567890ABCDEF12",
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, stubDrv)

	disp := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database)

	sub := &SubscribeRecord{
		ID:       42,
		Name:     "Star Voyage",
		Year:     "2026",
		Type:     domain.MediaTypeTV,
		TMDBID:   808042,
		Season:   2,
		Username: "tester",
	}
	tor := domain.TorrentInfo{
		Title:     "Star.Voyage.S02E05.2160p.WEB-DL.H265-GRP",
		Enclosure: "magnet:?xt=urn:btih:abcdef1234567890abcdef1234567890abcdef12",
		SiteName:  "MockTracker",
	}

	dlHash, err := disp.DispatchDownload(ctx, sub, tor, "v-4k")
	if err != nil {
		t.Fatalf("DispatchDownload 失败: %v", err)
	}
	if !strings.EqualFold(dlHash, stubDrv.returnedHash) {
		t.Fatalf("返回 hash 不符: got=%s want=%s", dlHash, stubDrv.returnedHash)
	}

	histMap, err := database.GetDownloadHistoryByHashes(ctx, []string{dlHash})
	if err != nil {
		t.Fatalf("查询 downloadhistory 失败: %v", err)
	}
	row, ok := histMap[strings.ToLower(dlHash)]
	if !ok {
		t.Fatalf("downloadhistory 未写入 hash=%s", dlHash)
	}
	if row.SubscribeID == nil || *row.SubscribeID != 42 {
		t.Fatalf("downloadhistory.subscribe_id 应为 42，实际=%v", row.SubscribeID)
	}
	if row.VersionRuleID != "v-4k" {
		t.Fatalf("downloadhistory.version_rule_id 应为 v-4k，实际=%q", row.VersionRuleID)
	}

	// 场景 2：旧记录缺少 SubscribeID，再次推送命中 AlreadyExists 时应原地补填 SubscribeID 与 VersionRuleID
	oldHash := "1111222233334444555566667777888899990000"
	_, err = database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/downloads",
		Type:         string(domain.MediaTypeTV),
		Title:        "Star Voyage",
		TMDBID:       808042,
		Downloader:   "qb",
		DownloadHash: oldHash,
		TorrentName:  "Star.Voyage.S02E06.1080p.WEB-DL-GRP",
		SubscribeID:  nil,
	})
	if err != nil {
		t.Fatalf("预置旧 downloadhistory 失败: %v", err)
	}
	stubDrv.returnedHash = oldHash
	stubDrv.alreadyExists = true
	stubDrv.existingItems = []downloader.TorrentItem{
		{
			Hash:     oldHash,
			Name:     "Star.Voyage.S02E06.1080p.WEB-DL-GRP",
			SavePath: "/downloads",
			Tags:     []string{"MOVIEPILOT"},
		},
	}
	tor2 := domain.TorrentInfo{
		Title:     "Star.Voyage.S02E06.1080p.WEB-DL-GRP",
		Enclosure: "magnet:?xt=urn:btih:" + oldHash,
		SiteName:  "MockTracker",
	}
	_, derr := disp.DispatchDownload(ctx, sub, tor2, "v-1080p")
	if derr != ErrTorrentAlreadyInDownloader {
		t.Fatalf("期望返回 ErrTorrentAlreadyInDownloader，实际=%v", derr)
	}
	histMap2, err := database.GetDownloadHistoryByHashes(ctx, []string{oldHash})
	if err != nil {
		t.Fatalf("查询补填后的 downloadhistory 失败: %v", err)
	}
	row2 := histMap2[oldHash]
	if row2.SubscribeID == nil || *row2.SubscribeID != 42 || row2.VersionRuleID != "v-1080p" {
		t.Fatalf("AlreadyExists 场景应原地补填 SubscribeID=42 & VersionRuleID=v-1080p，实际 sub=%v ver=%q", row2.SubscribeID, row2.VersionRuleID)
	}
}
