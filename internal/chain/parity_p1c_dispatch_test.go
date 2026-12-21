package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type parityD403StubDriver struct {
	partialWantedStubDriver
	tagsByHash map[string][]string
}

func (d *parityD403StubDriver) ListTorrents(_ context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	items := make([]downloader.TorrentItem, 0, len(d.existingItems))
	for _, it := range d.existingItems {
		cp := it
		if tags, ok := d.tagsByHash[it.Hash]; ok {
			cp.Tags = append([]string(nil), tags...)
		}
		items = append(items, cp)
	}
	return items, nil
}

func (d *parityD403StubDriver) SetTorrentTags(_ context.Context, hashes []string, tags []string, appendMode bool) error {
	if d.tagsByHash == nil {
		d.tagsByHash = make(map[string][]string)
	}
	for _, h := range hashes {
		if appendMode {
			d.tagsByHash[h] = downloader.NormalizeTags(append(d.tagsByHash[h], tags...))
		} else {
			d.tagsByHash[h] = downloader.NormalizeTags(tags)
		}
	}
	return nil
}

func TestParityP1C_D403_ExistingSeasonPackAppendMissingAndRemoveTag(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "p1c_d403.db"),
	})
	if err != nil {
		t.Fatalf("Open db failed: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}
	_ = database.SetConfig(ctx, "SUBSCRIBE_SKIP_EXISTING_EPISODES", true)

	packName := "Example.Series.S01.1080p.WEB-DL"
	torrentBytes := buildTestMultiFileTorrent(packName, []struct {
		pathParts []string
		length    int64
	}{
		{[]string{"Example.Series.S01E01.mkv"}, 400 * 1024 * 1024},
		{[]string{"Example.Series.S01E02.mkv"}, 400 * 1024 * 1024},
		{[]string{"Example.Series.S01E03.mkv"}, 400 * 1024 * 1024},
		{[]string{"Example.Series.S01E04.mkv"}, 400 * 1024 * 1024},
	})
	torHash, err := downloader.ExtractInfoHash(torrentBytes, "")
	if err != nil || torHash == "" {
		t.Fatalf("failed to extract test torrent hash: err=%v", err)
	}

	torrentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(torrentBytes)
	}))
	defer torrentSrv.Close()

	// 模拟历史：E01-E02 已成功整理入库并贴了「已整理」标签；当前种子 E03-E04 处于未勾选（Wanted=false, Priority=0）
	_, err = database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, status, download_hash, type, title, seasons, episodes)
		VALUES (?, ?, 1, ?, '电视剧', 'Example Series', 'S01', 'E01-E02')`,
		"/downloads/Example.Series.S01E01.mkv", "/media/tv/Example Series/Season 1/S01E01.mkv", torHash)
	if err != nil {
		t.Fatalf("insert transferhistory failed: %v", err)
	}
	_, _ = database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/downloads",
		Type:         "电视剧",
		Title:        "Example Series",
		TMDBID:       90101,
		Seasons:      "S01",
		Episodes:     "E01-E02",
		Downloader:   "qb",
		DownloadHash: torHash,
		TorrentName:  packName,
	})

	dlFiles := []downloader.TorrentFile{
		{Index: 0, Name: packName + "/Example.Series.S01E01.mkv", Size: 400 * 1024 * 1024, Priority: 1, Wanted: true},
		{Index: 1, Name: packName + "/Example.Series.S01E02.mkv", Size: 400 * 1024 * 1024, Priority: 1, Wanted: true},
		{Index: 2, Name: packName + "/Example.Series.S01E03.mkv", Size: 400 * 1024 * 1024, Priority: 0, Wanted: false},
		{Index: 3, Name: packName + "/Example.Series.S01E04.mkv", Size: 400 * 1024 * 1024, Priority: 0, Wanted: false},
	}

	drv := &parityD403StubDriver{
		partialWantedStubDriver: partialWantedStubDriver{
			returnedHash:   torHash,
			existingItems:  []downloader.TorrentItem{{Hash: torHash, Name: packName}},
			filesByAttempt: [][]downloader.TorrentFile{dlFiles},
		},
		tagsByHash: map[string][]string{
			torHash: {"MOVIEPILOT", downloader.TransferredTag},
		},
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)

	adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())
	sub := &SubscribeRecord{ID: 77, Name: "Example Series", Type: domain.MediaTypeTV, Season: 1, TMDBID: 90101}
	var dispatchedEps []int
	dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
		CompletedSet:       map[int]bool{1: true, 2: true},
		MissingSet:         map[int]bool{3: true, 4: true},
		DispatchedEpisodes: &dispatchedEps,
	})

	gotHash, err := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{
		Title:     packName,
		Enclosure: torrentSrv.URL + "/pack.torrent",
		SiteName:  "example-site",
	}, "")
	if err != nil {
		t.Fatalf("已有整季包补下缺集不应被拦截或返回 ErrTorrentAlreadyInDownloader，实际 err=%v", err)
	}
	if gotHash != torHash {
		t.Fatalf("期望 hash=%s，实际=%s", torHash, gotHash)
	}

	// 1. 仅追加开启 E03/E04（Index 2,3），绝不关闭已选 E01/E02（unwanted 必须为空）
	if len(drv.wantedCalls) != 1 {
		t.Fatalf("期望调用 1 次 SetWantedFiles，实际 %d", len(drv.wantedCalls))
	}
	if !slices.Equal(drv.wantedCalls[0].wanted, []int{2, 3}) || len(drv.wantedCalls[0].unwanted) != 0 {
		t.Fatalf("纯追加选集参数异常: wanted=%v unwanted=%v", drv.wantedCalls[0].wanted, drv.wantedCalls[0].unwanted)
	}

	// 2. 必须移除旧「已整理」标签并保留原有标签
	if downloader.HasTransferredTag(drv.tagsByHash[torHash]) {
		t.Fatalf("补集后必须移除旧「已整理」标签，实际 tags=%v", drv.tagsByHash[torHash])
	}
	if !slices.Contains(drv.tagsByHash[torHash], "MOVIEPILOT") {
		t.Fatalf("移除「已整理」标签时不得丢失 MOVIEPILOT 标签，实际 tags=%v", drv.tagsByHash[torHash])
	}

	// 3. 必须恢复/启动种子下载
	if len(drv.startedHashes) != 1 || drv.startedHashes[0] != torHash {
		t.Fatalf("追加选集后必须启动种子，实际 started=%v", drv.startedHashes)
	}
	if !slices.Equal(dispatchedEps, []int{3, 4}) {
		t.Fatalf("DispatchedEpisodes 应回填 [3 4]，实际=%v", dispatchedEps)
	}
}
