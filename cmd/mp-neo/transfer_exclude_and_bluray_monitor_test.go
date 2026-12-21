package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

type spyRecognizeMetadataGW struct {
	seenQueries []string
	resolveFn   func(parsed *domain.ParsedMedia) *domain.MediaInfo
}

func (g *spyRecognizeMetadataGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *spyRecognizeMetadataGW) RecognizeMedia(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if parsed != nil {
		g.seenQueries = append(g.seenQueries, strings.TrimSpace(parsed.Title)+"|"+strings.TrimSpace(parsed.ENName)+"|"+strings.TrimSpace(parsed.Year))
	}
	if g.resolveFn != nil {
		return g.resolveFn(parsed), nil
	}
	return nil, nil
}
func (g *spyRecognizeMetadataGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *spyRecognizeMetadataGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g *spyRecognizeMetadataGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *spyRecognizeMetadataGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func setDirTreeMtime(t *testing.T, root string, ts time.Time) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Chtimes(p, ts, ts)
		return nil
	})
}

func TestBuildDirChainForFileAndUnderMonitorRoot_NeverLeaksMonitorRootName(t *testing.T) {
	bdStream := "/mnt/media/Download/Movie/Synthetic.Film.2022.Bluray.1080i.AVC.TrueHD5.1-GRP/BDMV/STREAM/00006.m2ts"
	monitorRoot := "/mnt/media/Download/Movie"

	// 1. buildDirChainForFile 对 /BDMV/ 路径必须保留真实作品父目录，绝不丢弃并用 Movie 替代
	dc := buildDirChainForFile(bdStream, monitorRoot)
	wantDC := []string{"Synthetic.Film.2022.Bluray.1080i.AVC.TrueHD5.1-GRP", "BDMV"}
	if !reflect.DeepEqual(dc, wantDC) {
		t.Fatalf("buildDirChainForFile(BDMV) = %v, want %v", dc, wantDC)
	}

	// 2. 多碟 BDMV 内部流路径：保留合集父目录放到更内侧供优先识别
	multiDiscStream := "/mnt/media/Download/Movie/Synthetic.Saga.2022.Bluray/Disc 1/BDMV/STREAM/00001.m2ts"
	dcMulti := buildDirChainForFile(multiDiscStream, monitorRoot)
	wantMulti := []string{"Disc 1", "Synthetic.Saga.2022.Bluray", "BDMV"}
	if !reflect.DeepEqual(dcMulti, wantMulti) {
		t.Fatalf("buildDirChainForFile(multi-disc BDMV) = %v, want %v", dcMulti, wantMulti)
	}

	// 3. VIDEO_TS 路径同样保留真实作品父目录
	dvdVOB := "/mnt/media/Download/Movie/Synthetic.Classic.2010.DVD/VIDEO_TS/VTS_01_1.VOB"
	dcDVD := buildDirChainForFile(dvdVOB, monitorRoot)
	wantDVD := []string{"Synthetic.Classic.2010.DVD", "VIDEO_TS"}
	if !reflect.DeepEqual(dcDVD, wantDVD) {
		t.Fatalf("buildDirChainForFile(VIDEO_TS) = %v, want %v", dcDVD, wantDVD)
	}

	// 4. buildDirChainUnderMonitorRoot 绝不把监控根目录名 "Movie" 放进 DirChain
	if got := buildDirChainUnderMonitorRoot("/mnt/media/Download/Movie/Synthetic.Film.2022.Bluray", monitorRoot); len(got) != 0 {
		t.Fatalf("顶层单碟原盘相对目录链应为空，避免泄漏 Movie，实际=%v", got)
	}
	if got := buildDirChainUnderMonitorRoot("/mnt/media/Download/Movie/Synthetic.Saga.2022.Bluray/Disc 1", monitorRoot); !reflect.DeepEqual(got, []string{"Synthetic.Saga.2022.Bluray"}) {
		t.Fatalf("多碟原盘相对目录链应仅含合集父目录，实际=%v", got)
	}
	if got := buildDirChainUnderMonitorRoot(dvdVOB, monitorRoot); !reflect.DeepEqual(got, []string{"Synthetic.Classic.2010.DVD", "VIDEO_TS"}) {
		t.Fatalf("DVD 相对目录链应不含 Movie，实际=%v", got)
	}
}

func TestDirectoryMonitor_ExcludeWordsAndNoiseFilter(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	tmp := t.TempDir()
	monitorRoot := filepath.Join(tmp, "Download", "Movie")
	libRoot := filepath.Join(tmp, "Library")
	if err := os.MkdirAll(monitorRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "movie-monitor",
			"storage":         "local",
			"download_path":   monitorRoot,
			"library_storage": "local",
			"library_path":    libRoot,
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.SetConfig(ctx, "TransferExcludeWords", []string{
		"CustomBlocked",
		"^BehindTheScenes$",
	}); err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().Add(-2 * time.Minute)
	writeStable := func(rel string) string {
		full := filepath.Join(monitorRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("video-content-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(full, oldTime, oldTime)
		return full
	}

	goodFile := writeStable("Synthetic.Film.2022.1080p.WEB-DL.mkv")
	_ = writeStable("Synthetic.Film.2022.CustomBlocked.mkv")
	_ = writeStable("BehindTheScenes/Interview.2022.mkv")
	_ = writeStable("Synthetic.Film.2022.Sample.mkv") // 内置 FilterFeatureVideoFiles 噪音
	_ = writeStable("NCOP/NCOP01.mkv")                // 内置 FilterFeatureVideoFiles 噪音

	metaGW := &spyRecognizeMetadataGW{
		resolveFn: func(parsed *domain.ParsedMedia) *domain.MediaInfo {
			return &domain.MediaInfo{
				Title:            "合成测试电影",
				Year:             "2022",
				Type:             domain.MediaTypeMovie,
				TMDBID:           990001,
				OriginalLanguage: "en",
			}
		},
	}
	mc := chain.NewMediaChain(app.APIServer.Deps().Recognizer, metaGW)
	mc.SetCategorizer(app.APIServer.Deps().CategoryMatcher.MatchMediaInfo)

	var out scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       mc,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: libRoot,
	}, nil, directoryMonitorOptions{
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out = o },
	}); err != nil {
		t.Fatalf("目录监控执行失败: %v", err)
	}

	hists, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(hists) != 1 {
		t.Fatalf("仅正片应入库（屏蔽词与内置噪音须全部跳过），实际 total=%d hists=%+v outcome=%+v", total, hists, out)
	}
	if filepath.Clean(hists[0].Src) != filepath.Clean(goodFile) {
		t.Fatalf("入库源文件应为 %s，实际=%s", goodFile, hists[0].Src)
	}
	if gotExcl, _ := out.Metrics["excluded"].(int); gotExcl != 4 {
		t.Fatalf("期望屏蔽/过滤计数为 4，实际=%v", out.Metrics["excluded"])
	}
}

func TestDirectoryMonitor_BDMVWholeDirStabilityMultiDiscAndVideoTS(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	tmp := t.TempDir()
	// 刻意将监控根目录命名为 "Movie"，回归验证绝不误识别为《电影43》
	monitorRoot := filepath.Join(tmp, "Download", "Movie")
	libRoot := filepath.Join(tmp, "Library")
	if err := os.MkdirAll(monitorRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":                    "movie-monitor",
			"storage":                 "local",
			"download_path":           monitorRoot,
			"library_storage":         "local",
			"library_path":            libRoot,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"library_type_folder":     false,
			"library_category_folder": true,
			"enabled":                 true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 单碟蓝光原盘（内含多个 m2ts 流碎片 + 未完成的 .!qB 临时文件）
	singleBD := filepath.Join(monitorRoot, "Synthetic.Film.2022.Bluray.1080i.AVC.TrueHD5.1-GRP")
	mainPayload := bytes.Repeat([]byte("SYNTH-BDMV-MAIN-"), 256)
	createMinimalBlurayDisc(t, singleBD, mainPayload)
	for i := 3; i <= 10; i++ {
		p := filepath.Join(singleBD, "BDMV", "STREAM", "0000"+string(rune('0'+i-3))+".m2ts")
		if _, err := os.Stat(p); os.IsNotExist(err) {
			_ = os.WriteFile(p, []byte("extra-stream-clip"), 0o644)
		}
	}
	incompleteMarker := filepath.Join(singleBD, "BDMV", "STREAM", "00009.m2ts.!qB")
	if err := os.WriteFile(incompleteMarker, []byte("downloading"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-3 * time.Minute)
	setDirTreeMtime(t, singleBD, oldTime)

	// 2. 双碟蓝光原盘合集
	multiPack := filepath.Join(monitorRoot, "Synthetic.Saga.2021.1080p.BluRay.AVC")
	disc1Bytes := bytes.Repeat([]byte("SAGA-D1-"), 128)
	disc2Bytes := bytes.Repeat([]byte("SAGA-D2-"), 128)
	createMinimalBlurayDisc(t, filepath.Join(multiPack, "Disc 1"), disc1Bytes)
	createMinimalBlurayDisc(t, filepath.Join(multiPack, "Disc 2"), disc2Bytes)
	setDirTreeMtime(t, multiPack, oldTime)

	// 3. DVD VIDEO_TS（含菜单 VTS_01_0.VOB 与主正片 VTS_01_1.VOB）
	dvdRoot := filepath.Join(monitorRoot, "Synthetic.Classic.2010.DVD")
	videoTS := filepath.Join(dvdRoot, "VIDEO_TS")
	if err := os.MkdirAll(videoTS, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(videoTS, "VIDEO_TS.VOB"), bytes.Repeat([]byte("M"), 64), 0o644)
	_ = os.WriteFile(filepath.Join(videoTS, "VTS_01_0.VOB"), bytes.Repeat([]byte("M"), 1024), 0o644)
	mainVOB := filepath.Join(videoTS, "VTS_01_1.VOB")
	_ = os.WriteFile(mainVOB, bytes.Repeat([]byte("V"), 4096), 0o644)
	setDirTreeMtime(t, dvdRoot, oldTime)

	metaGW := &spyRecognizeMetadataGW{
		resolveFn: func(parsed *domain.ParsedMedia) *domain.MediaInfo {
			en := strings.ToLower(strings.TrimSpace(parsed.ENName))
			title := strings.ToLower(strings.TrimSpace(parsed.Title))
			if en == "movie" || title == "movie" {
				t.Errorf("严禁把监控根目录名 Movie 作为识别关键词传给元数据网关！parsed=%+v", parsed)
			}
			switch {
			case strings.Contains(en, "saga") || strings.Contains(title, "saga"):
				return &domain.MediaInfo{Title: "合成史诗", Year: "2021", Type: domain.MediaTypeMovie, TMDBID: 990002, OriginalLanguage: "en"}
			case strings.Contains(en, "classic") || strings.Contains(title, "classic"):
				return &domain.MediaInfo{Title: "合成经典", Year: "2010", Type: domain.MediaTypeMovie, TMDBID: 990003, OriginalLanguage: "en"}
			default:
				return &domain.MediaInfo{Title: "合成电影", Year: "2022", Type: domain.MediaTypeMovie, TMDBID: 990001, OriginalLanguage: "en"}
			}
		},
	}
	mc := chain.NewMediaChain(app.APIServer.Deps().Recognizer, metaGW)
	mc.SetCategorizer(app.APIServer.Deps().CategoryMatcher.MatchMediaInfo)

	deps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       mc,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: libRoot,
	}

	// 第一轮：singleBD 内存在 .!qB 临时文件，应暂缓整盘；multiPack (2碟) 与 DVD 主正片 (1文件) 正常入库
	var out1 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out1 = o },
	}); err != nil {
		t.Fatalf("第一轮目录监控失败: %v", err)
	}
	if unst, _ := out1.Metrics["unstable"].(int); unst != 1 {
		t.Fatalf("含 .!qB 的单碟 BDMV 应整体暂缓（unstable=1），实际 outcome=%+v", out1)
	}
	hists1, total1, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if total1 != 3 {
		t.Fatalf("第一轮应入库双碟 BDMV (2) + DVD 主片 (1) 共 3 条，实际=%d (%+v)", total1, hists1)
	}
	var seenDisc1, seenDisc2, seenDVD bool
	for _, h := range hists1 {
		if strings.Contains(h.Dest, "-part") {
			t.Fatalf("严禁将原盘拆散产出 -partN 碎片: %+v", h)
		}
		if strings.HasSuffix(h.Dest, "/Disc 1") {
			seenDisc1 = true
			assertBlurayStructureAndStandardDirs(t, h.Dest, disc1Bytes)
		}
		if strings.HasSuffix(h.Dest, "/Disc 2") {
			seenDisc2 = true
			assertBlurayStructureAndStandardDirs(t, h.Dest, disc2Bytes)
		}
		if filepath.Clean(h.Src) == filepath.Clean(mainVOB) {
			seenDVD = true
		}
	}
	if !seenDisc1 || !seenDisc2 || !seenDVD {
		t.Fatalf("多碟 BDMV 或 DVD 主片结果缺失: disc1=%v disc2=%v dvd=%v hists=%+v", seenDisc1, seenDisc2, seenDVD, hists1)
	}

	// 移除 .!qB 后仍刚修改（模拟流刚写完未满 stableWindow）：继续整盘暂缓
	_ = os.Remove(incompleteMarker)
	recentStream := filepath.Join(singleBD, "BDMV", "STREAM", "00001.m2ts")
	nowTs := time.Now()
	_ = os.Chtimes(recentStream, nowTs, nowTs)

	var out2 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out2 = o },
	}); err != nil {
		t.Fatalf("第二轮目录监控失败: %v", err)
	}
	if out2.Changed {
		t.Fatalf("盘内 m2ts 仍在稳定窗口内时不应提前入库，实际 outcome=%+v", out2)
	}

	// 将整盘全部文件置回稳定窗口之前，触发单碟 BDMV 整盘入库
	setDirTreeMtime(t, singleBD, oldTime)
	var out3 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out3 = o },
	}); err != nil {
		t.Fatalf("第三轮目录监控失败: %v", err)
	}
	if !out3.Changed {
		t.Fatalf("稳定后单碟 BDMV 应整盘入库，实际 outcome=%+v", out3)
	}
	hists3, total3, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if total3 != 4 {
		t.Fatalf("单碟 BDMV 应仅新增 1 条整盘记录（总计 4 条，严禁拆出多条 m2ts），实际 total=%d", total3)
	}
	foundSingleDest := ""
	for _, h := range hists3 {
		if filepath.Clean(h.Src) == filepath.Clean(singleBD) {
			foundSingleDest = h.Dest
		}
		if strings.HasSuffix(strings.ToLower(h.Dest), ".m2ts") || strings.Contains(h.Dest, "-part") {
			t.Fatalf("目录监控严禁产出单个 .m2ts 或 -partN 碎片: %+v", h)
		}
	}
	if foundSingleDest == "" {
		t.Fatalf("未找到单碟 BDMV 整盘记录，hists=%+v", hists3)
	}
	assertBlurayStructureAndStandardDirs(t, foundSingleDest, mainPayload)

	// 第四轮：幂等 0 变更
	var out4 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out4 = o },
	}); err != nil {
		t.Fatalf("第四轮目录监控失败: %v", err)
	}
	if out4.Changed {
		t.Fatalf("已入库 BDMV 原盘二次扫描应保持幂等 0 变更，实际 outcome=%+v", out4)
	}
}

func TestDirectoryMonitor_SkipsWhenScanRootItselfIsBlurayDir(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	tmp := t.TempDir()
	bdScanRoot := filepath.Join(tmp, "Download", "Synthetic.Film.2022.Bluray")
	libRoot := filepath.Join(tmp, "Library")
	createMinimalBlurayDisc(t, bdScanRoot, bytes.Repeat([]byte("ROOT-BD-"), 64))
	setDirTreeMtime(t, bdScanRoot, time.Now().Add(-3*time.Minute))

	_ = app.DB.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "root-is-bdmv",
			"storage":         "local",
			"download_path":   bdScanRoot,
			"library_storage": "local",
			"library_path":    libRoot,
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
			"enabled":         true,
		},
	})

	var out scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: libRoot,
	}, nil, directoryMonitorOptions{
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out = o },
	}); err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if out.Changed {
		t.Fatalf("监控根本身为 BDMV 原盘时必须跳过防拆散，实际 outcome=%+v", out)
	}
	_, total, _ := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
	if total != 0 {
		t.Fatalf("不应产出任何整理记录，实际 total=%d", total)
	}
}

func TestDownloaderAutoTransfer_ExcludeWordsAndLeaseRelease(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	libRoot := filepath.Join(t.TempDir(), "lib")
	dlRoot := filepath.Join(t.TempDir(), "dl")
	_ = app.DB.SetConfig(ctx, "STORAGE_DIRECTORIES", []map[string]any{
		{"name": "default", "path": libRoot, "library_path": libRoot, "transfer_type": "copy", "enabled": true},
	})
	_ = app.DB.SetConfig(ctx, "TransferExcludeWords", []string{"BlockedClip"})

	packDir := filepath.Join(dlRoot, "Synthetic.Pack.2023")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	blockedFile := filepath.Join(packDir, "Synthetic.Pack.2023.BlockedClip.mkv")
	if err := os.WriteFile(blockedFile, []byte("blocked-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	hash := "cccc000000000000000000000000000000000001"
	_, _ = app.DB.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path: "/dl/Synthetic.Pack.2023", Type: "电影", Title: "合成电影", Year: "2023", TMDBID: 990010, DownloadHash: hash,
		TorrentName: "Synthetic.Pack.2023",
	})
	// 挂载一条活跃租约，验证全部命中屏蔽词时必须释放租约防止订阅死锁
	app.SubscribeChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          chain.EpisodeLeaseKey{SubscribeID: 777, Season: 0, Episode: 0},
		TMDBID:       990010,
		DownloadHash: hash,
		TorrentTitle: "Synthetic.Pack.2023",
		CreatedAt:    time.Now().UTC(),
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	})

	stubDL := &stubDownloaderDriver{
		name: "qb-excl",
		torrents: []downloader.TorrentItem{
			{Hash: hash, Name: "Synthetic.Pack.2023", Progress: 100, IsCompleted: true, SavePath: "/dl", ContentPath: "/dl/Synthetic.Pack.2023", Tags: []string{"MoviePilot"}},
		},
	}
	app.Downloader.RegisterDriver(downloader.InstanceConfig{
		Name: "qb-excl", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
		PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: dlRoot}},
	}, stubDL)

	gw := &offlineMetadataGateway{
		byTMDB: map[int]*domain.MediaInfo{
			990010: {Type: domain.MediaTypeMovie, Title: "合成电影", Year: "2023", TMDBID: 990010, OriginalLanguage: "en"},
		},
	}
	mc := chain.NewMediaChain(app.APIServer.Deps().Recognizer, gw)
	mc.SetCategorizer(app.APIServer.Deps().CategoryMatcher.MatchMediaInfo)

	if err := runTransferJob(ctx, transferJobDeps{
		DB: app.DB, Config: app.Config, Downloader: app.Downloader,
		MediaChain: mc, Recognizer: app.APIServer.Deps().Recognizer,
		CategoryMatcher: app.APIServer.Deps().CategoryMatcher,
		TransferChain:   app.TransferChain, SubscribeChain: app.SubscribeChain,
		SubscribeRepo: app.SubscribeRepo, DefaultMediaRoot: libRoot,
	}, nil); err != nil {
		t.Fatalf("下载器自动整理执行失败: %v", err)
	}

	if active := app.SubscribeChain.ActiveLeasesSnapshot(); len(active) != 0 {
		t.Fatalf("全被屏蔽词过滤的种子必须释放活跃订阅租约，实际残留=%+v", active)
	}
	hists, total, _ := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
	if total != 1 || hists[0].Status || !strings.Contains(hists[0].ErrMsg, "整理屏蔽词") {
		t.Fatalf("应记录屏蔽词跳过历史且不入库成功，实际 total=%d hists=%+v", total, hists)
	}
}

func TestWorkflow_ScanAndTransferProtectsBDMVAndRespectsExcludeWords(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	tmp := t.TempDir()
	scanDir := filepath.Join(tmp, "dl", "Movie")
	libRoot := filepath.Join(tmp, "lib")
	bdRoot := filepath.Join(scanDir, "Synthetic.Film.2022.Bluray.1080i.AVC.TrueHD5.1-GRP")
	mainPayload := bytes.Repeat([]byte("WF-BDMV-"), 128)
	createMinimalBlurayDisc(t, bdRoot, mainPayload)
	excludedFile := filepath.Join(scanDir, "Synthetic.Film.2022.WorkflowBlocked.mkv")
	if err := os.WriteFile(excludedFile, []byte("blocked"), 0o644); err != nil {
		t.Fatal(err)
	}

	_ = app.DB.SetConfig(ctx, "TransferExcludeWords", []string{"WorkflowBlocked"})
	_ = app.DB.SetConfig(ctx, "STORAGE_DIRECTORIES", []map[string]any{
		{"name": "default", "path": libRoot, "library_path": libRoot, "transfer_type": "copy", "enabled": true},
	})

	// 1. workflowStorageGateway.ListFiles 扫描本地目录时，应将 BDMV 整盘返回为单条 .bdmv 条目，绝不拆散 BDMV/STREAM/*.m2ts
	storageGW := &workflowStorageGateway{}
	listed, err := storageGW.ListFiles(ctx, workflow.FileItem{Storage: "local", Type: "dir", Path: scanDir}, true)
	if err != nil {
		t.Fatalf("workflowStorageGateway.ListFiles 失败: %v", err)
	}
	var bdItems int
	for _, it := range listed {
		if strings.Contains(filepath.ToSlash(it.Path), "/BDMV/") {
			t.Fatalf("ListFiles 严禁穿透 BDMV 内部列出碎片文件: %+v", it)
		}
		if filepath.Clean(it.Path) == filepath.Clean(bdRoot) && it.Extension == "bdmv" {
			bdItems++
		}
	}
	if bdItems != 1 {
		t.Fatalf("ListFiles 应将 BDMV 整盘返回为 1 条 bdmv 项，实际 bdItems=%d listed=%+v", bdItems, listed)
	}

	// 2. workflowTransferGateway.Transfer 收到 BDMV/STREAM/00001.m2ts 单文件时自动归位整盘迁移，且屏蔽词命中项跳过
	metaGW := &spyRecognizeMetadataGW{
		resolveFn: func(_ *domain.ParsedMedia) *domain.MediaInfo {
			return &domain.MediaInfo{Title: "合成工作流电影", Year: "2022", Type: domain.MediaTypeMovie, TMDBID: 990020, OriginalLanguage: "en"}
		},
	}
	mc := chain.NewMediaChain(app.APIServer.Deps().Recognizer, metaGW)
	mc.SetCategorizer(app.APIServer.Deps().CategoryMatcher.MatchMediaInfo)

	wfTransferGW := &workflowTransferGateway{
		database:         app.DB,
		transferChain:    app.TransferChain,
		mediaChain:       mc,
		recognizer:       app.APIServer.Deps().Recognizer,
		catMatcher:       app.APIServer.Deps().CategoryMatcher,
		storageGW:        storageGW,
		defaultMediaRoot: libRoot,
	}

	// 命中屏蔽词的文件跳过不入库
	if err := wfTransferGW.Transfer(ctx, workflow.FileItem{Storage: "local", Type: "file", Path: excludedFile, Name: filepath.Base(excludedFile)}); err != nil {
		t.Fatalf("命中屏蔽词的文件应安全跳过返回 nil，实际 err=%v", err)
	}
	_, totalAfterBlocked, _ := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
	if totalAfterBlocked != 0 {
		t.Fatalf("命中屏蔽词的工作流文件不应入库，实际 total=%d", totalAfterBlocked)
	}

	// 传入 BDMV/STREAM/00001.m2ts 时自动归位为原盘根目录整盘迁移
	streamFile := filepath.Join(bdRoot, "BDMV", "STREAM", "00001.m2ts")
	if err := wfTransferGW.Transfer(ctx, workflow.FileItem{Storage: "local", Type: "file", Path: streamFile, Name: "00001.m2ts"}); err != nil {
		t.Fatalf("工作流归位整盘整理 BDMV 失败: %v", err)
	}
	hists, total, _ := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
	if total != 1 || filepath.Clean(hists[0].Src) != filepath.Clean(bdRoot) {
		t.Fatalf("工作流应将 m2ts 归位为整盘根目录入库 1 条记录，实际 total=%d hists=%+v", total, hists)
	}
	assertBlurayStructureAndStandardDirs(t, hists[0].Dest, mainPayload)
}
