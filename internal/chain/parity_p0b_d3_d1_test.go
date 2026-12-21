package chain

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

type latestTestLocalExec struct{}

func (e *latestTestLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

type latestTestStrmWriter struct {
	store domain.StrmMetaStore
}

func (w *latestTestStrmWriter) WriteAtomicStrm(_ context.Context, strmPath string, rec *domain.StrmRecord) error {
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(strmPath, []byte("https://media.example.com/strm/"+rec.PickCode), 0o644)
}

func (w *latestTestStrmWriter) WriteAtomicStrmForce(ctx context.Context, strmPath string, rec *domain.StrmRecord, _ bool) error {
	return w.WriteAtomicStrm(ctx, strmPath, rec)
}

func (w *latestTestStrmWriter) SafeDeleteStrm(ctx context.Context, strmPath string) error {
	if err := os.Remove(strmPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if w.store != nil {
		_ = w.store.DeleteStrmByPath(ctx, strmPath)
	}
	return nil
}

// TestParityP0B_D1_01_OverwriteLatestLocalAndCloudSemantics 验证 D1-01：
// 1. overwrite_mode="latest" 面对源文件 mtime 早于目标旧文件的新片源不跳过；
// 2. 新文件落盘后按同季同集同变体安全删除旧版视频与严格同主干的 .srt/.nfo/-thumb.jpg；
// 3. 严格保护同目录其他集、同集其他内容变体（Pure）及共享目录资产（tvshow.nfo/season.nfo/poster.jpg）；
// 4. 云盘+STRM 链路同样不以 mtime 跳过，并在新 .strm 落盘后连带清理旧 .strm、旧伴生与关联旧云端 file_id。
func TestParityP0B_D1_01_OverwriteLatestLocalAndCloudSemantics(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	libRoot := filepath.Join(tmpDir, "library")
	dlRoot := filepath.Join(tmpDir, "downloads")
	seasonDir := filepath.Join(libRoot, "TV", "Signal Show (2026)", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 预置目标目录旧版 S01E01 正片及其严格同主干伴生
	oldE1 := filepath.Join(seasonDir, "Signal Show - S01E01 - 1080p WEB-DL.mkv")
	oldE1Sub := filepath.Join(seasonDir, "Signal Show - S01E01 - 1080p WEB-DL.zh-cn.srt")
	oldE1Nfo := filepath.Join(seasonDir, "Signal Show - S01E01 - 1080p WEB-DL.nfo")
	oldE1Thumb := filepath.Join(seasonDir, "Signal Show - S01E01 - 1080p WEB-DL-thumb.jpg")

	// 同目录其他集 S01E02、同集衍生变体 Pure、共享元数据（必须全部保护）
	otherE2 := filepath.Join(seasonDir, "Signal Show - S01E02 - 1080p WEB-DL.mkv")
	otherE2Nfo := filepath.Join(seasonDir, "Signal Show - S01E02 - 1080p WEB-DL.nfo")
	variantPure := filepath.Join(seasonDir, "Signal Show - S01E01 - Pure - 1080p.mkv")
	variantPureNfo := filepath.Join(seasonDir, "Signal Show - S01E01 - Pure - 1080p.nfo")
	tvshowNfo := filepath.Join(seasonDir, "tvshow.nfo")
	seasonNfo := filepath.Join(seasonDir, "season.nfo")
	posterJpg := filepath.Join(seasonDir, "poster.jpg")

	for _, f := range []string{
		oldE1, oldE1Sub, oldE1Nfo, oldE1Thumb,
		otherE2, otherE2Nfo, variantPure, variantPureNfo,
		tvshowNfo, seasonNfo, posterJpg,
	} {
		if err := os.WriteFile(f, []byte("existing-"+filepath.Base(f)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 2. 构造一个 mtime 故意比旧文件早 30 天的新版 2160p 源文件
	srcNew := filepath.Join(dlRoot, "Signal.Show.S01E01.2160p.BluRay.x265-GRP.mkv")
	if err := os.WriteFile(srcNew, []byte("new-4k-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	olderTime := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(srcNew, olderTime, olderTime); err != nil {
		t.Fatal(err)
	}

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: libRoot, StrmRoot: filepath.Join(tmpDir, "strm"), CloudRoot: "/media"},
		LocalExec: &latestTestLocalExec{},
	})

	s1, e1 := 1, 1
	relNew, err := domain.NewMediaRelPath("TV/Signal Show (2026)/Season 01/Signal Show - S01E01 - 2160p BluRay.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:    "local",
		SrcPath:       srcNew,
		DestStorage:   "local",
		Mode:          TransferModeLocalCopy,
		OverwriteMode: "latest",
		MediaRelPath:  relNew,
		Media:         &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Signal Show", Year: "2026", TMDBID: 771001},
		Parsed:        &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1},
		Season:        1,
		HasSeason:     true,
		Episodes:      []int{1},
	})
	if err != nil || !out.Status || out.Skipped {
		t.Fatalf("overwrite_mode=latest 不应因旧 mtime 跳过，实际 out=%+v err=%v", out, err)
	}

	// 断言新版落盘成功
	newDest := filepath.Join(seasonDir, "Signal Show - S01E01 - 2160p BluRay.mkv")
	if _, err := os.Stat(newDest); err != nil {
		t.Fatalf("新版 2160p 视频应已落盘: %v", err)
	}
	// 断言旧同集正片视频及严格同主干 .srt/.nfo/-thumb.jpg 全部删除
	for _, removed := range []string{oldE1, oldE1Sub, oldE1Nfo, oldE1Thumb} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("latest 模式应已清理旧文件(%s)，实际 err=%v", removed, err)
		}
	}
	// 断言其他集、Pure 变体与共享刮削文件全部完好保留
	for _, kept := range []string{otherE2, otherE2Nfo, variantPure, variantPureNfo, tvshowNfo, seasonNfo, posterJpg} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("受保护文件(%s)被误删: %v", kept, err)
		}
	}

	// 3. 验证同路径覆盖时，旧 mtime 源文件在 overwrite_mode="latest" 下同样不跳过
	if err := os.WriteFile(srcNew, []byte("newer-reencode-with-old-mtime"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcNew, olderTime, olderTime); err != nil {
		t.Fatal(err)
	}
	outSame, err := tc.Execute(ctx, TransferTask{
		SrcStorage:    "local",
		SrcPath:       srcNew,
		DestStorage:   "local",
		Mode:          TransferModeLocalCopy,
		OverwriteMode: "latest",
		MediaRelPath:  relNew,
		Media:         &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Signal Show", Year: "2026", TMDBID: 771001},
		Parsed:        &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1},
		Season:        1,
		HasSeason:     true,
		Episodes:      []int{1},
	})
	if err != nil || outSame.Skipped {
		t.Fatalf("同路径 latest 模式也不应因旧 mtime 跳过，实际 out=%+v err=%v", outSame, err)
	}
	gotContent, _ := os.ReadFile(newDest)
	if string(gotContent) != "newer-reencode-with-old-mtime" {
		t.Fatalf("同路径 latest 覆写内容未更新，got=%q", string(gotContent))
	}

	// 4. 云盘 + STRM 链路验证：旧 mtime 不跳过，且新 .strm 落盘后清理同季同集同变体旧 .strm、旧伴生与关联旧云端 file_id
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "latest_cloud.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	strmStore := database
	strmRoot := filepath.Join(tmpDir, "strm_cloud")
	strmSeasonDir := filepath.Join(strmRoot, "TV", "Signal Show (2026)", "Season 01")
	if err := os.MkdirAll(strmSeasonDir, 0o755); err != nil {
		t.Fatal(err)
	}

	oldCloudPath := "/media/TV/Signal Show (2026)/Season 01/Signal Show - S01E01 - 1080p WEB-DL.mkv"
	oldStrmPath := filepath.Join(strmSeasonDir, "Signal Show - S01E01 - 1080p WEB-DL.strm")
	oldStrmNfo := filepath.Join(strmSeasonDir, "Signal Show - S01E01 - 1080p WEB-DL.nfo")
	oldStrmThumb := filepath.Join(strmSeasonDir, "Signal Show - S01E01 - 1080p WEB-DL-thumb.jpg")
	otherStrmE2 := filepath.Join(strmSeasonDir, "Signal Show - S01E02 - 1080p WEB-DL.strm")
	for _, f := range []string{oldStrmPath, oldStrmNfo, oldStrmThumb, otherStrmE2} {
		if err := os.WriteFile(f, []byte("strm-old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := strmStore.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     oldStrmPath,
		MediaRelPath: "TV/Signal Show (2026)/Season 01/Signal Show - S01E01 - 1080p WEB-DL.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid_old_1080p",
		PickCode:     "pc_old_1080p",
		CloudPath:    oldCloudPath,
	}); err != nil {
		t.Fatal(err)
	}

	cloudStub := &overwriteCloudExecStub{
		// 模拟云端已存在同名且 ModifyTime 比源文件晚 1 小时，验证 latest 绝不跳过
		statResult: &CloudFileStat{
			RemoteFileID: "fid_same_older_dest",
			Size:         999999,
			ModifyTime:   time.Now().Add(time.Hour).Unix(),
		},
	}
	tcCloud := NewTransferChain(TransferChainDeps{
		Projector:  domain.PathProjector{LocalRoot: libRoot, StrmRoot: strmRoot, CloudRoot: "/media"},
		CloudExec:  cloudStub,
		StrmStore:  strmStore,
		StrmWriter: &latestTestStrmWriter{store: strmStore},
	})

	outCloud, err := tcCloud.Execute(ctx, TransferTask{
		SrcStorage:    "local",
		SrcPath:       srcNew,
		DestStorage:   "u115",
		StorageSlug:   "u115",
		Mode:          TransferModeLocalUpload115,
		OverwriteMode: "latest",
		MediaRelPath:  relNew,
		Media:         &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Signal Show", Year: "2026", TMDBID: 771001},
		Parsed:        &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1},
		Season:        1,
		HasSeason:     true,
		Episodes:      []int{1},
	})
	if err != nil || !outCloud.Status || outCloud.Skipped {
		t.Fatalf("云盘 latest 上传不应因旧 mtime 跳过，实际 out=%+v err=%v", outCloud, err)
	}
	for _, removed := range []string{oldStrmPath, oldStrmNfo, oldStrmThumb} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("云盘 latest 应清理旧 .strm 及伴生(%s)，err=%v", removed, err)
		}
	}
	if _, err := os.Stat(otherStrmE2); err != nil {
		t.Fatalf("云盘 latest 不得误删其他集 .strm: %v", err)
	}
	foundOldCloudDel := false
	for _, id := range cloudStub.deletedIDs {
		if id == "fid_old_1080p" {
			foundOldCloudDel = true
			break
		}
	}
	if !foundOldCloudDel {
		t.Fatalf("云盘 latest 应联动清理旧版本云端 file_id=fid_old_1080p，实际 deleted=%v", cloudStub.deletedIDs)
	}
}
