package indexer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestMTorrentUserDataEnrichment_PeerStatusSeedingSizeAndRoleMapping(t *testing.T) {
	oldRetry, oldPage := mtorrentRateLimitRetryDelay, mtorrentSeedingPageDelay
	mtorrentRateLimitRetryDelay = 0
	mtorrentSeedingPageDelay = 0
	t.Cleanup(func() {
		mtorrentRateLimitRetryDelay = oldRetry
		mtorrentSeedingPageDelay = oldPage
	})

	var profileHits, peerStatusHits, listHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "mt-test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/member/profile":
			profileHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": map[string]any{
					"id":       "123456",
					"username": "mteam_tester",
					"role":     "9",
					"memberStatus": map[string]any{
						"createdDate": "2023-12-12 11:02:18",
					},
					"memberCount": map[string]any{
						"uploaded":   "82013210015748",
						"downloaded": "3737940776728",
						"bonus":      "1104660.2",
						"shareRate":  "21.941",
					},
				},
			})
		case "/api/tracker/myPeerStatus":
			n := peerStatusHits.Add(1)
			// 首次模拟 M-Team 限流码 4，验证自动退避重试一次
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "4", "message": "請求過於頻繁"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": map[string]any{
					"seeder":  "23",
					"leecher": "2",
				},
			})
		case "/api/member/getUserTorrentList":
			listHits.Add(1)
			var req struct {
				UserID     any    `json:"userid"`
				Type       string `json:"type"`
				PageNumber int    `json:"pageNumber"`
				PageSize   int    `json:"pageSize"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if req.Type != "SEEDING" {
				http.Error(w, "unexpected type", http.StatusBadRequest)
				return
			}
			if req.PageNumber == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "0",
					"data": map[string]any{
						"pageNumber": "1",
						"pageSize":   "200",
						"total":      "23",
						"totalPages": "2",
						"data": []map[string]any{
							{"torrent": map[string]any{"size": "10737418240", "status": map[string]any{"seeders": "15"}}},
							{"torrent": map[string]any{"size": "21474836480", "status": map[string]any{"seeders": "8"}}},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": map[string]any{
					"pageNumber": "2",
					"pageSize":   "200",
					"total":      "23",
					"totalPages": "2",
					"data": []map[string]any{
						{"torrent": map[string]any{"size": "5368709120", "source": "4"}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "m-team.test",
			Name:   "馒头测试",
			Schema: "MTorrent",
			APIURL: srv.URL + "/api",
		},
		Runtime: RuntimeSiteConfig{
			Domain: "m-team.test",
			Name:   "馒头测试",
			APIKey: "mt-test-key",
		},
	}

	ude := NewUserDataEngine(srv.Client())

	// 1. 完整刷新应补全做种数(23)、下载中(2)、保种体积(35 GiB)、等级名称(Nexus Master)与入站时间
	ud, err := ude.FetchAndParseWithClient(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchAndParseWithClient 失败: %v", err)
	}
	if ud.Seeding != 23 || ud.Leeching != 2 {
		t.Fatalf("做种/下载数不符: got=(%d,%d) want=(23,2)", ud.Seeding, ud.Leeching)
	}
	wantSize := int64(10737418240 + 21474836480 + 5368709120)
	if ud.SeedingSize != wantSize {
		t.Fatalf("保种体积不符: got=%d want=%d", ud.SeedingSize, wantSize)
	}
	if len(ud.SeedingInfo) != 3 {
		t.Fatalf("做种明细条目数不符: got=%d want=3", len(ud.SeedingInfo))
	}
	if ud.UserLevel != "Nexus Master" {
		t.Fatalf("role=9 应映射为 Nexus Master，实际=%q", ud.UserLevel)
	}
	if ud.JoinAt != "2023-12-12 11:02:18" {
		t.Fatalf("memberStatus.createdDate 解析失败，实际=%q", ud.JoinAt)
	}
	if peerStatusHits.Load() != 2 || listHits.Load() != 2 {
		t.Fatalf("预期 myPeerStatus 重试后共 2 次、做种列表分页共 2 次，实际=(%d,%d)", peerStatusHits.Load(), listHits.Load())
	}

	// 2. 测活探针模式应仅调用 /member/profile，不触发次级做种接口（保持低延迟与防限流）
	beforePeer := peerStatusHits.Load()
	beforeList := listHits.Load()
	probeUD, err := ude.FetchAndParseProbeWithClient(context.Background(), srv.Client(), site, false)
	if err != nil || probeUD == nil || probeUD.Username != "mteam_tester" {
		t.Fatalf("测活探针失败: ud=%+v err=%v", probeUD, err)
	}
	if peerStatusHits.Load() != beforePeer || listHits.Load() != beforeList {
		t.Fatalf("测活探针不应触发做种次级请求: peerDelta=%d listDelta=%d", peerStatusHits.Load()-beforePeer, listHits.Load()-beforeList)
	}
}

func TestMTorrentUserDataEnrichment_FallbackWhenPeerStatusFails(t *testing.T) {
	oldRetry, oldPage := mtorrentRateLimitRetryDelay, mtorrentSeedingPageDelay
	mtorrentRateLimitRetryDelay = 0
	mtorrentSeedingPageDelay = 0
	t.Cleanup(func() {
		mtorrentRateLimitRetryDelay = oldRetry
		mtorrentSeedingPageDelay = oldPage
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/member/profile":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": map[string]any{
					"id":          "777",
					"username":    "fallback_user",
					"roleName":    "Extreme User",
					"createdDate": "2024-01-01 00:00:00",
					"memberCount": map[string]any{
						"uploaded":   "1000000",
						"downloaded": "100000",
						"bonus":      "500",
						"shareRate":  "10",
					},
				},
			})
		case "/api/tracker/myPeerStatus":
			http.Error(w, "upstream error", http.StatusBadGateway)
		case "/api/member/getUserTorrentList":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": map[string]any{
					"total":      "23",
					"totalPages": "1",
					"data": []map[string]any{
						{"torrent": map[string]any{"size": "1048576", "status": map[string]any{"seeders": "5"}}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "m-team.test", Name: "馒头兜底", Schema: "MTorrent", APIURL: srv.URL + "/api"},
		Runtime: RuntimeSiteConfig{Domain: "m-team.test", Name: "馒头兜底", APIKey: "k"},
	}
	ude := NewUserDataEngine(srv.Client())
	ud, err := ude.FetchAndParseWithClient(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("myPeerStatus 失败时不应阻断主资料刷新: %v", err)
	}
	if ud.Seeding != 23 || ud.SeedingSize != 1048576 || ud.UserLevel != "Extreme User" {
		t.Fatalf("兜底结果异常: seeding=%d size=%d level=%q", ud.Seeding, ud.SeedingSize, ud.UserLevel)
	}
}
