package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

// createMinimalBlurayDisc 构造一个刻意缺失多个标准空目录（如 AUXDATA / BACKUP/* / BDJO / JAR / CERTIFICATE）的真实 BDMV 原盘目录。
func createMinimalBlurayDisc(t *testing.T, root string, mainPayload []byte) {
	t.Helper()
	files := map[string][]byte{
		"BDMV/index.bdmv":           []byte("INDX0200"),
		"BDMV/MovieObject.bdmv":     []byte("MOBJ0200"),
		"BDMV/PLAYLIST/00001.mpls":  []byte("MPLS0200"),
		"BDMV/CLIPINF/00001.clpi":   []byte("HDMV0200"),
		"BDMV/STREAM/00001.m2ts":    mainPayload,
		"BDMV/STREAM/00002.m2ts":    []byte("bonus-stream"),
		"BDMV/META/DL/bdmt_eng.xml": []byte("<disclib/>"),
		"ANY!/disc.inf":             []byte("anydvd=1"),
		".DS_Store":                 []byte("junk"),
		"BDMV/STREAM/._00001.m2ts":  []byte("appledouble"),
	}
	for rel, data := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("创建原盘目录失败(%s): %v", rel, err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatalf("写入原盘文件失败(%s): %v", rel, err)
		}
	}
}

func assertBlurayStructureAndStandardDirs(t *testing.T, destRoot string, wantMain []byte) {
	t.Helper()
	if !chain.IsLocalBlurayDir(destRoot) {
		t.Fatalf("目标目录不是有效 BDMV 原盘目录: %s", destRoot)
	}
	// 1. 全部 15 个 Blu-ray 标准目录必须存在
	for _, sub := range chain.StandardBluraySubdirs {
		p := filepath.Join(destRoot, filepath.FromSlash(sub))
		st, err := os.Stat(p)
		if err != nil || !st.IsDir() {
			t.Fatalf("目标原盘缺少 Blu-ray 标准目录 %s: path=%s err=%v", sub, p, err)
		}
	}
	// 2. 原有结构与文件全部原样保留
	wantFiles := map[string][]byte{
		"BDMV/index.bdmv":           []byte("INDX0200"),
		"BDMV/MovieObject.bdmv":     []byte("MOBJ0200"),
		"BDMV/PLAYLIST/00001.mpls":  []byte("MPLS0200"),
		"BDMV/CLIPINF/00001.clpi":   []byte("HDMV0200"),
		"BDMV/STREAM/00001.m2ts":    wantMain,
		"BDMV/STREAM/00002.m2ts":    []byte("bonus-stream"),
		"BDMV/META/DL/bdmt_eng.xml": []byte("<disclib/>"),
		"ANY!/disc.inf":             []byte("anydvd=1"),
	}
	for rel, want := range wantFiles {
		p := filepath.Join(destRoot, filepath.FromSlash(rel))
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("目标原盘缺少保留文件 %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("目标原盘文件内容不一致(%s): got=%q want=%q", rel, got, want)
		}
	}
	// 3. 系统垃圾文件不应被带入目标原盘
	for _, junk := range []string{".DS_Store", "BDMV/STREAM/._00001.m2ts"} {
		if _, err := os.Stat(filepath.Join(destRoot, filepath.FromSlash(junk))); !os.IsNotExist(err) {
			t.Fatalf("系统垃圾文件 %s 不应迁移至目标原盘", junk)
		}
	}
}

// TestBDMVWholeDirTransferAllModesAndStandardDirCompletion 验证：
// 1. link / copy / softlink / move 四种本地模式均整目录保留 BDMV 结构并补齐全部 15 个标准目录；
// 2. link / copy / softlink 严禁污染做种源目录（不在源目录创建缺失的 CERTIFICATE 等文件夹）；
// 3. move 模式迁移后清理空源目录，并在目标补齐全部 15 个标准目录；
// 4. 整理历史正确记录 dir 类型与真实 STREAM 字节数。
func TestBDMVWholeDirTransferAllModesAndStandardDirCompletion(t *testing.T) {
	ctx := context.Background()
	modes := []chain.TransferMode{
		chain.TransferModeLocalLink,
		chain.TransferModeLocalCopy,
		chain.TransferModeLocalSoftlink,
		chain.TransferModeLocalMove,
	}
	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			app, _, _, cleanup := newTestAppAndAuth(t)
			defer cleanup()

			srcDir := filepath.Join(t.TempDir(), "NeZha2.2025.2160p.UHD.BluRay")
			mainBytes := bytes.Repeat([]byte("BDMV-MAIN-STREAM-"), 256)
			createMinimalBlurayDisc(t, srcDir, mainBytes)

			libRoot := filepath.Join(t.TempDir(), "media_lib")
			rel, err := domain.NewMediaRelPath("动画电影/哪吒之魔童闹海 (2025) {tmdb-980477}")
			if err != nil {
				t.Fatal(err)
			}

			out, err := app.TransferChain.Execute(ctx, chain.TransferTask{
				SrcStorage:   "local",
				SrcPath:      srcDir,
				DestStorage:  "local",
				DestRoot:     libRoot,
				MediaRelPath: rel,
				Mode:         mode,
				Media: &domain.MediaInfo{
					Type:     domain.MediaTypeMovie,
					Title:    "哪吒之魔童闹海",
					Year:     "2025",
					TMDBID:   980477,
					Category: "动画电影",
				},
			})
			if err != nil || out == nil || !out.Status {
				t.Fatalf("BDMV 整理失败(mode=%s): out=%+v err=%v", mode, out, err)
			}
			wantDest := filepath.Join(libRoot, "动画电影", "哪吒之魔童闹海 (2025) {tmdb-980477}")
			if filepath.Clean(out.DestPath) != filepath.Clean(wantDest) {
				t.Fatalf("目标目录不符: got=%s want=%s", out.DestPath, wantDest)
			}
			assertBlurayStructureAndStandardDirs(t, wantDest, mainBytes)

			// link/copy/softlink 绝不污染源做种目录；move 移走源目录
			if mode == chain.TransferModeLocalMove {
				if _, err := os.Stat(srcDir); !os.IsNotExist(err) {
					t.Fatalf("move 模式下源原盘目录应已移走: %s", srcDir)
				}
			} else {
				if _, err := os.Stat(filepath.Join(srcDir, "CERTIFICATE")); !os.IsNotExist(err) {
					t.Fatalf("非 move 模式(%s)不应污染源做种目录创建 CERTIFICATE", mode)
				}
				if mode == chain.TransferModeLocalSoftlink {
					fi, lerr := os.Lstat(filepath.Join(wantDest, "BDMV", "STREAM", "00001.m2ts"))
					if lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("softlink 模式下目标文件应为符号链接: %v", lerr)
					}
				}
			}

			// 校验 transferhistory 记录了 dir 类型与真实 STREAM 大小
			hists, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
			if err != nil || total != 1 || len(hists) != 1 {
				t.Fatalf("期望 1 条整理历史，实际 total=%d err=%v", total, err)
			}
			destItem, _ := hists[0].DestFileItem.(map[string]any)
			srcItem, _ := hists[0].SrcFileItem.(map[string]any)
			if destItem["type"] != "dir" || srcItem["type"] != "dir" {
				t.Fatalf("BDMV 整理历史文件项类型应为 dir: src=%+v dest=%+v", hists[0].SrcFileItem, hists[0].DestFileItem)
			}
			wantSize := float64(len(mainBytes) + len("bonus-stream"))
			if gotSize, _ := destItem["size"].(float64); gotSize != wantSize {
				t.Fatalf("BDMV 整理历史体积应统计 STREAM 总大小 %.0f，实际=%v", wantSize, destItem["size"])
			}
		})
	}
}

// TestBDMVMultiDiscMovieAutoTransferAndOverwriteModes 验证：
// 1. 多碟电影 BDMV（Disc 1 / Disc 2）自动整理输出 <电影根目录>/Disc 1 与 Disc 2，各自保留完整结构并补齐 15 个标准目录；
// 2. 目录级 overwrite_mode (never / size / always) 精准生效，覆盖前清理旧目录防止旧 m2ts 残留混杂。
func TestBDMVMultiDiscMovieAutoTransferAndOverwriteModes(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	libRoot := filepath.Join(t.TempDir(), "lib")
	_ = app.DB.SetConfig(ctx, "STORAGE_DIRECTORIES", []map[string]any{
		{"name": "default", "path": libRoot, "library_path": libRoot, "transfer_type": "copy", "enabled": true},
	})
	dlRoot := filepath.Join(t.TempDir(), "dl")

	// 1. 双碟电影 BDMV 自动整理
	packDir := filepath.Join(dlRoot, "Red.Cliff.2008.1080p.BluRay.AVC")
	disc1Bytes := bytes.Repeat([]byte("D1"), 512)
	disc2Bytes := bytes.Repeat([]byte("D2"), 512)
	createMinimalBlurayDisc(t, filepath.Join(packDir, "Disc 1"), disc1Bytes)
	createMinimalBlurayDisc(t, filepath.Join(packDir, "Disc 2"), disc2Bytes)

	hash := "bbbb000000000000000000000000000000000001"
	_, _ = app.DB.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path: "/dl/Red.Cliff.2008.1080p.BluRay.AVC", Type: "电影", Title: "赤壁", Year: "2008", TMDBID: 12289, DownloadHash: hash,
		TorrentName: "Red.Cliff.2008.1080p.BluRay.AVC",
	})
	stubDL := &stubDownloaderDriver{
		name: "qb-bdmv",
		torrents: []downloader.TorrentItem{
			{Hash: hash, Name: "Red.Cliff.2008.1080p.BluRay.AVC", Progress: 100, IsCompleted: true, SavePath: "/dl", ContentPath: "/dl/Red.Cliff.2008.1080p.BluRay.AVC", Tags: []string{"MoviePilot"}},
		},
	}
	app.Downloader.RegisterDriver(downloader.InstanceConfig{
		Name: "qb-bdmv", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
		PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: dlRoot}},
	}, stubDL)

	gw := &offlineMetadataGateway{
		byTMDB: map[int]*domain.MediaInfo{
			12289: {Type: domain.MediaTypeMovie, Title: "赤壁", Year: "2008", TMDBID: 12289, OriginalLanguage: "zh"},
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
		t.Fatalf("多碟电影自动整理失败: %v", err)
	}

	hists, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil || total != 2 {
		t.Fatalf("双碟电影 BDMV 应生成 2 条整盘整理历史，实际 total=%d err=%v", total, err)
	}
	var seenD1, seenD2 bool
	for _, h := range hists {
		if strings.HasSuffix(h.Dest, "/Disc 1") {
			seenD1 = true
			assertBlurayStructureAndStandardDirs(t, h.Dest, disc1Bytes)
		} else if strings.HasSuffix(h.Dest, "/Disc 2") {
			seenD2 = true
			assertBlurayStructureAndStandardDirs(t, h.Dest, disc2Bytes)
		}
	}
	if !seenD1 || !seenD2 {
		t.Fatalf("双碟电影未分别落入 Disc 1 / Disc 2: %+v", hists)
	}

	// 2. 目录级 overwrite_mode 校验 + 覆盖清理旧残余 m2ts
	ovRoot := filepath.Join(t.TempDir(), "ov_lib")
	rel, _ := domain.NewMediaRelPath("外语电影/星际穿越 (2014) {tmdb-157336}")
	destDir := filepath.Join(ovRoot, "外语电影", "星际穿越 (2014) {tmdb-157336}")

	smallSrc := filepath.Join(t.TempDir(), "Interstellar.Small")
	createMinimalBlurayDisc(t, smallSrc, bytes.Repeat([]byte("S"), 256))
	// 先写入一次并在目标放入旧版本独有文件 00099.m2ts
	if _, err := app.TransferChain.Execute(ctx, chain.TransferTask{
		SrcStorage: "local", SrcPath: smallSrc, DestStorage: "local", DestRoot: ovRoot,
		MediaRelPath: rel, Mode: chain.TransferModeLocalCopy,
		Media: &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "星际穿越", Year: "2014", TMDBID: 157336},
	}); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(destDir, "BDMV", "STREAM", "00099.m2ts")
	_ = os.WriteFile(staleFile, []byte("stale"), 0o644)

	bigSrc := filepath.Join(t.TempDir(), "Interstellar.Big")
	bigPayload := bytes.Repeat([]byte("B"), 4096)
	createMinimalBlurayDisc(t, bigSrc, bigPayload)

	// 2a. never -> 跳过，旧文件仍在
	outNever, err := app.TransferChain.Execute(ctx, chain.TransferTask{
		SrcStorage: "local", SrcPath: bigSrc, DestStorage: "local", DestRoot: ovRoot,
		MediaRelPath: rel, Mode: chain.TransferModeLocalCopy, OverwriteMode: "never",
	})
	if err != nil || !outNever.Skipped {
		t.Fatalf("overwrite_mode=never 应跳过已存在的 BDMV 目录: out=%+v err=%v", outNever, err)
	}
	if _, err := os.Stat(staleFile); err != nil {
		t.Fatalf("never 跳过不应删除旧目标文件: %v", err)
	}

	// 2b. size（源 <= 目标）-> 跳过
	outSmaller, err := app.TransferChain.Execute(ctx, chain.TransferTask{
		SrcStorage: "local", SrcPath: smallSrc, DestStorage: "local", DestRoot: ovRoot,
		MediaRelPath: rel, Mode: chain.TransferModeLocalCopy, OverwriteMode: "size",
	})
	if err != nil || !outSmaller.Skipped {
		t.Fatalf("overwrite_mode=size 且源不大于目标时应跳过: out=%+v err=%v", outSmaller, err)
	}

	// 2c. size（源 > 目标）-> 清理旧目录再写入新版，旧 00099.m2ts 不残留，且 15 目录齐全
	outBigger, err := app.TransferChain.Execute(ctx, chain.TransferTask{
		SrcStorage: "local", SrcPath: bigSrc, DestStorage: "local", DestRoot: ovRoot,
		MediaRelPath: rel, Mode: chain.TransferModeLocalCopy, OverwriteMode: "size",
	})
	if err != nil || outBigger.Skipped {
		t.Fatalf("overwrite_mode=size 且源更大时应覆盖: out=%+v err=%v", outBigger, err)
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("覆盖新版 BDMV 后不应残留旧版本的 00099.m2ts")
	}
	assertBlurayStructureAndStandardDirs(t, destDir, bigPayload)
}

// TestBDMVManualTransferPreviewExecuteAndHistoryDelete 验证：
// 1. GET /api/v1/transfer/name 传入 BDMV 原盘或 BDMV/STREAM/00001.m2ts 返回无视频后缀的原盘目录预览；
// 2. POST /api/v1/transfer/manual (dry_run=true) 多选同盘内多个 m2ts 自动去重归位为 1 条整盘目录；
// 3. POST /api/v1/transfer/manual 实际执行后整盘落盘并补齐 15 标准目录；
// 4. DELETE /api/v1/history/transfer?deletedest=true 可安全递归删除已整理的 BDMV 目录。
func TestBDMVManualTransferPreviewExecuteAndHistoryDelete(t *testing.T) {
	app, _, rawAuthReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	authReq := func(method, pathStr string, body any) (int, map[string]any) {
		resp := rawAuthReq(method, pathStr, body)
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	discSrc := filepath.Join(t.TempDir(), "Your.Name.2016.2160p.UHD.BluRay")
	mainBytes := bytes.Repeat([]byte("KIMI"), 512)
	createMinimalBlurayDisc(t, discSrc, mainBytes)
	libRoot := filepath.Join(t.TempDir(), "manual_lib")

	// 1. GET /api/v1/transfer/name 预览
	streamFile := filepath.Join(discSrc, "BDMV", "STREAM", "00001.m2ts")
	code, prevResp := authReq(http.MethodGet, "/api/v1/transfer/name?filename="+url.QueryEscape(streamFile), nil)
	if code != http.StatusOK || prevResp["success"] != true {
		t.Fatalf("BDMV 重命名预览失败: code=%d resp=%+v", code, prevResp)
	}
	prevData, _ := prevResp["data"].(map[string]any)
	prevName, _ := prevData["name"].(string)
	if prevData["is_bluray_dir"] != true || strings.HasSuffix(strings.ToLower(prevName), ".m2ts") || strings.HasSuffix(strings.ToLower(prevName), ".mkv") {
		t.Fatalf("BDMV 预览应返回无视频后缀的原盘目录并标记 is_bluray_dir=true，实际=%+v", prevData)
	}

	// 2. POST /api/v1/transfer/manual dry_run=true 传同盘 2 个 m2ts -> 自动归位去重为 1 个整盘目录
	code, dryResp := authReq(http.MethodPost, "/api/v1/transfer/manual", map[string]any{
		"fileitems": []map[string]any{
			{"storage": "local", "path": filepath.Join(discSrc, "BDMV", "STREAM", "00001.m2ts")},
			{"storage": "local", "path": filepath.Join(discSrc, "BDMV", "STREAM", "00002.m2ts")},
		},
		"dest_root":     libRoot,
		"transfer_type": "copy",
		"dry_run":       true,
	})
	if code != http.StatusOK || dryResp["success"] != true {
		t.Fatalf("BDMV 手动整理 DryRun 失败: code=%d resp=%+v", code, dryResp)
	}
	dryItems, _ := dryResp["data"].(map[string]any)["items"].([]any)
	if len(dryItems) != 1 {
		t.Fatalf("同盘多个 m2ts 应自动归位去重为 1 个整盘目录，实际=%d items=%+v", len(dryItems), dryItems)
	}
	firstDry := dryItems[0].(map[string]any)
	if firstDry["is_bluray_dir"] != true || filepath.Clean(firstDry["src"].(string)) != filepath.Clean(discSrc) {
		t.Fatalf("DryRun 归位路径异常: %+v", firstDry)
	}
	if strings.HasSuffix(strings.ToLower(firstDry["target_path"].(string)), ".m2ts") || strings.HasSuffix(strings.ToLower(firstDry["target_path"].(string)), ".mkv") {
		t.Fatalf("DryRun 目标路径不应含视频扩展名: %+v", firstDry)
	}

	// 3. POST /api/v1/transfer/manual 实际执行（故意传入 BDMV 子目录）
	code, execResp := authReq(http.MethodPost, "/api/v1/transfer/manual", map[string]any{
		"path":          filepath.Join(discSrc, "BDMV"),
		"dest_root":     libRoot,
		"transfer_type": "link",
	})
	if code != http.StatusOK || execResp["success"] != true {
		t.Fatalf("BDMV 手动整理执行失败: code=%d resp=%+v", code, execResp)
	}

	hists, total, err := app.DB.ListTransferHistory(context.Background(), "", nil, 1, 10)
	if err != nil || total != 1 {
		t.Fatalf("手动整理 BDMV 应记录 1 条历史，实际 total=%d err=%v", total, err)
	}
	destDir := hists[0].Dest
	assertBlurayStructureAndStandardDirs(t, destDir, mainBytes)

	// 4. DELETE /api/v1/history/transfer 连带删除目标 BDMV 目录
	code, delResp := authReq(http.MethodDelete, "/api/v1/history/transfer?id="+strconvItoa64(hists[0].ID)+"&deletedest=true", nil)
	if code != http.StatusOK || delResp["success"] != true {
		t.Fatalf("删除整理历史失败: code=%d resp=%+v", code, delResp)
	}
	if _, err := os.Stat(destDir); !os.IsNotExist(err) {
		t.Fatalf("deletedest=true 后目标 BDMV 目录应已被递归删除: %s", destDir)
	}
}

func strconvItoa64(v int64) string {
	return strings.TrimSpace(string(jsonNumber(v)))
}

func jsonNumber(v int64) []byte {
	b, _ := json.Marshal(v)
	return b
}
