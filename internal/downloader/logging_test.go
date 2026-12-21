package downloader

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type stubDriver struct {
	name       string
	pingErr    error
	addErr     error
	setTagsErr error
}

func (d *stubDriver) Name() string { return d.name }
func (d *stubDriver) Type() string { return TypeQBittorrent }
func (d *stubDriver) Ping(context.Context) (string, error) {
	if d.pingErr != nil {
		return "", d.pingErr
	}
	return "v5.0", nil
}
func (d *stubDriver) ListTorrents(context.Context, ListFilter) ([]TorrentItem, error) {
	return nil, nil
}
func (d *stubDriver) AddTorrent(context.Context, AddOptions) (*AddResult, error) {
	if d.addErr != nil {
		return nil, d.addErr
	}
	return &AddResult{Hash: "0123456789abcdef0123456789abcdef01234567", Name: "TestMovie"}, nil
}
func (d *stubDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *stubDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *stubDriver) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*DeleteResult, error) {
	return &DeleteResult{DeletedCount: len(hashes), RemovedDirs: 1}, nil
}
func (d *stubDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return d.setTagsErr
}
func (d *stubDriver) SetTorrentCategory(context.Context, []string, string) error { return nil }
func (d *stubDriver) SetSpeedLimit(context.Context, SpeedLimit) error            { return nil }
func (d *stubDriver) GetTransferStats(context.Context) (*TransferStats, error) {
	return &TransferStats{}, nil
}
func (d *stubDriver) GetTorrentFiles(context.Context, string) ([]TorrentFile, error) { return nil, nil }
func (d *stubDriver) SetWantedFiles(context.Context, string, []int, []int) error     { return nil }
func (d *stubDriver) Reannounce(context.Context, []string) error                     { return nil }

func TestDownloaderStructuredLoggingAndSecretSafety(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	mgr := NewMultiManager(nil)
	mgr.SetLogger(logMgr.Logger(domain.ScopeDownload))

	drvRaw := &stubDriver{
		name:    "qB-Main",
		pingErr: &DriverError{Driver: TypeQBittorrent, Message: "qBittorrent 登录失败: Fails.", StatusCode: http.StatusForbidden},
	}
	mgr.RegisterDriver(InstanceConfig{Name: "qB-Main", Type: TypeQBittorrent, Password: "super_secret_qb_password"}, drvRaw)

	drv, err := mgr.Get("qB-Main")
	if err != nil {
		t.Fatal(err)
	}
	ctx := logging.WithTraceID(context.Background(), "trace-dl-001")

	_, _ = drv.Ping(ctx)
	_ = drv.StartTorrents(ctx, []string{"0123456789abcdef0123456789abcdef01234567"})
	_ = drv.StopTorrents(ctx, []string{"0123456789abcdef0123456789abcdef01234567"})
	_, _ = drv.RemoveTorrents(ctx, []string{"0123456789abcdef0123456789abcdef01234567"}, true)

	// AddTorrent 成功应提级为 INFO，带上标题/hash/保存路径/标签且绝不泄露 Cookie
	_, _ = drv.AddTorrent(ctx, AddOptions{
		FileName: "Movie.torrent",
		SavePath: "/downloads/movies",
		Category: "电影",
		Tags:     []string{"MOVIEPILOT", "PT"},
		Cookie:   "UID=secret_cookie_val",
	})
	dlLimit := int64(2048)
	ulLimit := int64(512)
	_ = drv.SetSpeedLimit(ctx, SpeedLimit{DownloadKBps: &dlLimit, UploadKBps: &ulLimit})
	_ = drv.SetTorrentTags(ctx, []string{"0123456789abcdef0123456789abcdef01234567"}, []string{"已整理"}, true)
	_ = drv.SetTorrentCategory(ctx, []string{"0123456789abcdef0123456789abcdef01234567"}, "剧集")

	drvRaw.setTagsErr = &DriverError{Driver: TypeQBittorrent, Message: "连接失败", StatusCode: http.StatusBadGateway}
	_ = drv.SetTorrentTags(ctx, []string{"0123456789abcdef0123456789abcdef01234567"}, []string{"失败标签"}, false)

	res, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeDownload, Limit: 30})
	var hasAuthWarn, hasAdd, hasStart, hasStop, hasDelete, hasSpeed, hasTagsInfo, hasTagsWarn, hasCategory bool
	for _, rec := range res.Items {
		if strings.Contains(rec.Message, "super_secret_qb_password") || strings.Contains(rec.Message, "secret_cookie_val") {
			t.Fatalf("下载器日志发生敏感信息泄露: %+v", rec)
		}
		if rec.TraceID != "trace-dl-001" {
			t.Fatalf("下载器日志未透传 trace_id: %q", rec.TraceID)
		}
		if rec.Level == "WARN" && rec.Fields["reason"] == "auth_failed" {
			hasAuthWarn = true
		}
		if rec.Level == "INFO" && rec.Fields["action"] == "add" &&
			rec.Fields["title"] == "TestMovie" &&
			rec.Fields["save_path"] == "/downloads/movies" &&
			rec.Fields["tags"] == "MOVIEPILOT,PT" &&
			rec.Fields["hash"] == "0123456789abcdef0123456789abcdef01234567" {
			hasAdd = true
		}
		if rec.Level == "INFO" && rec.Fields["action"] == "start" {
			hasStart = true
		}
		if rec.Level == "INFO" && rec.Fields["action"] == "stop" {
			hasStop = true
		}
		if rec.Level == "INFO" && rec.Fields["action"] == "delete" && rec.Fields["delete_files"] == true {
			hasDelete = true
		}
		if rec.Level == "INFO" && rec.Fields["action"] == "speed_limit" &&
			rec.Fields["download_kbps"] != nil && rec.Fields["upload_kbps"] != nil {
			hasSpeed = true
		}
		if rec.Level == "INFO" && rec.Fields["action"] == "set_tags" && rec.Fields["tags"] == "已整理" {
			hasTagsInfo = true
		}
		if rec.Level == "WARN" && rec.Fields["action"] == "set_tags" && rec.Fields["reason"] == "connect_failed" {
			hasTagsWarn = true
		}
		if rec.Level == "INFO" && rec.Fields["action"] == "set_category" && rec.Fields["category"] == "剧集" {
			hasCategory = true
		}
	}
	if !hasAuthWarn || !hasAdd || !hasStart || !hasStop || !hasDelete || !hasSpeed || !hasTagsInfo || !hasTagsWarn || !hasCategory {
		t.Fatalf("下载器日志覆盖不足: auth=%v add=%v start=%v stop=%v delete=%v speed=%v tagsInfo=%v tagsWarn=%v cat=%v items=%+v",
			hasAuthWarn, hasAdd, hasStart, hasStop, hasDelete, hasSpeed, hasTagsInfo, hasTagsWarn, hasCategory, res.Items)
	}
}
