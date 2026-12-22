package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubTMDBEpisodesMetadataGateway struct {
	fn func(ctx context.Context, tmdbID int, season *int, language string) (*pluginsdk.TMDBTVEpisodesResponse, error)
}

func (s *stubTMDBEpisodesMetadataGateway) GetTMDB(context.Context, string, int, string) (*pluginsdk.TMDBMetadataResponse, error) {
	return &pluginsdk.TMDBMetadataResponse{MediaType: "tv", TMDBID: 1001, Title: "Starlight"}, nil
}

func (s *stubTMDBEpisodesMetadataGateway) GetTMDBTVEpisodes(ctx context.Context, tmdbID int, season *int, language string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
	if s.fn == nil {
		return nil, ErrMetadataNotFound
	}
	return s.fn(ctx, tmdbID, season, language)
}

type stubDownloadContextGateway struct {
	fn func(ctx context.Context, hash string) (*pluginsdk.DownloadContextResponse, error)
}

func (s *stubDownloadContextGateway) GetDownloadContext(ctx context.Context, hash string) (*pluginsdk.DownloadContextResponse, error) {
	if s.fn == nil {
		return nil, ErrDownloadContextNotFound
	}
	return s.fn(ctx, hash)
}

func registerBridgeTestPlugin(mgr *Manager, id, token string, declared, granted []string) {
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          id,
			Permissions: declared,
		},
		grants: &PluginGrantRecord{
			PluginID: id,
			Granted:  granted,
		},
	}
	mgr.registerPluginToken(mp, token)
}

func TestIssue226_HostBridgeTMDBTVEpisodesAuthValidationAndData(t *testing.T) {
	tmpDir := t.TempDir()
	const leakedKey = "FAKE_TMDB_SECRET_KEY_ABC987654"

	metaStub := &stubTMDBEpisodesMetadataGateway{
		fn: func(_ context.Context, tmdbID int, season *int, language string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
			if tmdbID == 40404 {
				return nil, fmt.Errorf("%w: tv/%d", ErrMetadataNotFound, tmdbID)
			}
			if tmdbID == 50303 {
				return nil, fmt.Errorf("%w: TMDB 未配置", ErrMetadataUnavailable)
			}
			if tmdbID == 50005 {
				// 故意构造含 api_key= 的错误文本，验证宿主错误脱敏防泄露
				return nil, errors.New("upstream fail api_key=" + leakedKey + " token=SECRET_TOK_1")
			}
			if season != nil {
				s := *season
				if s == 0 {
					return &pluginsdk.TMDBTVEpisodesResponse{
						TMDBID:       tmdbID,
						Season:       &s,
						TotalSeasons: 1,
						Seasons: []pluginsdk.TMDBSeasonEpisodes{{
							SeasonNumber: 0,
							Name:         "Specials",
							EpisodeCount: 1,
							Episodes: []pluginsdk.TMDBEpisodeItem{{
								ID:            9000,
								SeasonNumber:  0,
								EpisodeNumber: 1,
								Name:          "OVA 01 (" + language + ")",
								AirDate:       "2025-03-01",
								Runtime:       24,
							}},
						}},
						Episodes: []pluginsdk.TMDBEpisodeItem{{
							ID:            9000,
							SeasonNumber:  0,
							EpisodeNumber: 1,
							Name:          "OVA 01 (" + language + ")",
							AirDate:       "2025-03-01",
							Runtime:       24,
						}},
					}, nil
				}
				return &pluginsdk.TMDBTVEpisodesResponse{
					TMDBID:       tmdbID,
					Season:       &s,
					TotalSeasons: 1,
					Seasons: []pluginsdk.TMDBSeasonEpisodes{{
						SeasonNumber: s,
						Name:         fmt.Sprintf("Season %d", s),
						EpisodeCount: 2,
						Episodes: []pluginsdk.TMDBEpisodeItem{
							{ID: 101, SeasonNumber: s, EpisodeNumber: 1, Name: "Ep 1", AirDate: "2025-01-05", Runtime: 24},
							{ID: 102, SeasonNumber: s, EpisodeNumber: 2, Name: "Ep 2", AirDate: "2025-01-12", Runtime: 24},
						},
					}},
					Episodes: []pluginsdk.TMDBEpisodeItem{
						{ID: 101, SeasonNumber: s, EpisodeNumber: 1, Name: "Ep 1", AirDate: "2025-01-05", Runtime: 24},
						{ID: 102, SeasonNumber: s, EpisodeNumber: 2, Name: "Ep 2", AirDate: "2025-01-12", Runtime: 24},
					},
				}, nil
			}
			// 全剧多季（含 season=0 与 season=1..2；tmdbID=1002 模拟部分季失败夹带上游凭据）
			if tmdbID == 1002 {
				return &pluginsdk.TMDBTVEpisodesResponse{
					TMDBID:       tmdbID,
					Name:         "Starlight",
					TotalSeasons: 2,
					Seasons: []pluginsdk.TMDBSeasonEpisodes{
						{SeasonNumber: 1, EpisodeCount: 1, Episodes: []pluginsdk.TMDBEpisodeItem{{SeasonNumber: 1, EpisodeNumber: 1, Name: "S1E1", AirDate: "2025-01-05"}}},
					},
					Episodes: []pluginsdk.TMDBEpisodeItem{
						{SeasonNumber: 1, EpisodeNumber: 1, Name: "S1E1", AirDate: "2025-01-05"},
					},
					PartialErrors: map[string]string{
						"2": "proxy connect https://u:p@proxy.invalid:8080 failed: api_key=SECRET_PARTIAL_KEY_999",
					},
				}, nil
			}
			// 全剧多季（含 season=0 与 season=1..2）
			return &pluginsdk.TMDBTVEpisodesResponse{
				TMDBID:       tmdbID,
				Name:         "Starlight",
				TotalSeasons: 3,
				Seasons: []pluginsdk.TMDBSeasonEpisodes{
					{SeasonNumber: 0, EpisodeCount: 1, Episodes: []pluginsdk.TMDBEpisodeItem{{SeasonNumber: 0, EpisodeNumber: 1, Name: "OVA"}}},
					{SeasonNumber: 1, EpisodeCount: 1, Episodes: []pluginsdk.TMDBEpisodeItem{{SeasonNumber: 1, EpisodeNumber: 1, Name: "S1E1", AirDate: "2025-01-05"}}},
					{SeasonNumber: 2, EpisodeCount: 1, Episodes: []pluginsdk.TMDBEpisodeItem{{SeasonNumber: 2, EpisodeNumber: 1, Name: "S2E1", AirDate: "2025-04-06"}}},
				},
				Episodes: []pluginsdk.TMDBEpisodeItem{
					{SeasonNumber: 0, EpisodeNumber: 1, Name: "OVA"},
					{SeasonNumber: 1, EpisodeNumber: 1, Name: "S1E1", AirDate: "2025-01-05"},
					{SeasonNumber: 2, EpisodeNumber: 1, Name: "S2E1", AirDate: "2025-04-06"},
				},
			}, nil
		},
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Metadata: metaStub,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureTMDBTVEpisodes) {
		t.Fatalf("expected HostFeatures to contain %q, got %v", pluginsdk.HostFeatureTMDBTVEpisodes, mgr.HostFeatures())
	}

	registerBridgeTestPlugin(mgr, "NoPermPlug", "tok-no-perm", []string{pluginsdk.PermKVRead}, []string{pluginsdk.PermKVRead})
	registerBridgeTestPlugin(mgr, "PendingPermPlug", "tok-pending", []string{pluginsdk.PermMetadataRead}, nil)
	registerBridgeTestPlugin(mgr, "GrantedMetaPlug", "tok-meta-ok", []string{pluginsdk.PermMetadataRead}, []string{pluginsdk.PermMetadataRead})

	handler := mgr.buildHostBridgeHandler()
	doReq := func(method, path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://plugin-host"+path, nil)
		if tok != "" {
			req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. 鉴权校验：无令牌 401、未声明 403、待授权 403
	if rec := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/1001/episodes", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/1001/episodes", "tok-no-perm"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without metadata:read, got %d", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/1001/episodes", "tok-pending"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when metadata:read pending grant, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/host/v1/metadata/tmdb/tv/1001/episodes", "tok-meta-ok"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST, got %d", rec.Code)
	}

	// 2. 参数校验 400
	for _, badPath := range []string{
		"/host/v1/metadata/tmdb/tv/0/episodes",
		"/host/v1/metadata/tmdb/tv/-5/episodes",
		"/host/v1/metadata/tmdb/tv/notanumber/episodes",
		"/host/v1/metadata/tmdb/tv/1001/episodes?season=-1",
		"/host/v1/metadata/tmdb/tv/1001/episodes?season=abc",
		"/host/v1/metadata/tmdb/tv/1001/episodes?season=99999",
	} {
		if rec := doReq(http.MethodGet, badPath, "tok-meta-ok"); rec.Code != http.StatusBadRequest {
			t.Fatalf("path %s expected 400, got %d: %s", badPath, rec.Code, rec.Body.String())
		}
	}

	// 3. 404 / 503 / 500 脱敏错误码
	if rec := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/40404/episodes", "tok-meta-ok"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/50303/episodes", "tok-meta-ok"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
	rec500 := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/50005/episodes", "tok-meta-ok")
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec500.Code)
	}
	if strings.Contains(rec500.Body.String(), leakedKey) || strings.Contains(rec500.Body.String(), "SECRET_TOK_1") {
		t.Fatalf("error response leaked secret: %s", rec500.Body.String())
	}

	// 4. 单季查询（含 season=0 特别篇与可选 language）
	recS0 := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/1001/episodes?season=0&language=ja-JP", "tok-meta-ok")
	if recS0.Code != http.StatusOK {
		t.Fatalf("season=0 expected 200, got %d: %s", recS0.Code, recS0.Body.String())
	}
	var outS0 pluginsdk.TMDBTVEpisodesResponse
	if err := json.Unmarshal(recS0.Body.Bytes(), &outS0); err != nil {
		t.Fatalf("decode season=0 failed: %v", err)
	}
	if outS0.Season == nil || *outS0.Season != 0 || len(outS0.Episodes) != 1 || outS0.Episodes[0].Name != "OVA 01 (ja-JP)" {
		t.Fatalf("unexpected season=0 response: %+v", outS0)
	}

	// 5. 全剧多季查询
	recAll := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/1001/episodes", "tok-meta-ok")
	if recAll.Code != http.StatusOK {
		t.Fatalf("all seasons expected 200, got %d: %s", recAll.Code, recAll.Body.String())
	}
	var outAll pluginsdk.TMDBTVEpisodesResponse
	if err := json.Unmarshal(recAll.Body.Bytes(), &outAll); err != nil {
		t.Fatalf("decode all seasons failed: %v", err)
	}
	if outAll.TMDBID != 1001 || len(outAll.Seasons) != 3 || len(outAll.Episodes) != 3 {
		t.Fatalf("unexpected all seasons response: %+v", outAll)
	}

	// 6. 回归断言：全剧拉取部分季失败的 partial_errors 必须脱敏 api_key= 与代理 user:pass@
	recPartial := doReq(http.MethodGet, "/host/v1/metadata/tmdb/tv/1002/episodes", "tok-meta-ok")
	if recPartial.Code != http.StatusOK {
		t.Fatalf("partial errors case expected 200, got %d: %s", recPartial.Code, recPartial.Body.String())
	}
	rawPartial := recPartial.Body.String()
	for _, forbidden := range []string{"SECRET_PARTIAL_KEY_999", "u:p@proxy.invalid"} {
		if strings.Contains(rawPartial, forbidden) {
			t.Fatalf("partial_errors leaked sensitive credential %q: %s", forbidden, rawPartial)
		}
	}
	var outPartial pluginsdk.TMDBTVEpisodesResponse
	if err := json.Unmarshal(recPartial.Body.Bytes(), &outPartial); err != nil {
		t.Fatalf("decode partial response failed: %v", err)
	}
	if gotErr := outPartial.PartialErrors["2"]; !strings.Contains(gotErr, "https://******@proxy.invalid:8080") || !strings.Contains(gotErr, "api_key=******") {
		t.Fatalf("expected sanitized partial_errors[2], got %q", gotErr)
	}
}

func TestIssue226_HostBridgeDownloadContextAuthValidationAndRedaction(t *testing.T) {
	tmpDir := t.TempDir()
	const sampleHash = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"

	dlCtxStub := &stubDownloadContextGateway{
		fn: func(_ context.Context, hash string) (*pluginsdk.DownloadContextResponse, error) {
			if !strings.EqualFold(hash, sampleHash) {
				return nil, ErrDownloadContextNotFound
			}
			return &pluginsdk.DownloadContextResponse{
				DownloadHash:       sampleHash,
				Title:              "示例番剧",
				Year:               "2025",
				Type:               "电视剧",
				TMDBID:             12345,
				Seasons:            "S01",
				Episodes:           "E13",
				TorrentName:        "[Sub] Sample.Anime.E13 token=TOPSECRET_TITLE_TOKEN",
				TorrentDescription: "第13话 简繁日内封 https://tracker.example.invalid/download.php?id=99&passkey=MY_PASSKEY_999&authkey=MY_AUTH_888 sign=SIG_777 cookie=uid=1;pass=abc",
				Date:               "2025-04-06 20:00:00",
				MediaCategory:      "动漫",
			}, nil
		},
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		DownloadContext: dlCtxStub,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDownloadContext) {
		t.Fatalf("expected HostFeatures to contain %q, got %v", pluginsdk.HostFeatureDownloadContext, mgr.HostFeatures())
	}

	registerBridgeTestPlugin(mgr, "NoDLReadPlug", "tok-no-dl", []string{pluginsdk.PermMetadataRead}, []string{pluginsdk.PermMetadataRead})
	registerBridgeTestPlugin(mgr, "PendingDLReadPlug", "tok-pending-dl", []string{pluginsdk.PermDownloaderRead}, nil)
	registerBridgeTestPlugin(mgr, "GrantedDLReadPlug", "tok-dl-ok", []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})

	handler := mgr.buildHostBridgeHandler()
	doReq := func(method, path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://plugin-host"+path, nil)
		if tok != "" {
			req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. 鉴权严格 401 / 403 / 405
	if rec := doReq(http.MethodGet, "/host/v1/download/context?hash="+sampleHash, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/host/v1/download/context?hash="+sampleHash, "tok-no-dl"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without downloader:read, got %d", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/host/v1/download/context?hash="+sampleHash, "tok-pending-dl"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when downloader:read pending grant, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/host/v1/download/context?hash="+sampleHash, "tok-dl-ok"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST, got %d", rec.Code)
	}

	// 2. 参数校验 400（严禁无 hash 全表导出，拒绝非法字符和超长输入）
	longHash := strings.Repeat("a", 129)
	for _, badPath := range []string{
		"/host/v1/download/context",
		"/host/v1/download/context?hash=",
		"/host/v1/download/context?hash=%20%20",
		"/host/v1/download/context?hash=../etc/passwd",
		"/host/v1/download/context?hash=abc%20def",
		"/host/v1/download/context?hash=abc'OR'1'='1",
		"/host/v1/download/context?hash=" + longHash,
	} {
		if rec := doReq(http.MethodGet, badPath, "tok-dl-ok"); rec.Code != http.StatusBadRequest {
			t.Fatalf("path %s expected 400, got %d: %s", badPath, rec.Code, rec.Body.String())
		}
	}

	// 3. 未命中 404
	if rec := doReq(http.MethodGet, "/host/v1/download/context?hash=deadbeef0000", "tok-dl-ok"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown hash, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. 命中返回脱敏上下文，断言无任何敏感明文、私有下载链接或非白名单键
	rec := doReq(http.MethodGet, "/host/v1/download/context?hash="+sampleHash, "tok-dl-ok")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rawJSON := rec.Body.String()
	for _, forbidden := range []string{
		"TOPSECRET_TITLE_TOKEN",
		"MY_PASSKEY_999",
		"MY_AUTH_888",
		"SIG_777",
		"uid=1",
		"tracker.example.invalid",
		"download.php",
	} {
		if strings.Contains(rawJSON, forbidden) {
			t.Fatalf("response leaked sensitive token/url %q: %s", forbidden, rawJSON)
		}
	}

	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode raw map failed: %v", err)
	}
	for _, bannedKey := range []string{"path", "src", "dest", "downloader", "torrent_site", "torrent_url", "passkey", "cookie", "username", "channel"} {
		if _, exists := decoded[bannedKey]; exists {
			t.Fatalf("response must not contain sensitive key %q: %s", bannedKey, rawJSON)
		}
	}

	var out pluginsdk.DownloadContextResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode DownloadContextResponse failed: %v", err)
	}
	if out.DownloadHash != sampleHash || out.Title != "示例番剧" || out.TMDBID != 12345 || out.Date != "2025-04-06 20:00:00" || out.CreatedAt != "2025-04-06 20:00:00" || out.MediaCategory != "动漫" {
		t.Fatalf("unexpected DownloadContextResponse: %+v", out)
	}
	if !strings.Contains(out.TorrentName, "token=******") {
		t.Fatalf("expected token masked in torrent_name, got %q", out.TorrentName)
	}
	if !strings.Contains(out.TorrentDescription, "[redacted-url]") || !strings.Contains(out.TorrentDescription, "sign=******") || !strings.Contains(out.TorrentDescription, "cookie=******") {
		t.Fatalf("expected url/sign/cookie masked in torrent_description, got %q", out.TorrentDescription)
	}
}

func TestIssue226_HostBridgeUnwiredGatewaysReturn503(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureTMDBTVEpisodes) {
		t.Fatalf("unwired metadata must not advertise %q", pluginsdk.HostFeatureTMDBTVEpisodes)
	}
	if slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDownloadContext) {
		t.Fatalf("unwired download context must not advertise %q", pluginsdk.HostFeatureDownloadContext)
	}

	registerBridgeTestPlugin(mgr, "FullPermPlug", "tok-all",
		[]string{pluginsdk.PermMetadataRead, pluginsdk.PermDownloaderRead},
		[]string{pluginsdk.PermMetadataRead, pluginsdk.PermDownloaderRead},
	)
	handler := mgr.buildHostBridgeHandler()

	req1 := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/metadata/tmdb/tv/1001/episodes", nil)
	req1.Header.Set(pluginsdk.HeaderPluginToken, "tok-all")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unwired metadata, got %d", rec1.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/download/context?hash=abcdef1234", nil)
	req2.Header.Set(pluginsdk.HeaderPluginToken, "tok-all")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unwired download context, got %d", rec2.Code)
	}
}
