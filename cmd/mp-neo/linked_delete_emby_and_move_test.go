package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func mustWriteCmdTestFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

// TestEmbySyncDelete_SidecarsAndSeasonDirectoryCascade 验证：
// 1. auto_strm 单集删除清理 .nfo/-thumb.jpg/-mediainfo.json，但保护同目录外挂字幕 .ass；
// 2. auto_both 整季目录删除（ListStrmByPathPrefix 命中 targets）不再绕过目录收尾：
//    删完 Season 01 后回收 Season 01 且因 Season 02 存活绝对保留剧集根目录 tvshow.nfo/poster.jpg；
//    删完 Season 02 后级联清净 tvshow.nfo/poster.jpg 并回收剧集目录，严格止步 STRM 根目录；
// 3. 目录内含用户未知 .zip 时 Fail-Closed 绝不误删。
func TestEmbySyncDelete_SidecarsAndSeasonDirectoryCascade(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	strmRoot := filepath.Join(t.TempDir(), "local_strm")
	if err := app.DB.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}

	// 1. auto_strm 单集模式：清刮削伴生，保外挂字幕
	saveResp := authReq(http.MethodPost, "/api/v1/cloud/sync-delete/config", map[string]any{
		"enabled":          true,
		"mode":             "auto_strm",
		"notify_telegram":  false,
		"skip_virtual":     true,
		"emby_path_prefix": "/media/strm",
	})
	_ = readTestRespBody(t, saveResp)
	if err := app.Bus.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}

	epRel := "Drama/SoloShow (2025)/Season 01/SoloShow - S01E01.strm"
	epStrm := filepath.Join(strmRoot, filepath.FromSlash(epRel))
	epNFO := strings.TrimSuffix(epStrm, ".strm") + ".nfo"
	epThumb := strings.TrimSuffix(epStrm, ".strm") + "-thumb.jpg"
	epMI := strings.TrimSuffix(epStrm, ".strm") + "-mediainfo.json"
	epAss := strings.TrimSuffix(epStrm, ".strm") + ".zh.ass"
	for p, c := range map[string]string{
		epStrm:  "http://127.0.0.1:3801/redirect/solo.mkv",
		epNFO:   "<episodedetails/>",
		epThumb: "thumb",
		epMI:    "{}",
		epAss:   "[Script Info]",
	} {
		mustWriteCmdTestFile(t, p, c)
	}
	if err := app.DB.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     epStrm,
		MediaRelPath: strings.TrimSuffix(epRel, ".strm") + ".mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_solo",
		CloudPath:    "/media/" + strings.TrimSuffix(epRel, ".strm") + ".mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}

	escEpRel := strings.ReplaceAll(epRel, " ", "%20")
	req1 := httptest.NewRequest(http.MethodGet,
		"/api/v1/webhook?token=wiring_test_global_token_0001&source=Emby-Test&Event=media_del&mp_sync_del=1&item_type=Episode&item_name=SoloShow&item_path=/media/strm/"+escEpRel+"&item_isvirtual=False",
		nil,
	)
	rec1 := httptest.NewRecorder()
	app.APIServer.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("auto_strm webhook HTTP=%d body=%s", rec1.Code, rec1.Body.String())
	}
	for _, gone := range []string{epStrm, epNFO, epThumb, epMI} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("auto_strm 应清理 %s，实际仍存在", gone)
		}
	}
	if _, err := os.Stat(epAss); err != nil {
		t.Fatalf("auto_strm 必须保护外挂字幕 .ass: %v", err)
	}

	// 2. 切到 auto_both 并验证整季目录删除（targets 非空时不再绕过目录收尾）
	saveBoth := authReq(http.MethodPost, "/api/v1/cloud/sync-delete/config", map[string]any{
		"enabled":          true,
		"mode":             "auto_both",
		"notify_telegram":  false,
		"skip_virtual":     true,
		"emby_path_prefix": "/media/strm",
	})
	_ = readTestRespBody(t, saveBoth)
	if err := app.Bus.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}

	showRel := "Drama/MultiSeason (2025)"
	showDir := filepath.Join(strmRoot, filepath.FromSlash(showRel))
	s1Dir := filepath.Join(showDir, "Season 01")
	s2Dir := filepath.Join(showDir, "Season 02")
	s1Strm := filepath.Join(s1Dir, "MultiSeason - S01E01.strm")
	s2Strm := filepath.Join(s2Dir, "MultiSeason - S02E01.strm")
	tvshowNFO := filepath.Join(showDir, "tvshow.nfo")
	showPoster := filepath.Join(showDir, "poster.jpg")
	showFanart := filepath.Join(showDir, "fanart.jpg")

	for p, c := range map[string]string{
		s1Strm:                                         "http://127.0.0.1/s1e1",
		filepath.Join(s1Dir, "MultiSeason - S01E01.nfo"): "<ep1/>",
		filepath.Join(s1Dir, "MultiSeason - S01E01.zh.ass"): "sub1",
		filepath.Join(s1Dir, "season.nfo"):             "<s1/>",
		filepath.Join(s1Dir, "season01-poster.jpg"):    "s1p",
		filepath.Join(s1Dir, ".DS_Store"):              "ds",
		s2Strm:                                         "http://127.0.0.1/s2e1",
		filepath.Join(s2Dir, "MultiSeason - S02E01.nfo"): "<ep2/>",
		filepath.Join(s2Dir, "MultiSeason - S02E01.zh.ass"): "sub2",
		filepath.Join(s2Dir, "season.nfo"):             "<s2/>",
		tvshowNFO:                                      "<tvshow/>",
		showPoster:                                     "poster",
		showFanart:                                     "fanart",
	} {
		mustWriteCmdTestFile(t, p, c)
	}
	for _, rec := range []*domain.StrmRecord{
		{
			StrmPath:     s1Strm,
			MediaRelPath: showRel + "/Season 01/MultiSeason - S01E01.mkv",
			StorageSlug:  "u115",
			Source:       "organize",
		},
		{
			StrmPath:     s2Strm,
			MediaRelPath: showRel + "/Season 02/MultiSeason - S02E01.mkv",
			StorageSlug:  "u115",
			Source:       "organize",
		},
	} {
		if err := app.DB.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	// 2a. 删 Season 01 目录 → 清净 Season 01，保留 Season 02 与剧集根目录共享元数据
	escS1Rel := strings.ReplaceAll(showRel+"/Season 01", " ", "%20")
	reqS1 := httptest.NewRequest(http.MethodGet,
		"/api/v1/webhook?token=wiring_test_global_token_0001&source=Emby-Test&Event=media_del&mp_sync_del=1&item_type=Season&item_name=Season%201&item_path=/media/strm/"+escS1Rel+"&item_isvirtual=False",
		nil,
	)
	recS1 := httptest.NewRecorder()
	app.APIServer.Handler().ServeHTTP(recS1, reqS1)
	if recS1.Code != http.StatusOK {
		t.Fatalf("Season 01 delete HTTP=%d body=%s", recS1.Code, recS1.Body.String())
	}
	if _, err := os.Stat(s1Dir); !os.IsNotExist(err) {
		t.Fatalf("整季删除 Season 01 必须完成目录收尾并回收目录，实际仍存在: %v", err)
	}
	for _, keep := range []string{showDir, tvshowNFO, showPoster, showFanart, s2Strm} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("Season 02 仍存活时剧集共享元数据 %s 必须完好保留: %v", keep, err)
		}
	}

	// 2b. 再删 Season 02 目录 → 剧集零存活，级联清净 tvshow.nfo/poster.jpg/fanart.jpg 并回收剧集根目录，止步 STRM 根
	escS2Rel := strings.ReplaceAll(showRel+"/Season 02", " ", "%20")
	reqS2 := httptest.NewRequest(http.MethodGet,
		"/api/v1/webhook?token=wiring_test_global_token_0001&source=Emby-Test&Event=media_del&mp_sync_del=1&item_type=Season&item_name=Season%202&item_path=/media/strm/"+escS2Rel+"&item_isvirtual=False",
		nil,
	)
	recS2 := httptest.NewRecorder()
	app.APIServer.Handler().ServeHTTP(recS2, reqS2)
	if recS2.Code != http.StatusOK {
		t.Fatalf("Season 02 delete HTTP=%d body=%s", recS2.Code, recS2.Body.String())
	}
	if _, err := os.Stat(showDir); !os.IsNotExist(err) {
		t.Fatalf("删光全部季后剧集目录与共享元数据应级联清净: %v", err)
	}
	if _, err := os.Stat(strmRoot); err != nil {
		t.Fatalf("STRM 根目录绝不可被删除: %v", err)
	}

	// 3. 含未知 .zip 文件时 Fail-Closed 保留未知文件与目录
	zipShowDir := filepath.Join(strmRoot, "Drama", "KeepZip (2025)")
	zipStrm := filepath.Join(zipShowDir, "KeepZip (2025).strm")
	userZip := filepath.Join(zipShowDir, "manual.zip")
	mustWriteCmdTestFile(t, zipStrm, "http://127.0.0.1/zip")
	mustWriteCmdTestFile(t, userZip, "zip")
	if err := safeRemoveStrmDirectoryInRoots(ctx, app.StrmWriter, zipShowDir, []string{strmRoot}, true); err != nil {
		t.Fatalf("safeRemoveStrmDirectoryInRoots 不应报错: %v", err)
	}
	if _, err := os.Stat(zipStrm); !os.IsNotExist(err) {
		t.Fatalf(".strm 应已删除")
	}
	if _, err := os.Stat(userZip); err != nil {
		t.Fatalf("未知 .zip 必须 Fail-Closed 保留: %v", err)
	}
}

type asyncRemoveMockDownloader struct {
	*issue158MockDownloader
	asyncRemovePath string
	delay           time.Duration
}

func (a *asyncRemoveMockDownloader) RemoveTorrents(ctx context.Context, hashes []string, deleteFiles bool) (*downloader.DeleteResult, error) {
	res, err := a.issue158MockDownloader.RemoveTorrents(ctx, hashes, deleteFiles)
	if err == nil && a.asyncRemovePath != "" {
		target := a.asyncRemovePath
		delay := a.delay
		go func() {
			time.Sleep(delay)
			_ = os.Remove(target)
		}()
	}
	return res, err
}

func TestTryAutoDeleteMovedTorrent_HarmlessCleanupAsyncRetryAndGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("异步删文件窗口通过短重试清理残留杂项并回收目录", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "Async.Show.S01E01")
		// 模拟 qB 在 RemoveTorrents 返回 60ms 后才异步删除某个 .rar/.bin 临时占位文件
		delayedFile := filepath.Join(torDir, "temp.part")
		mustWriteCmdTestFile(t, delayedFile, "deleting")
		mustWriteCmdTestFile(t, filepath.Join(torDir, "README.txt"), "txt")
		mustWriteCmdTestFile(t, filepath.Join(torDir, "Sample", "sample.mkv"), "sample")
		mustWriteCmdTestFile(t, filepath.Join(torDir, "Subs", "orphan.srt"), "srt")
		destFile := filepath.Join(libRoot, "Async Show - S01E01.mkv")
		mustWriteCmdTestFile(t, destFile, "moved-video")

		h := strings.Repeat("7", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "Async.Show.S01E01",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv := &asyncRemoveMockDownloader{
			issue158MockDownloader: &issue158MockDownloader{
				name:     "qb-async",
				torrents: []downloader.TorrentItem{tor},
				files: map[string][]downloader.TorrentFile{
					h: {
						{Name: "Async.Show.S01E01/Async.Show.S01E01.mkv", Wanted: true},
						{Name: "Async.Show.S01E01/README.txt", Wanted: true},
					},
				},
			},
			asyncRemovePath: delayedFile,
			delay:           60 * time.Millisecond,
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-async", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		ok := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-async",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if !ok {
			t.Fatalf("期望自动删种成功")
		}
		if _, err := os.Stat(torDir); !os.IsNotExist(err) {
			t.Fatalf("异步删文件窗口结束后应通过短重试回收种子目录: %v", err)
		}
		if _, err := os.Stat(dlRoot); err != nil {
			t.Fatalf("下载根目录绝不可被删除: %v", err)
		}
	})

	t.Run("目录含未知zip文件时删种但绝不误删未知文件", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "ZipKeep.Show.S01E01")
		userZip := filepath.Join(torDir, "important.zip")
		mustWriteCmdTestFile(t, userZip, "keep")
		destFile := filepath.Join(libRoot, "ZipKeep Show - S01E01.mkv")
		mustWriteCmdTestFile(t, destFile, "moved")

		h := strings.Repeat("8", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "ZipKeep.Show.S01E01",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:     "qb-zip",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {{Name: "ZipKeep.Show.S01E01/ZipKeep.Show.S01E01.mkv", Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-zip", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		ok := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-zip",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if !ok {
			t.Fatalf("删种应正常完成")
		}
		if _, err := os.Stat(userZip); err != nil {
			t.Fatalf("未知 .zip 文件绝不可被源侧清理误删: %v", err)
		}
	})
}
