package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostClientLibraryLiteMethods(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "mp-sdk-*")
	if err != nil {
		t.Fatalf("创建短 UDS 临时目录失败: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("监听测试 UDS 失败: %v", err)
	}
	defer ln.Close()

	seasonOne := 1
	epTwo := 2
	const token = "test-library-token"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/library/media", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != token {
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonAuth)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		if q.Get("type") != "tv" || q.Get("query") != "星际" || q.Get("page") != "2" || q.Get("page_size") != "30" {
			t.Errorf("ListLibraryMedia 查询参数不符: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(LibraryMediaPage{
			Items: []LibraryMediaItem{
				{
					MediaID:     "tmdb:tv:1399",
					Type:        "tv",
					Title:       "星际剧集",
					Year:        "2024",
					TMDBID:      1399,
					IMDBID:      "tt1234567",
					PosterURL:   "/poster.jpg",
					BackdropURL: "/backdrop.jpg",
					ArtworkRef:  "/poster.jpg",
					FileCount:   3,
					SeasonCount: 2,
					Seasons:     []int{1, 2},
					UpdatedAt:   "2026-12-10 12:00:00",
				},
			},
			Total:    31,
			Page:     2,
			PageSize: 30,
			HasMore:  false,
			Source:   "transfer_history+mediaserver",
		})
	})

	mux.HandleFunc("/host/v1/library/media/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != token {
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonAuth)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.EscapedPath() != "/host/v1/library/media/tmdb%3Atv%3A1399/targets" &&
			r.URL.Path != "/host/v1/library/media/tmdb:tv:1399/targets" {
			t.Errorf("ListLibraryTargets 路径不符: path=%q escaped=%q", r.URL.Path, r.URL.EscapedPath())
		}
		q := r.URL.Query()
		if q.Get("season") != "1" || q.Get("page") != "1" || q.Get("page_size") != "100" {
			t.Errorf("ListLibraryTargets 查询参数不符: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(LibraryTargetPage{
			MediaID: "tmdb:tv:1399",
			Items: []LibraryTargetItem{
				{
					FileID:     "file:0123456789abcdef",
					Storage:    "u115",
					Path:       "/cloud/tv/Show/Season 01/S01E02.mkv",
					PickCode:   "pc_demo_123",
					FileName:   "S01E02.mkv",
					Size:       102400,
					Season:     &seasonOne,
					Episode:    &epTwo,
					TransferID: 42,
					IsSTRM:     false,
					UpdatedAt:  "2026-12-10 12:00:00",
				},
			},
			Total:    1,
			Page:     1,
			PageSize: 100,
			HasMore:  false,
		})
	})

	mux.HandleFunc("/host/v1/library/artwork/resolve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req ResolveLibraryArtworkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(req.ArtworkRef, "http://127.0.0.1") {
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonPolicy)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "SSRF 策略拦截"})
			return
		}
		if req.ArtworkRef == "" {
			_ = json.NewEncoder(w).Encode(ResolveLibraryArtworkResponse{URL: ""})
			return
		}
		_ = json.NewEncoder(w).Encode(ResolveLibraryArtworkResponse{
			URL:       "/api/v1/plugin/artwork?token=signed-demo",
			ExpiresAt: 1800000000,
		})
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := NewHostClient(sockPath, token)
	ctx := context.Background()

	// 1. 媒体分页编解码
	mediaPage, err := cli.ListLibraryMedia(ctx, LibraryMediaQuery{
		Type:     "tv",
		Query:    "星际",
		Page:     2,
		PageSize: 30,
	})
	if err != nil {
		t.Fatalf("ListLibraryMedia 失败: %v", err)
	}
	if mediaPage.Total != 31 || len(mediaPage.Items) != 1 || mediaPage.Items[0].MediaID != "tmdb:tv:1399" || mediaPage.Source == "" {
		t.Fatalf("ListLibraryMedia 返回异常: %+v", mediaPage)
	}

	// 2. 作品文件目标编解码（含空 media_id 客户端前置校验）
	if _, err := cli.ListLibraryTargets(ctx, LibraryTargetQuery{}); err == nil {
		t.Fatal("期望空 media_id 报错")
	}
	targets, err := cli.ListLibraryTargets(ctx, LibraryTargetQuery{
		MediaID:  "tmdb:tv:1399",
		Season:   &seasonOne,
		Page:     1,
		PageSize: 100,
	})
	if err != nil {
		t.Fatalf("ListLibraryTargets 失败: %v", err)
	}
	if targets.Total != 1 || len(targets.Items) != 1 || targets.Items[0].PickCode != "pc_demo_123" || *targets.Items[0].Episode != 2 {
		t.Fatalf("ListLibraryTargets 返回异常: %+v", targets)
	}

	// 3. 封面解析（正常、空引用、安全策略拒绝）
	art, err := cli.ResolveLibraryArtwork(ctx, ResolveLibraryArtworkRequest{ArtworkRef: "/poster.jpg", Width: 500})
	if err != nil || art.URL != "/api/v1/plugin/artwork?token=signed-demo" || art.ExpiresAt != 1800000000 {
		t.Fatalf("ResolveLibraryArtwork 返回异常: %+v, err=%v", art, err)
	}
	emptyArt, err := cli.ResolveLibraryArtwork(ctx, ResolveLibraryArtworkRequest{})
	if err != nil || emptyArt.URL != "" {
		t.Fatalf("空引用应返回空 URL: %+v, err=%v", emptyArt, err)
	}
	_, policyErr := cli.ResolveLibraryArtwork(ctx, ResolveLibraryArtworkRequest{ArtworkRef: "http://127.0.0.1/secret.jpg"})
	if !errors.Is(policyErr, ErrPolicyBlocked) || !errors.Is(policyErr, ErrForbidden) {
		t.Fatalf("期望策略拦截返回 ErrPolicyBlocked/ErrForbidden，实际: %v", policyErr)
	}
}
