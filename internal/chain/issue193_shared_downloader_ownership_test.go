package chain

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue193MockQBState struct {
	mu              sync.Mutex
	torrents        map[string]map[string]any
	addCalls        int
	addTagsCalls    int
	removeTagsCalls int
}

func newIssue193MockQBServer(t *testing.T, initial []map[string]any) (*httptest.Server, *issue193MockQBState) {
	t.Helper()
	st := &issue193MockQBState{
		torrents: make(map[string]map[string]any, len(initial)),
	}
	for _, row := range initial {
		h := strings.ToLower(strings.TrimSpace(row["hash"].(string)))
		cp := make(map[string]any, len(row))
		for k, v := range row {
			cp[k] = v
		}
		st.torrents[h] = cp
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("v5.0.4"))
		case "/api/v2/torrents/info":
			st.mu.Lock()
			hashesParam := strings.TrimSpace(r.URL.Query().Get("hashes"))
			wantSet := make(map[string]bool)
			if hashesParam != "" {
				for _, p := range strings.Split(hashesParam, "|") {
					if nh := strings.ToLower(strings.TrimSpace(p)); nh != "" {
						wantSet[nh] = true
					}
				}
			}
			var out []map[string]any
			for h, row := range st.torrents {
				if len(wantSet) == 0 || wantSet[h] {
					cp := make(map[string]any, len(row))
					for k, v := range row {
						cp[k] = v
					}
					out = append(out, cp)
				}
			}
			st.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		case "/api/v2/torrents/add":
			st.mu.Lock()
			st.addCalls++
			st.mu.Unlock()
			if err := r.ParseMultipartForm(4 << 20); err == nil {
				tags := strings.TrimSpace(r.FormValue("tags"))
				savePath := strings.TrimSpace(r.FormValue("savepath"))
				var rawBytes []byte
				if f, _, ferr := r.FormFile("torrents"); ferr == nil && f != nil {
					rawBytes, _ = io.ReadAll(f)
					_ = f.Close()
				}
				urlsVal := strings.TrimSpace(r.FormValue("urls"))
				if hashes, herr := downloader.ExtractInfoHashes(rawBytes, urlsVal); herr == nil && hashes.Primary() != "" {
					h := hashes.Primary()
					st.mu.Lock()
					if _, exists := st.torrents[h]; exists {
						st.mu.Unlock()
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte("Torrent is already in the download list"))
						return
					}
					st.torrents[h] = map[string]any{
						"hash":      h,
						"name":      "Added.By.Neo",
						"save_path": savePath,
						"tags":      tags,
						"state":     "downloading",
						"progress":  0.0,
					}
					st.mu.Unlock()
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/addTags":
			_ = r.ParseForm()
			hashes := strings.Split(r.FormValue("hashes"), "|")
			newTags := downloader.NormalizeTags([]string{r.FormValue("tags")})
			st.mu.Lock()
			st.addTagsCalls++
			for _, rawH := range hashes {
				h := strings.ToLower(strings.TrimSpace(rawH))
				if row, ok := st.torrents[h]; ok {
					cur, _ := row["tags"].(string)
					merged := downloader.NormalizeTags(append([]string{cur}, newTags...))
					row["tags"] = strings.Join(merged, ", ")
				}
			}
			st.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/api/v2/torrents/removeTags":
			_ = r.ParseForm()
			hashes := strings.Split(r.FormValue("hashes"), "|")
			rmSet := make(map[string]bool)
			for _, tg := range downloader.NormalizeTags([]string{r.FormValue("tags")}) {
				rmSet[strings.ToLower(tg)] = true
			}
			st.mu.Lock()
			st.removeTagsCalls++
			for _, rawH := range hashes {
				h := strings.ToLower(strings.TrimSpace(rawH))
				if row, ok := st.torrents[h]; ok {
					cur, _ := row["tags"].(string)
					var kept []string
					for _, tg := range downloader.NormalizeTags([]string{cur}) {
						if !rmSet[strings.ToLower(tg)] {
							kept = append(kept, tg)
						}
					}
					row["tags"] = strings.Join(kept, ", ")
				}
			}
			st.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/api/v2/torrents/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`["MOVIEPILOT","MP-NEO"]`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, st
}

func TestIssue193_SharedQB_EndToEndSubscribeBlocksForeignTorrentWithoutMutationOrLease(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue193_e2e.db"),
	})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	foreignTorrentBytes := buildTestMultiFileTorrent("Example.Show.S01E01.1080p.WEB-DL-V3GRP", []struct {
		pathParts []string
		length    int64
	}{
		{[]string{"Example.Show.S01E01.mkv"}, 700 * 1024 * 1024},
	})
	foreignHash, err := downloader.ExtractInfoHash(foreignTorrentBytes, "")
	if err != nil || foreignHash == "" {
		t.Fatalf("extract foreign torrent hash failed: %v", err)
	}

	altTorrentBytes := buildTestMultiFileTorrent("Example.Show.S01E01.1080p.WEB-DL-ALTGRP", []struct {
		pathParts []string
		length    int64
	}{
		{[]string{"Example.Show.S01E01.ALT.mkv"}, 720 * 1024 * 1024},
	})
	altHash, err := downloader.ExtractInfoHash(altTorrentBytes, "")
	if err != nil || altHash == "" || altHash == foreignHash {
		t.Fatalf("extract alt torrent hash failed: err=%v alt=%s foreign=%s", err, altHash, foreignHash)
	}

	torrentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/foreign.torrent":
			_, _ = w.Write(foreignTorrentBytes)
		case "/alt.torrent":
			_, _ = w.Write(altTorrentBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer torrentSrv.Close()

	// 共用 qB 中已存在 v3 种子：tags="MOVIEPILOT", save_path="/downloads/v3/tv"
	qbSrv, qbState := newIssue193MockQBServer(t, []map[string]any{
		{
			"hash":      foreignHash,
			"name":      "Example.Show.S01E01.1080p.WEB-DL-V3GRP",
			"save_path": "/downloads/v3/tv",
			"tags":      "MOVIEPILOT",
			"state":     "uploading",
			"progress":  1.0,
		},
	})

	mgr := downloader.NewMultiManager(qbSrv.Client())
	mgr.SetRequiredTags([]string{"MP-NEO"})
	if _, err := mgr.Register(downloader.InstanceConfig{
		Name:     "shared-qb",
		Type:     downloader.TypeQBittorrent,
		BaseURL:  qbSrv.URL,
		Username: "admin",
		Password: "secret",
		Default:  true,
		Enabled:  true,
	}); err != nil {
		t.Fatalf("register qb failed: %v", err)
	}

	adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())
	repo := newMockSubRepo()
	evBus := &dedupTestEventBus{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Dispatcher: adapter,
		Events:     evBus,
	})

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "Example Show",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       510193,
		Season:       1,
		TotalEpisode: 12,
		LackEpisode:  12,
		Downloader:   "shared-qb",
		SavePath:     "/downloads/neo/tv",
		State:        SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe failed: %v", err)
	}

	// 第 1 轮：订阅命中与 v3 同 hash 的种子 -> 严禁改标签、严禁建租约、严禁写历史、严禁发通知
	r1, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
		{Torrent: domain.TorrentInfo{
			SiteName:  "example-site",
			Title:     "Example.Show.S01E01.1080p.WEB-DL-V3GRP",
			Enclosure: torrentSrv.URL + "/foreign.torrent",
			Size:      700 * 1024 * 1024,
			Seeders:   50,
		}},
	})
	if err != nil {
		t.Fatalf("round 1 ExecuteSubscribeSearch failed: %v", err)
	}
	if r1.SelectedCount != 0 {
		t.Fatalf("命中外部实例同 hash 种子时 SelectedCount 必须为 0，实际=%d", r1.SelectedCount)
	}
	if len(r1.Candidates) != 1 || r1.Candidates[0].Outcome != "rejected_existing" || !strings.Contains(r1.Candidates[0].Reason, "不属于当前实例") {
		t.Fatalf("决策记录应明确标记外部任务冲突，实际=%+v", r1.Candidates)
	}
	if evBus.count() != 0 {
		t.Fatalf("命中外部任务绝不可广播 EventDownloadAdded，实际=%d", evBus.count())
	}

	qbState.mu.Lock()
	gotTags, _ := qbState.torrents[foreignHash]["tags"].(string)
	addCalls, addTagsCalls, removeTagsCalls := qbState.addCalls, qbState.addTagsCalls, qbState.removeTagsCalls
	qbState.mu.Unlock()
	if gotTags != "MOVIEPILOT" {
		t.Fatalf("外部 v3 种子标签被污染！期望严格保持 MOVIEPILOT，实际=%q", gotTags)
	}
	if addCalls != 0 || addTagsCalls != 0 || removeTagsCalls != 0 {
		t.Fatalf("pre-check 命中外部种子后绝不可发送 add/addTags/removeTags，实际 add=%d addTags=%d removeTags=%d", addCalls, addTagsCalls, removeTagsCalls)
	}

	// 验证 Neo downloadhistory 无记录
	hists, err := database.GetDownloadHistoryByHashes(ctx, []string{foreignHash})
	if err != nil {
		t.Fatalf("GetDownloadHistoryByHashes failed: %v", err)
	}
	if len(hists) != 0 {
		t.Fatalf("外部任务绝不可写入 Neo downloadhistory，实际=%+v", hists)
	}

	// 验证未建立 48h 在途租约：第 2 轮同集出现不同 hash 的其他候选时应立即正常推送到 Neo 路径
	r2, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
		{Torrent: domain.TorrentInfo{
			SiteName:  "example-site",
			Title:     "Example.Show.S01E01.1080p.WEB-DL-ALTGRP",
			Enclosure: torrentSrv.URL + "/alt.torrent",
			Size:      720 * 1024 * 1024,
			Seeders:   40,
		}},
	})
	if err != nil {
		t.Fatalf("round 2 ExecuteSubscribeSearch failed: %v", err)
	}
	if r2.SelectedCount != 1 {
		t.Fatalf("外部任务未建租约，第 2 轮新 hash 候选应被正常选中下载，实际 SelectedCount=%d cands=%+v", r2.SelectedCount, r2.Candidates)
	}
	qbState.mu.Lock()
	altRow, altAdded := qbState.torrents[altHash]
	qbState.mu.Unlock()
	if !altAdded {
		t.Fatalf("第 2 轮新 hash 候选应已推送至共享 qB")
	}
	if altRow["save_path"] != "/downloads/neo/tv" || altRow["tags"] != "MP-NEO" {
		t.Fatalf("新推送种子路径与标签异常: %+v", altRow)
	}
}

func TestIssue193_OwnInstanceExistingTorrentsRemainCompatible(t *testing.T) {
	ctx := context.Background()

	packBytes := buildTestMultiFileTorrent("Own.Show.S01.1080p.WEB-DL", []struct {
		pathParts []string
		length    int64
	}{
		{[]string{"Own.Show.S01E01.mkv"}, 500 * 1024 * 1024},
		{[]string{"Own.Show.S01E02.mkv"}, 500 * 1024 * 1024},
	})
	packHash, err := downloader.ExtractInfoHash(packBytes, "")
	if err != nil || packHash == "" {
		t.Fatalf("extract hash failed: %v", err)
	}
	torrentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(packBytes)
	}))
	defer torrentSrv.Close()

	// 反向对照 A：已有种子带 MP-NEO + 已整理 且位于 /downloads/neo/tv，支持整季包追加勾选缺集并移除已整理标签
	t.Run("own_tag_and_path_appends_missing_and_clears_transferred_tag", func(t *testing.T) {
		database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "own_a.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		_ = database.Migrate(ctx)

		dlFiles := []downloader.TorrentFile{
			{Index: 0, Name: "Own.Show.S01.1080p.WEB-DL/Own.Show.S01E01.mkv", Size: 500 * 1024 * 1024, Priority: 1, Wanted: true},
			{Index: 1, Name: "Own.Show.S01.1080p.WEB-DL/Own.Show.S01E02.mkv", Size: 500 * 1024 * 1024, Priority: 0, Wanted: false},
		}
		drv := &parityD403StubDriver{
			partialWantedStubDriver: partialWantedStubDriver{
				returnedHash: packHash,
				existingItems: []downloader.TorrentItem{
					{Hash: packHash, Name: "Own.Show.S01.1080p.WEB-DL", SavePath: "/downloads/neo/tv"},
				},
				filesByAttempt: [][]downloader.TorrentFile{dlFiles},
			},
			tagsByHash: map[string][]string{
				packHash: {"MP-NEO", downloader.TransferredTag},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.SetRequiredTags([]string{"MP-NEO"})
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)

		adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())
		sub := &SubscribeRecord{ID: 101, Name: "Own Show", Type: domain.MediaTypeTV, Season: 1, TMDBID: 510194, SavePath: "/downloads/neo/tv"}
		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			CompletedSet: map[int]bool{1: true},
			MissingSet:   map[int]bool{2: true},
		})
		gotHash, derr := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{
			Title:     "Own.Show.S01.1080p.WEB-DL",
			Enclosure: torrentSrv.URL + "/pack.torrent",
		}, "")
		if derr != nil || gotHash != packHash {
			t.Fatalf("同实例已有整季包补缺集应正常成功，实际 hash=%q err=%v", gotHash, derr)
		}
		if len(drv.wantedCalls) != 1 || !slices.Equal(drv.wantedCalls[0].wanted, []int{1}) {
			t.Fatalf("应追加勾选缺失 E02，实际 wantedCalls=%+v", drv.wantedCalls)
		}
		if downloader.HasTransferredTag(drv.tagsByHash[packHash]) || !slices.Contains(drv.tagsByHash[packHash], "MP-NEO") {
			t.Fatalf("应移除已整理并保留 MP-NEO，实际 tags=%v", drv.tagsByHash[packHash])
		}
	})

	// 反向对照 B：无冲突标签且位于 Neo 下载目录（用户手动放入 /downloads/neo/tv）-> 允许接管并追加 MP-NEO
	t.Run("untagged_in_neo_dir_allowed_and_tagged", func(t *testing.T) {
		qbSrv, qbState := newIssue193MockQBServer(t, []map[string]any{
			{
				"hash":      packHash,
				"name":      "Own.Show.S01.1080p.WEB-DL",
				"save_path": "/downloads/neo/tv",
				"tags":      "",
				"state":     "uploading",
				"progress":  1.0,
			},
		})
		mgr := downloader.NewMultiManager(qbSrv.Client())
		mgr.SetRequiredTags([]string{"MP-NEO"})
		if _, err := mgr.Register(downloader.InstanceConfig{
			Name: "qb", Type: downloader.TypeQBittorrent, BaseURL: qbSrv.URL, Default: true, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHTTPClient(torrentSrv.Client())
		sub := &SubscribeRecord{ID: 102, Name: "Own Show", Type: domain.MediaTypeTV, Season: 1, SavePath: "/downloads/neo/tv"}
		gotHash, derr := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
			Title:     "Own.Show.S01.1080p.WEB-DL",
			Enclosure: torrentSrv.URL + "/pack.torrent",
		}, "")
		if !errors.Is(derr, ErrTorrentAlreadyInDownloader) || gotHash != packHash {
			t.Fatalf("Neo 目录内无冲突标签种子应正常接管并返回 ErrTorrentAlreadyInDownloader，实际 hash=%q err=%v", gotHash, derr)
		}
		qbState.mu.Lock()
		gotTags, _ := qbState.torrents[packHash]["tags"].(string)
		qbState.mu.Unlock()
		if gotTags != "MP-NEO" {
			t.Fatalf("应为 Neo 目录内已有种子追加 MP-NEO 标签，实际=%q", gotTags)
		}
	})

	// 反向对照 C：Neo downloadhistory 已有记录 -> 允许正常接管
	t.Run("known_in_neo_history_allowed", func(t *testing.T) {
		database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "own_c.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		_ = database.Migrate(ctx)
		_, err = database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
			Path:         "/downloads/legacy/tv",
			Type:         string(domain.MediaTypeTV),
			Title:        "Own Show",
			TMDBID:       510195,
			Seasons:      "S01",
			Downloader:   "qb",
			DownloadHash: packHash,
			TorrentName:  "Own.Show.S01.1080p.WEB-DL",
		})
		if err != nil {
			t.Fatal(err)
		}
		qbSrv, _ := newIssue193MockQBServer(t, []map[string]any{
			{
				"hash":      packHash,
				"name":      "Own.Show.S01.1080p.WEB-DL",
				"save_path": "/downloads/legacy/tv",
				"tags":      "MOVIEPILOT",
				"state":     "uploading",
				"progress":  1.0,
			},
		})
		mgr := downloader.NewMultiManager(qbSrv.Client())
		mgr.SetRequiredTags([]string{"MP-NEO"})
		if _, err := mgr.Register(downloader.InstanceConfig{
			Name: "qb", Type: downloader.TypeQBittorrent, BaseURL: qbSrv.URL, Default: true, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())
		sub := &SubscribeRecord{ID: 103, Name: "Own Show", Type: domain.MediaTypeTV, Season: 1, TMDBID: 510195, SavePath: "/downloads/neo/tv"}
		gotHash, derr := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
			Title:     "Own.Show.S01.1080p.WEB-DL",
			Enclosure: torrentSrv.URL + "/pack.torrent",
		}, "")
		if !errors.Is(derr, ErrTorrentAlreadyInDownloader) || gotHash != packHash {
			t.Fatalf("命中 Neo downloadhistory 时应允许接管并返回 ErrTorrentAlreadyInDownloader，实际 hash=%q err=%v", gotHash, derr)
		}
	})
}

func TestIssue193_SharedTransmission_PathMappings_Magnet_And_PostAddFallback(t *testing.T) {
	ctx := context.Background()

	// 1. 共享 Transmission 实例：v3 种子带 labels=["MOVIEPILOT"] 与 downloadDir="/downloads/v3/tv"，Neo 配置 MP-NEO + /downloads/neo/tv
	t.Run("shared_transmission_blocks_foreign_torrent", func(t *testing.T) {
		torBytes := buildTestMultiFileTorrent("TR.Show.S01E01.1080p", []struct {
			pathParts []string
			length    int64
		}{
			{[]string{"TR.Show.S01E01.mkv"}, 500 * 1024 * 1024},
		})
		torHash, _ := downloader.ExtractInfoHash(torBytes, "")
		torSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(torBytes)
		}))
		defer torSrv.Close()

		var (
			mu          sync.Mutex
			addCalls    int
			setCalls    int
			storedLabel = []string{"MOVIEPILOT"}
		)
		trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method    string         `json:"method"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "torrent-get":
				mu.Lock()
				labels := append([]string(nil), storedLabel...)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrents": []map[string]any{
							{
								"id":          1,
								"hashString":  torHash,
								"name":        "TR.Show.S01E01.1080p",
								"downloadDir": "/downloads/v3/tv",
								"labels":      labels,
								"status":      6,
								"percentDone": 1.0,
							},
						},
					},
				})
			case "torrent-add":
				mu.Lock()
				addCalls++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrent-duplicate": map[string]any{"id": 1, "hashString": torHash, "name": "TR.Show.S01E01.1080p"},
					},
				})
			case "torrent-set":
				mu.Lock()
				setCalls++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{"rpc-version": 17}})
			}
		}))
		defer trSrv.Close()

		mgr := downloader.NewMultiManager(trSrv.Client())
		mgr.SetRequiredTags([]string{"MP-NEO"})
		if _, err := mgr.Register(downloader.InstanceConfig{
			Name:    "shared-tr",
			Type:    downloader.TypeTransmission,
			BaseURL: trSrv.URL,
			Default: true,
			Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHTTPClient(torSrv.Client())
		sub := &SubscribeRecord{ID: 201, Name: "TR Show", Type: domain.MediaTypeTV, Season: 1, SavePath: "/downloads/neo/tv"}
		_, derr := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
			Title:     "TR.Show.S01E01.1080p",
			Enclosure: torSrv.URL + "/tr.torrent",
		}, "")
		if !errors.Is(derr, ErrTorrentOwnedByForeignInstance) {
			t.Fatalf("共享 Transmission 外部种子应返回 ErrTorrentOwnedByForeignInstance，实际=%v", derr)
		}
		mu.Lock()
		gotAdd, gotSet := addCalls, setCalls
		mu.Unlock()
		if gotAdd != 0 || gotSet != 0 {
			t.Fatalf("拦截外部 Transmission 种子后不得发送 torrent-add/torrent-set，实际 add=%d set=%d", gotAdd, gotSet)
		}
	})

	// 2. 带 PathMappings 路径映射 + magnet 链接 pre-check
	t.Run("path_mappings_and_magnet_precheck", func(t *testing.T) {
		ownHash := "1234567890abcdef1234567890abcdef12345678"
		foreignHash := "fedcba0987654321fedcba0987654321fedcba09"
		qbSrv, qbState := newIssue193MockQBServer(t, []map[string]any{
			{
				"hash":      ownHash,
				"name":      "Mapped.Own.Show",
				"save_path": "/downloads/neo/tv",
				"tags":      "",
				"state":     "uploading",
				"progress":  1.0,
			},
			{
				"hash":      foreignHash,
				"name":      "Mapped.Foreign.Show",
				"save_path": "/downloads/v3/tv",
				"tags":      "MOVIEPILOT",
				"state":     "uploading",
				"progress":  1.0,
			},
		})
		mgr := downloader.NewMultiManager(qbSrv.Client())
		mgr.SetRequiredTags([]string{"MP-NEO"})
		if _, err := mgr.Register(downloader.InstanceConfig{
			Name:    "mapped-qb",
			Type:    downloader.TypeQBittorrent,
			BaseURL: qbSrv.URL,
			PathMappings: []downloader.PathMapping{
				{RemotePrefix: "/downloads", LocalPrefix: "/mnt/storage/downloads"},
			},
			Default: true,
			Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
		adapter := NewDownloaderDispatcherAdapter(mgr)
		sub := &SubscribeRecord{ID: 202, Name: "Mapped Show", Type: domain.MediaTypeTV, Season: 1, SavePath: "/mnt/storage/downloads/neo/tv"}

		// 外部 magnet：pre-check 直接短路，零 /add 与零 /addTags
		_, errForeign := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
			Title:     "Mapped.Foreign.Show",
			Enclosure: "magnet:?xt=urn:btih:" + strings.ToUpper(foreignHash),
		}, "")
		if !errors.Is(errForeign, ErrTorrentOwnedByForeignInstance) {
			t.Fatalf("magnet 命中外部种子应返回 ErrTorrentOwnedByForeignInstance，实际=%v", errForeign)
		}
		qbState.mu.Lock()
		addCallsAfterForeign := qbState.addCalls
		foreignTags, _ := qbState.torrents[foreignHash]["tags"].(string)
		qbState.mu.Unlock()
		if addCallsAfterForeign != 0 || foreignTags != "MOVIEPILOT" {
			t.Fatalf("magnet 外部种子应零 add 调用且标签不变，add=%d tags=%q", addCallsAfterForeign, foreignTags)
		}

		// 映射路径匹配的同实例 magnet：允许正常接管并追加 MP-NEO
		gotHash, errOwn := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
			Title:     "Mapped.Own.Show",
			Enclosure: "magnet:?xt=urn:btih:" + ownHash,
		}, "")
		if !errors.Is(errOwn, ErrTorrentAlreadyInDownloader) || gotHash != ownHash {
			t.Fatalf("PathMappings 匹配的同实例种子应正常接管，实际 hash=%q err=%v", gotHash, errOwn)
		}
	})

	// 3. Post-add 兜底：无预知 hash 的远程 URL 直推，AddTorrent 返回 AlreadyExists=true 时通过 post-add 核验拦截外部任务
	t.Run("post_add_already_exists_blocks_foreign_mutation", func(t *testing.T) {
		foreignHash := "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
		drv := &issue193PostAddStubDriver{
			returnedHash: foreignHash,
			existing: downloader.TorrentItem{
				Hash:     foreignHash,
				Name:     "Remote.URL.Foreign",
				SavePath: "/downloads/v3/movies",
				Tags:     []string{"MOVIEPILOT", downloader.TransferredTag},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.SetRequiredTags([]string{"MP-NEO"})
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)

		adapter := NewDownloaderDispatcherAdapter(mgr)
		sub := &SubscribeRecord{ID: 203, Name: "Remote Movie", Type: domain.MediaTypeMovie, SavePath: "/downloads/neo/movies"}
		_, derr := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
			Title:     "Remote.URL.Foreign",
			Enclosure: "ftp://example.invalid/direct.torrent",
		}, "")
		if !errors.Is(derr, ErrTorrentOwnedByForeignInstance) {
			t.Fatalf("post-add 发现外部种子应返回 ErrTorrentOwnedByForeignInstance，实际=%v", derr)
		}
		if drv.setTagCalls != 0 || drv.removeTagCalls != 0 {
			t.Fatalf("post-add 拦截外部种子后绝不可修改标签，setTag=%d removeTag=%d", drv.setTagCalls, drv.removeTagCalls)
		}
	})
}

type issue193PostAddStubDriver struct {
	returnedHash   string
	existing       downloader.TorrentItem
	setTagCalls    int
	removeTagCalls int
}

func (d *issue193PostAddStubDriver) Name() string                         { return "qb" }
func (d *issue193PostAddStubDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *issue193PostAddStubDriver) Ping(context.Context) (string, error) { return "5.0", nil }
func (d *issue193PostAddStubDriver) ListTorrents(_ context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	if len(filter.Hashes) == 0 {
		return []downloader.TorrentItem{d.existing}, nil
	}
	for _, h := range filter.Hashes {
		if strings.EqualFold(h, d.existing.Hash) {
			return []downloader.TorrentItem{d.existing}, nil
		}
	}
	return nil, nil
}
func (d *issue193PostAddStubDriver) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{Hash: d.returnedHash, AlreadyExists: true, Name: d.existing.Name}, nil
}
func (d *issue193PostAddStubDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *issue193PostAddStubDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue193PostAddStubDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *issue193PostAddStubDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	d.setTagCalls++
	return nil
}
func (d *issue193PostAddStubDriver) RemoveTorrentTags(context.Context, []string, []string) error {
	d.removeTagCalls++
	return nil
}
func (d *issue193PostAddStubDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue193PostAddStubDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue193PostAddStubDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue193PostAddStubDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *issue193PostAddStubDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue193PostAddStubDriver) Reannounce(context.Context, []string) error { return nil }
