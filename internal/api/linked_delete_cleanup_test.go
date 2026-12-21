package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type failingListStubDownloader struct {
	*issue158StubDownloader
	listErr error
}

func (f *failingListStubDownloader) ListTorrents(ctx context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.issue158StubDownloader.ListTorrents(ctx, filter)
}

func mustWriteAPITestFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func newLinkedDeleteAPITestEnv(t *testing.T) (
	ctx context.Context,
	database *db.DB,
	ts *httptest.Server,
	token string,
	dlRoot string,
	libRoot string,
	strmRoot string,
	stubDL *failingListStubDownloader,
	cleanup func(),
) {
	t.Helper()
	ctx = context.Background()
	cfgTmp := t.TempDir()
	mediaTmp := t.TempDir()
	dlRoot = filepath.Join(mediaTmp, "downloads")
	libRoot = filepath.Join(mediaTmp, "library")
	strmRoot = filepath.Join(mediaTmp, "strm")
	for _, d := range []string{dlRoot, libRoot, strmRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3879,
		ConfigDir:                cfgTmp,
		LogDir:                   filepath.Join(cfgTmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(cfgTmp, "linked_del.db"),
		DBWALEnable:              true,
		SecretKey:                "linked_del_secret_001",
		ResourceSecretKey:        "linked_del_res_001",
		APIToken:                 "linked_del_api_001",
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
	}
	var err error
	database, err = db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "MainRule",
			"download_path": dlRoot,
			"library_path":  libRoot,
			"transfer_type": "move",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir": strmRoot,
	}); err != nil {
		t.Fatal(err)
	}

	stubDL = &failingListStubDownloader{
		issue158StubDownloader: &issue158StubDownloader{
			name:  "qb-main",
			files: make(map[string][]downloader.TorrentFile),
		},
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, stubDL)

	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{LocalRoot: libRoot, CloudRoot: "/media", StrmRoot: strmRoot},
		Store:           database,
		RedirectBaseURL: "http://127.0.0.1:3879",
	})
	strmWriter.SetPathGuard([]string{strmRoot}, []string{cfgTmp}, []string{boot.DBSQLitePath})

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{"file_id": "fid_del_01"}})
	}))
	cli115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: mock115.URL,
		WebAPIBaseURL:  mock115.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "test-token"},
		APIQPS:         100,
	})

	srv := api.NewServer(api.Dependencies{
		DB:              database,
		Config:          cfgMgr,
		Auth:            authSvc,
		Logs:            logMgr,
		Downloader:      dlMgr,
		Cloud115:        cli115,
		StrmWriter:      strmWriter,
		DefaultStrmRoot: strmRoot,
	})
	ts = httptest.NewServer(srv.Handler())
	token = loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)
	cleanup = func() {
		ts.Close()
		cli115.Close()
		mock115.Close()
		_ = logMgr.Close(ctx)
		_ = database.Close()
	}
	return
}

func TestHistoryDeleteDest_LocalVideoBDMVAndStrmCascade(t *testing.T) {
	ctx, database, ts, token, _, libRoot, strmRoot, _, cleanup := newLinkedDeleteAPITestEnv(t)
	defer cleanup()

	// 1. 本地两季剧集：删光 S01 保留 S02 与剧集共享元数据，删光 S02 后级联回收剧集目录
	showDir := filepath.Join(libRoot, "Cascade Drama (2025)")
	s1Dir := filepath.Join(showDir, "Season 01")
	s2Dir := filepath.Join(showDir, "Season 02")

	s1Video := filepath.Join(s1Dir, "Cascade Drama - S01E01.mkv")
	s1NFO := filepath.Join(s1Dir, "Cascade Drama - S01E01.nfo")
	s1Thumb := filepath.Join(s1Dir, "Cascade Drama - S01E01-thumb.jpg")
	s1MI := filepath.Join(s1Dir, "Cascade Drama - S01E01-mediainfo.json")
	s1Sub := filepath.Join(s1Dir, "Cascade Drama - S01E01.zh-cn.ass")
	s2Video := filepath.Join(s2Dir, "Cascade Drama - S02E01.mkv")
	s2NFO := filepath.Join(s2Dir, "Cascade Drama - S02E01.nfo")
	tvshowNFO := filepath.Join(showDir, "tvshow.nfo")
	showPoster := filepath.Join(showDir, "poster.jpg")

	for p, c := range map[string]string{
		s1Video:                             "v1",
		s1NFO:                               "<ep1/>",
		s1Thumb:                             "thumb1",
		s1MI:                                "{}",
		s1Sub:                               "sub1",
		filepath.Join(s1Dir, "season.nfo"):  "<s1/>",
		filepath.Join(s1Dir, ".DS_Store"):   "ds",
		s2Video:                             "v2",
		s2NFO:                               "<ep2/>",
		filepath.Join(s2Dir, "season.nfo"):  "<s2/>",
		tvshowNFO:                           "<tvshow/>",
		showPoster:                          "poster",
		filepath.Join(showDir, "logo.png"):  "logo",
	} {
		mustWriteAPITestFile(t, p, c)
	}

	r1, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES ('/src/e1.mkv', 'local', ?, 'local', 'move', '电视剧', 'Cascade Drama', 3001, ?, '2026-12-20 12:00:00')`, s1Video, true)
	if err != nil {
		t.Fatal(err)
	}
	id1, _ := r1.LastInsertId()

	r2, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES ('/src/e2.mkv', 'local', ?, 'local', 'move', '电视剧', 'Cascade Drama', 3001, ?, '2026-12-20 12:01:00')`, s2Video, true)
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := r2.LastInsertId()

	// 删 S01E01
	_, body1 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&deletedest=true", token, nil)
	var res1 struct{ Success bool `json:"success"` }
	_ = json.Unmarshal(body1, &res1)
	if !res1.Success {
		t.Fatalf("删 S01E01 应成功: %s", string(body1))
	}
	if _, err := os.Stat(s1Dir); !os.IsNotExist(err) {
		t.Fatalf("S01 全部伴生与孤立目录应已回收: %v", err)
	}
	for _, keep := range []string{tvshowNFO, showPoster, s2Video} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("S02 仍存活时不得误删 %s: %v", keep, err)
		}
	}

	// 再删 S02E01 → 级联清净剧集目录并止步 libRoot
	_, body2 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id2, 10)+"&deletedest=true", token, nil)
	var res2 struct{ Success bool `json:"success"` }
	_ = json.Unmarshal(body2, &res2)
	if !res2.Success {
		t.Fatalf("删 S02E01 应成功: %s", string(body2))
	}
	if _, err := os.Stat(showDir); !os.IsNotExist(err) {
		t.Fatalf("删光全部季后剧集根目录应已回收: %v", err)
	}
	if _, err := os.Stat(libRoot); err != nil {
		t.Fatalf("媒体库根目录绝不可被删除: %v", err)
	}

	// 2. 本地 BDMV 原盘目录删除后，父级孤立电影/剧集目录正常回收
	bdShowDir := filepath.Join(libRoot, "BDMV Movie (2025)")
	bdDiscDir := filepath.Join(bdShowDir, "Disc 01")
	mustWriteAPITestFile(t, filepath.Join(bdDiscDir, "BDMV", "STREAM", "00001.m2ts"), "stream")
	mustWriteAPITestFile(t, filepath.Join(bdShowDir, "movie.nfo"), "<movie/>")
	mustWriteAPITestFile(t, filepath.Join(bdShowDir, "poster.jpg"), "poster")

	rBD, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES ('/src/bd', 'local', ?, 'local', 'move', '电影', 'BDMV Movie', 3002, ?, '2026-12-20 12:02:00')`, bdDiscDir, true)
	if err != nil {
		t.Fatal(err)
	}
	idBD, _ := rBD.LastInsertId()
	_, bodyBD := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idBD, 10)+"&deletedest=true", token, nil)
	var resBD struct{ Success bool `json:"success"` }
	_ = json.Unmarshal(bodyBD, &resBD)
	if !resBD.Success {
		t.Fatalf("删 BDMV 历史记录应成功: %s", string(bodyBD))
	}
	if _, err := os.Stat(bdShowDir); !os.IsNotExist(err) {
		t.Fatalf("BDMV 删完后孤立父目录应已回收: %v", err)
	}

	// 3. 云端(u115) + .strm 勾选 delete_dest=true：删云端 + 删 .strm + 清理同 stem 字幕/刮削伴生 + 级联回收孤立季/剧集目录
	strmShowDir := filepath.Join(strmRoot, "Cloud Drama (2025)")
	strmSeasonDir := filepath.Join(strmShowDir, "Season 01")
	strmFile := filepath.Join(strmSeasonDir, "Cloud Drama - S01E01.strm")
	mustWriteAPITestFile(t, strmFile, "http://127.0.0.1:3879/redirect/demo.mkv")
	mustWriteAPITestFile(t, filepath.Join(strmSeasonDir, "Cloud Drama - S01E01.nfo"), "<ep/>")
	mustWriteAPITestFile(t, filepath.Join(strmSeasonDir, "Cloud Drama - S01E01-thumb.jpg"), "thumb")
	mustWriteAPITestFile(t, filepath.Join(strmSeasonDir, "Cloud Drama - S01E01-mediainfo.json"), "{}")
	mustWriteAPITestFile(t, filepath.Join(strmSeasonDir, "Cloud Drama - S01E01.zh.ass"), "ass")
	mustWriteAPITestFile(t, filepath.Join(strmSeasonDir, "season.nfo"), "<s1/>")
	mustWriteAPITestFile(t, filepath.Join(strmShowDir, "tvshow.nfo"), "<tvshow/>")
	mustWriteAPITestFile(t, filepath.Join(strmShowDir, "poster.jpg"), "poster")

	rStrm, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES ('/src/c.mkv', 'local', '/media/Cloud Drama (2025)/Season 01/Cloud Drama - S01E01.mkv', 'u115', 'upload_115', '电视剧', 'Cloud Drama', 3003, ?, '2026-12-20 12:03:00')`, true)
	if err != nil {
		t.Fatal(err)
	}
	idStrm, _ := rStrm.LastInsertId()
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		TransferID:   &idStrm,
		StrmPath:     strmFile,
		MediaRelPath: "Cloud Drama (2025)/Season 01/Cloud Drama - S01E01.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid_del_01",
		CloudPath:    "/media/Cloud Drama (2025)/Season 01/Cloud Drama - S01E01.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	_, bodyStrm := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idStrm, 10)+"&deletedest=true", token, nil)
	var resStrm struct{ Success bool `json:"success"` }
	_ = json.Unmarshal(bodyStrm, &resStrm)
	if !resStrm.Success {
		t.Fatalf("删云端+STRM 历史记录应成功: %s", string(bodyStrm))
	}
	if _, err := os.Stat(strmShowDir); !os.IsNotExist(err) {
		t.Fatalf("云端+STRM 及其全套同 stem 伴生与孤立目录应已回收: %v", err)
	}
	if _, err := os.Stat(strmRoot); err != nil {
		t.Fatalf("STRM 根目录绝不可被删除: %v", err)
	}

	// 4. 媒体库目录存在用户未知 .pdf 时 Fail-Closed 拒绝清空目录与未知文件
	pdfDir := filepath.Join(libRoot, "Manual PDF Movie (2025)")
	pdfVideo := filepath.Join(pdfDir, "Manual PDF Movie (2025).mkv")
	userPDF := filepath.Join(pdfDir, "artbook.pdf")
	mustWriteAPITestFile(t, pdfVideo, "v")
	mustWriteAPITestFile(t, userPDF, "pdf")
	mustWriteAPITestFile(t, filepath.Join(pdfDir, "movie.nfo"), "<movie/>")
	rPDF, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES ('/src/p.mkv', 'local', ?, 'local', 'move', '电影', 'Manual PDF Movie', 3004, ?, '2026-12-20 12:04:00')`, pdfVideo, true)
	if err != nil {
		t.Fatal(err)
	}
	idPDF, _ := rPDF.LastInsertId()
	_, _ = doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idPDF, 10)+"&deletedest=true", token, nil)
	if _, err := os.Stat(userPDF); err != nil {
		t.Fatalf("媒体库内用户未知 .pdf 绝不可被误删: %v", err)
	}
}

func TestHistoryDeleteSrc_HarmlessRemnantsBDMVAndFailClosedGuards(t *testing.T) {
	ctx, database, ts, token, dlRoot, _, _, stubDL, cleanup := newLinkedDeleteAPITestEnv(t)
	defer cleanup()

	// 1. 源视频已不在 + 种子已提前移除 + 残留无害 PT 杂项(.txt/.nfo/.html/Sample/Subs) → 干净回收目录
	remnantDir := filepath.Join(dlRoot, "Remnant.Show.S01E01")
	missingSrc := filepath.Join(remnantDir, "Remnant.Show.S01E01.mkv")
	mustWriteAPITestFile(t, filepath.Join(remnantDir, "README.txt"), "txt")
	mustWriteAPITestFile(t, filepath.Join(remnantDir, "release.nfo"), "nfo")
	mustWriteAPITestFile(t, filepath.Join(remnantDir, "info.html"), "<html/>")
	mustWriteAPITestFile(t, filepath.Join(remnantDir, "Sample", "sample.mkv"), "sample")
	mustWriteAPITestFile(t, filepath.Join(remnantDir, "Subs", "orphan.srt"), "srt")

	r1, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', '/lib/e1.mkv', 'local', 'move', '电视剧', 'Remnant Show', 4001, ?, '2026-12-20 12:10:00')`, missingSrc, true)
	if err != nil {
		t.Fatal(err)
	}
	id1, _ := r1.LastInsertId()
	_, body1 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&deletesrc=true", token, nil)
	var out1 struct{ Success bool `json:"success"` }
	_ = json.Unmarshal(body1, &out1)
	if !out1.Success {
		t.Fatalf("delete_src 应成功: %s", string(body1))
	}
	if _, err := os.Stat(remnantDir); !os.IsNotExist(err) {
		t.Fatalf("残留无害 PT 杂项的源目录应已回收: %v", err)
	}
	if _, err := os.Stat(dlRoot); err != nil {
		t.Fatalf("下载根目录绝不可被删除: %v", err)
	}

	// 2. 本地 BDMV 源目录 delete_src=true 删除后，父级残留 .txt/.nfo 的包装目录正常回收
	bdWrapDir := filepath.Join(dlRoot, "BDMV.Pack.2025")
	bdDiscDir := filepath.Join(bdWrapDir, "Disc01")
	mustWriteAPITestFile(t, filepath.Join(bdDiscDir, "BDMV", "STREAM", "00001.m2ts"), "stream")
	mustWriteAPITestFile(t, filepath.Join(bdWrapDir, "README.txt"), "txt")
	rBD, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', '/lib/bd', 'local', 'move', '电影', 'BDMV Pack', 4002, ?, '2026-12-20 12:11:00')`, bdDiscDir, true)
	if err != nil {
		t.Fatal(err)
	}
	idBD, _ := rBD.LastInsertId()
	_, bodyBD := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idBD, 10)+"&deletesrc=true", token, nil)
	var outBD struct{ Success bool `json:"success"` }
	_ = json.Unmarshal(bodyBD, &outBD)
	if !outBD.Success {
		t.Fatalf("BDMV delete_src 应成功: %s", string(bodyBD))
	}
	if _, err := os.Stat(bdWrapDir); !os.IsNotExist(err) {
		t.Fatalf("BDMV 源目录删完后孤立父目录应已回收: %v", err)
	}

	// 3. 源目录存在未知 .zip 时 Fail-Closed 保护不动
	zipDir := filepath.Join(dlRoot, "KeepZip.Show.S01E01")
	zipSrc := filepath.Join(zipDir, "KeepZip.Show.S01E01.mkv")
	userZip := filepath.Join(zipDir, "manual_backup.zip")
	mustWriteAPITestFile(t, zipSrc, "v")
	mustWriteAPITestFile(t, userZip, "zip")
	rZip, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', '/lib/z.mkv', 'local', 'copy', '电视剧', 'KeepZip', 4003, ?, '2026-12-20 12:12:00')`, zipSrc, true)
	if err != nil {
		t.Fatal(err)
	}
	idZip, _ := rZip.LastInsertId()
	_, _ = doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idZip, 10)+"&deletesrc=true", token, nil)
	if _, err := os.Stat(userZip); err != nil {
		t.Fatalf("未知 .zip 绝不可被误删: %v", err)
	}

	// 4. 下载器查询异常时 Fail-Closed 保留源目录不清空杂项
	errDir := filepath.Join(dlRoot, "GuardErr.Show.S01E01")
	errSrc := filepath.Join(errDir, "GuardErr.Show.S01E01.mkv")
	errTxt := filepath.Join(errDir, "README.txt")
	mustWriteAPITestFile(t, errTxt, "txt")
	stubDL.listErr = errors.New("downloader offline")
	defer func() { stubDL.listErr = nil }()

	rErr, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', '/lib/err.mkv', 'local', 'move', '电视剧', 'GuardErr', 4004, ?, ?, '2026-12-20 12:13:00')`, errSrc, strings.Repeat("9", 40), true)
	if err != nil {
		t.Fatal(err)
	}
	idErr, _ := rErr.LastInsertId()
	_, _ = doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idErr, 10)+"&deletesrc=true", token, nil)
	if _, err := os.Stat(errTxt); err != nil {
		t.Fatalf("下载器查询异常时必须 Fail-Closed 保留源目录与文件: %v", err)
	}
}
