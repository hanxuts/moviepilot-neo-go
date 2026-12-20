package downloader

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func buildV1TorrentForTest(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := BencodeEncode(map[string]any{
		"announce": "https://tracker.example.test/announce",
		"info": map[string]any{
			"length":       int64(1048576),
			"name":         name,
			"piece length": int64(262144),
			"pieces":       strings.Repeat("a", 20),
		},
	})
	if err != nil {
		t.Fatalf("encode v1 torrent: %v", err)
	}
	return raw
}

func buildHybridTorrentForTest(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := BencodeEncode(map[string]any{
		"announce": "https://tracker.example.test/announce",
		"info": map[string]any{
			"file tree": map[string]any{
				name: map[string]any{
					"": map[string]any{
						"length":      int64(2097152),
						"pieces root": strings.Repeat("b", 32),
					},
				},
			},
			"length":       int64(2097152),
			"meta version": int64(2),
			"name":         name,
			"piece length": int64(262144),
			"pieces":       strings.Repeat("c", 20),
		},
	})
	if err != nil {
		t.Fatalf("encode hybrid torrent: %v", err)
	}
	return raw
}

func buildV2OnlyTorrentForTest(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := BencodeEncode(map[string]any{
		"announce": "https://tracker.example.test/announce",
		"info": map[string]any{
			"file tree": map[string]any{
				name: map[string]any{
					"": map[string]any{
						"length":      int64(4194304),
						"pieces root": strings.Repeat("d", 32),
					},
				},
			},
			"meta version": int64(2),
			"name":         name,
			"piece length": int64(262144),
		},
	})
	if err != nil {
		t.Fatalf("encode v2-only torrent: %v", err)
	}
	return raw
}

func TestComputeTorrentInfoHashes_V1_Hybrid_V2(t *testing.T) {
	t.Run("pure v1 torrent", func(t *testing.T) {
		raw := buildV1TorrentForTest(t, "sample-v1.mkv")
		rawInfo, err := ExtractRawInfoBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		sum1 := sha1.Sum(rawInfo)
		wantV1 := hex.EncodeToString(sum1[:])

		hashes, err := ComputeTorrentInfoHashes(raw)
		if err != nil {
			t.Fatalf("ComputeTorrentInfoHashes failed: %v", err)
		}
		if hashes.V1 != wantV1 || hashes.V2Truncated != "" || hashes.V2Full != "" {
			t.Fatalf("纯 v1 解析异常: got=%+v wantV1=%s", hashes, wantV1)
		}
		if got, err := ComputeTorrentInfoHash(raw); err != nil || got != wantV1 {
			t.Fatalf("ComputeTorrentInfoHash 向后兼容异常: got=%q err=%v want=%q", got, err, wantV1)
		}
		if cands := hashes.Candidates(); len(cands) != 1 || cands[0] != wantV1 {
			t.Fatalf("纯 v1 候选列表异常: %v", cands)
		}
	})

	t.Run("BEP-52 hybrid v1+v2 torrent", func(t *testing.T) {
		raw := buildHybridTorrentForTest(t, "sample-hybrid.mkv")
		rawInfo, err := ExtractRawInfoBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		sum1 := sha1.Sum(rawInfo)
		sum2 := sha256.Sum256(rawInfo)
		wantV1 := hex.EncodeToString(sum1[:])
		wantV2Full := hex.EncodeToString(sum2[:])
		wantV2Trunc := wantV2Full[:40]

		hashes, err := ComputeTorrentInfoHashes(raw)
		if err != nil {
			t.Fatalf("ComputeTorrentInfoHashes failed: %v", err)
		}
		if hashes.V1 != wantV1 || hashes.V2Truncated != wantV2Trunc || hashes.V2Full != wantV2Full {
			t.Fatalf("Hybrid 解析异常: got=%+v want=(v1=%s v2t=%s v2f=%s)", hashes, wantV1, wantV2Trunc, wantV2Full)
		}
		if hashes.V1 == hashes.V2Truncated {
			t.Fatalf("测试样本 v1 与 v2 truncated 不应碰撞")
		}
		if got, err := ComputeTorrentInfoHash(raw); err != nil || got != wantV1 {
			t.Fatalf("Hybrid ComputeTorrentInfoHash 应向后兼容返回 v1: got=%q err=%v want=%q", got, err, wantV1)
		}
		if !hashes.Matches(strings.ToUpper(wantV1)) || !hashes.Matches(strings.ToUpper(wantV2Trunc)) || !hashes.Matches(strings.ToUpper(wantV2Full)) {
			t.Fatalf("Hybrid Matches 应同时匹配 v1 / v2 truncated / v2 full")
		}
		if hashes.Matches("0000000000000000000000000000000000000000") {
			t.Fatalf("Hybrid Matches 不应匹配无关 hash")
		}
		if cands := hashes.Candidates(); len(cands) != 3 {
			t.Fatalf("Hybrid 应产出 3 个候选 hash，实际=%v", cands)
		}
	})

	t.Run("pure v2 torrent", func(t *testing.T) {
		raw := buildV2OnlyTorrentForTest(t, "sample-v2.mkv")
		rawInfo, err := ExtractRawInfoBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		sum2 := sha256.Sum256(rawInfo)
		wantV2Full := hex.EncodeToString(sum2[:])
		wantV2Trunc := wantV2Full[:40]

		hashes, err := ComputeTorrentInfoHashes(raw)
		if err != nil {
			t.Fatalf("ComputeTorrentInfoHashes failed: %v", err)
		}
		if hashes.V1 != "" || hashes.V2Truncated != wantV2Trunc || hashes.V2Full != wantV2Full {
			t.Fatalf("纯 v2 解析异常: got=%+v want=(v2t=%s v2f=%s)", hashes, wantV2Trunc, wantV2Full)
		}
		if got, err := ComputeTorrentInfoHash(raw); err != nil || got != wantV2Trunc {
			t.Fatalf("纯 v2 ComputeTorrentInfoHash 应返回 v2 truncated: got=%q err=%v want=%q", got, err, wantV2Trunc)
		}
		if cands := hashes.Candidates(); len(cands) != 2 || cands[0] != wantV2Trunc || cands[1] != wantV2Full {
			t.Fatalf("纯 v2 候选列表异常: %v", cands)
		}
	})

	t.Run("hybrid magnet URI", func(t *testing.T) {
		const (
			v1     = "1111111111111111111111111111111111111111"
			v2Full = "2222222222222222222222222222222222222222333333333333333333333333"
		)
		mag := "magnet:?xt=urn:btih:" + v1 + "&xt=urn:btmh:1220" + v2Full + "&dn=hybrid"
		hashes, err := ExtractMagnetInfoHashes(mag)
		if err != nil {
			t.Fatalf("ExtractMagnetInfoHashes failed: %v", err)
		}
		if hashes.V1 != v1 || hashes.V2Full != v2Full || hashes.V2Truncated != v2Full[:40] {
			t.Fatalf("Hybrid 磁力解析异常: %+v", hashes)
		}
	})
}

func TestQBittorrent5_BEP52HybridAndV2AddConfirm(t *testing.T) {
	ctx := context.Background()

	t.Run("hybrid torrent accepted with v2 truncated added_torrent_ids", func(t *testing.T) {
		raw := buildHybridTorrentForTest(t, "Movie.Hybrid.2026.mkv")
		hashes, err := ComputeTorrentInfoHashes(raw)
		if err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"failure_count":     0,
					"pending_count":     0,
					"success_count":     1,
					"added_torrent_ids": []string{hashes.V2Truncated},
				})
			case "/api/v2/torrents/info":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":        hashes.V2Truncated,
						"infohash_v1": hashes.V1,
						"infohash_v2": hashes.V2Full,
						"name":        "Movie.Hybrid.2026.mkv",
						"state":       "downloading",
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-520", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(ctx, AddOptions{
			TorrentBytes: raw,
			FileName:     "hybrid.torrent",
		})
		if err != nil {
			t.Fatalf("qB 5.2.0 推送 BEP-52 Hybrid 种子不应失败: %v", err)
		}
		if res.Hash != hashes.V2Truncated {
			t.Fatalf("应优先返回 qB 实际索引的 v2 truncated hash=%s，实际=%s (v1=%s)", hashes.V2Truncated, res.Hash, hashes.V1)
		}

		// 验证传入 v1 hash 过滤列表时，也不会因 r.Hash 为 v2 truncated 而被本地误过滤
		items, err := qb.ListTorrents(ctx, ListFilter{Hashes: []string{hashes.V1}})
		if err != nil {
			t.Fatalf("ListTorrents failed: %v", err)
		}
		if len(items) != 1 || items[0].Hash != hashes.V2Truncated {
			t.Fatalf("ListTorrents 按 v1 查询应命中 Hybrid 任务并保留真实索引 hash，实际=%+v", items)
		}
	})

	t.Run("pure v2 torrent accepted with v2 truncated and v2 full", func(t *testing.T) {
		raw := buildV2OnlyTorrentForTest(t, "Movie.V2Only.2026.mkv")
		hashes, err := ComputeTorrentInfoHashes(raw)
		if err != nil {
			t.Fatal(err)
		}

		for _, returnedID := range []string{hashes.V2Truncated, hashes.V2Full} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/auth/login":
					_, _ = w.Write([]byte("Ok."))
				case "/api/v2/torrents/add":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"failure_count":     0,
						"success_count":     1,
						"added_torrent_ids": []string{returnedID},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			qb, err := NewQBittorrentClient(InstanceConfig{
				Name: "qb-v2", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
			}, srv.Client())
			if err != nil {
				srv.Close()
				t.Fatal(err)
			}
			res, err := qb.AddTorrent(ctx, AddOptions{TorrentBytes: raw, FileName: "v2.torrent"})
			srv.Close()
			if err != nil {
				t.Fatalf("纯 v2 种子返回 %s 时应成功，实际 err=%v", returnedID, err)
			}
			if res.Hash != returnedID {
				t.Fatalf("纯 v2 种子应返回 qB 实际 hash %s，实际=%s", returnedID, res.Hash)
			}
		}
	})

	t.Run("hybrid torrent already exists on 409 and returns actual v2 truncated hash", func(t *testing.T) {
		raw := buildHybridTorrentForTest(t, "Movie.Dup.2026.mkv")
		hashes, err := ComputeTorrentInfoHashes(raw)
		if err != nil {
			t.Fatal(err)
		}

		var gotHashesParam string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				http.Error(w, "Conflict", http.StatusConflict)
			case "/api/v2/torrents/info":
				gotHashesParam = r.URL.Query().Get("hashes")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash": hashes.V2Truncated,
						"name": "Movie.Dup.2026.mkv",
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-409", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(ctx, AddOptions{TorrentBytes: raw, FileName: "dup.torrent"})
		if err != nil {
			t.Fatalf("409 已存在 Hybrid 种子应确认成功: %v", err)
		}
		if !res.AlreadyExists || res.Hash != hashes.V2Truncated {
			t.Fatalf("期望 AlreadyExists=true 且 Hash=%s，实际=%+v", hashes.V2Truncated, res)
		}
		if !strings.Contains(gotHashesParam, hashes.V1) || !strings.Contains(gotHashesParam, hashes.V2Truncated) {
			t.Fatalf("队列回查应包含全部候选 hash，实际 hashes=%q", gotHashesParam)
		}
	})

	t.Run("hybrid torrent with plain Ok. resolves actual v2 truncated hash from queue", func(t *testing.T) {
		raw := buildHybridTorrentForTest(t, "Movie.OkPlain.2026.mkv")
		hashes, err := ComputeTorrentInfoHashes(raw)
		if err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"hash": hashes.V2Truncated, "name": "Movie.OkPlain.2026.mkv"},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-ok", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(ctx, AddOptions{TorrentBytes: raw, FileName: "ok.torrent"})
		if err != nil {
			t.Fatalf("Ok. 响应下 Hybrid 种子应成功: %v", err)
		}
		if res.Hash != hashes.V2Truncated {
			t.Fatalf("Ok. 响应下应通过队列回查拿到真实索引 hash=%s，实际=%s", hashes.V2Truncated, res.Hash)
		}
	})

	t.Run("hybrid torrent rejects unrelated added_torrent_ids", func(t *testing.T) {
		raw := buildHybridTorrentForTest(t, "Movie.Mismatch.2026.mkv")
		const unrelated = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"failure_count":     0,
					"success_count":     1,
					"added_torrent_ids": []string{unrelated},
				})
			case "/api/v2/torrents/info":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("[]"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-mismatch", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(ctx, AddOptions{TorrentBytes: raw, FileName: "mismatch.torrent"})
		if err == nil {
			t.Fatalf("返回完全不相关 hash 时必须拦截报错，实际 res=%+v", res)
		}
		if !strings.Contains(err.Error(), "不匹配") {
			t.Fatalf("错误信息应明确指出 hash 不匹配，实际=%v", err)
		}
	})
}
