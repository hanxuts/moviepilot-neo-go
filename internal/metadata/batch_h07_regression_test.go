package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBatchH07_DownloadImageAtomicRejectsOversized15MiB(t *testing.T) {
	ctx := context.Background()
	const limit = 15 << 20
	oversized := bytes.Repeat([]byte{0xAB}, limit+1024)
	validJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0xFF, 0xD9}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oversized-known":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(oversized)
		case "/oversized-chunked":
			w.Header().Set("Content-Type", "image/jpeg")
			// Flusher 强制走 chunked 传输（无 Content-Length），验证 LimitReader(maxBytes+1) 精准拦截
			if fl, ok := w.(http.Flusher); ok {
				_, _ = w.Write(oversized[:4096])
				fl.Flush()
				_, _ = w.Write(oversized[4096:])
				return
			}
			_, _ = w.Write(oversized)
		case "/valid":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(validJPG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	scraper := NewLocalScraper(LocalScraperDeps{HTTPClient: srv.Client()})
	dir := t.TempDir()

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "known_content_length", path: "/oversized-known"},
		{name: "chunked_no_content_length", path: "/oversized-chunked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(dir, tc.name+".jpg")
			err := scraper.downloadImageAtomic(ctx, srv.URL+tc.path, dst)
			if err == nil {
				t.Fatalf("超 15MiB 图片必须返回错误拒绝截断落盘")
			}
			if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
				t.Fatalf("超限图片不应落盘，但目标文件存在: %s (statErr=%v)", dst, statErr)
			}
		})
	}

	okDst := filepath.Join(dir, "valid.jpg")
	if err := scraper.downloadImageAtomic(ctx, srv.URL+"/valid", okDst); err != nil {
		t.Fatalf("合法图片下载失败: %v", err)
	}
	got, err := os.ReadFile(okDst)
	if err != nil || !bytes.Equal(got, validJPG) {
		t.Fatalf("合法图片落盘内容不符: err=%v len=%d", err, len(got))
	}
}

func TestBatchH07_AtomicWriteScrapeFileLongName(t *testing.T) {
	dir := t.TempDir()
	for _, baseName := range []string{
		strings.Repeat("a", 234) + ".nfo",       // 238B
		strings.Repeat("b", 230) + "-thumb.jpg", // 240B
	} {
		target := filepath.Join(dir, baseName)
		payload := []byte("<movie><title>Sample</title></movie>")
		if err := atomicWriteScrapeFile(target, payload, 0o644); err != nil {
			t.Fatalf("atomicWriteScrapeFile(%dB) 失败: %v", len(baseName), err)
		}
		got, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("读取写入结果失败: err=%v got=%q", err, string(got))
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir 失败: %v", err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".mp-tmp-") {
			t.Fatalf("目录残留临时文件: %s", ent.Name())
		}
	}
}

func TestBatchH07_ScrapeLocalMediaPreservesPartialSwitches(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0xFF, 0xD9}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(fakeJPG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "SampleMovie (2024).mkv")
	if err := os.WriteFile(videoPath, []byte("mock-video"), 0o644); err != nil {
		t.Fatalf("写入测试视频失败: %v", err)
	}

	scraper := NewLocalScraper(LocalScraperDeps{HTTPClient: srv.Client()})
	report, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: videoPath,
		Media: &domain.MediaInfo{
			Type:         domain.MediaTypeMovie,
			Title:        "SampleMovie",
			Year:         "2024",
			TMDBID:       10001,
			Overview:     "A sample movie overview.",
			PosterPath:   srv.URL + "/poster.jpg",
			BackdropPath: srv.URL + "/backdrop.jpg",
		},
		// 仅显式禁用 MoviePoster，三个 *NFO 开关均留空
		Switches: ScrapingSwitches{
			MoviePoster: ScrapingPolicySkip,
		},
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia 失败: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "SampleMovie (2024).nfo")); err != nil {
		t.Fatalf("未显式设置的 MovieNFO 应默认 missingOnly 并落盘: %v (report=%+v)", err, report)
	}
	if _, err := os.Stat(filepath.Join(dir, "poster.jpg")); !os.IsNotExist(err) {
		t.Fatalf("显式 MoviePoster=skip 不得被覆盖下载，但 poster.jpg 已落盘")
	}
	if _, err := os.Stat(filepath.Join(dir, "fanart.jpg")); err != nil {
		t.Fatalf("未显式设置的 MovieBackdrop 应默认 missingOnly 并落盘: %v", err)
	}
}

func TestBatchH07_EpisodeGroupCalendarSortsByOrder(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/episode_group/eg-unsorted" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"groups": []map[string]any{
				{
					"order": 2,
					"name":  "Season 2",
					"episodes": []map[string]any{
						{"id": 202, "order": 1, "name": "S2E2"},
						{"id": 201, "order": 0, "name": "S2E1"},
					},
				},
				{
					"order": 1,
					"name":  "Season 1",
					"episodes": []map[string]any{
						{"id": 103, "order": 2, "name": "S1E3"},
						{"id": 101, "order": 0, "name": "S1E1"},
						{"id": 102, "order": 1, "name": "S1E2"},
					},
				},
			},
		})
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})
	eps, err := cli.GetEpisodeGroupCalendar(ctx, "eg-unsorted")
	if err != nil {
		t.Fatalf("GetEpisodeGroupCalendar 失败: %v", err)
	}
	want := []struct {
		id     int
		season int
		ep     int
		absIdx int
		name   string
	}{
		{101, 1, 1, 1, "S1E1"},
		{102, 1, 2, 2, "S1E2"},
		{103, 1, 3, 3, "S1E3"},
		{201, 2, 1, 4, "S2E1"},
		{202, 2, 2, 5, "S2E2"},
	}
	if len(eps) != len(want) {
		t.Fatalf("len(eps)=%d, want %d: %+v", len(eps), len(want), eps)
	}
	for i, w := range want {
		got := eps[i]
		if got.TMDBID != w.id || got.Season != w.season || got.Episode != w.ep || got.AbsoluteIndex != w.absIdx || got.Name != w.name {
			t.Fatalf("eps[%d] = {ID:%d S%dE%d Abs:%d Name:%q}, want {ID:%d S%dE%d Abs:%d Name:%q}",
				i, got.TMDBID, got.Season, got.Episode, got.AbsoluteIndex, got.Name,
				w.id, w.season, w.ep, w.absIdx, w.name)
		}
	}
}
