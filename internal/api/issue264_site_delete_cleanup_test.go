package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func mustReadSiteIDConfig(t *testing.T, database *db.DB, key string) ([]int64, bool) {
	t.Helper()
	raw, ok, err := database.GetConfig(context.Background(), key)
	if err != nil {
		t.Fatalf("GetConfig(%s) 失败: %v", key, err)
	}
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("Marshal(%s) 失败: %v", key, err)
	}
	var ids []int64
	if err := json.Unmarshal(b, &ids); err != nil {
		t.Fatalf("Unmarshal(%s) 失败: raw=%s err=%v", key, string(b), err)
	}
	return ids, true
}

func TestIssue264_DeleteSitePrunesRssAndIndexerSiteIDs(t *testing.T) {
	env := setupGroup5APIServer(t, "", "")
	ctx := context.Background()

	s1, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name: "TestSiteOne", Domain: "tracker-one.example.org", URL: "https://tracker-one.example.org", IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name: "TestSiteTwo", Domain: "tracker-two.example.org", URL: "https://tracker-two.example.org", IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s3, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name: "TestSiteThree", Domain: "tracker-three.example.org", URL: "https://tracker-three.example.org", IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 配置 RssSites=[s1, s2]、IndexerSites=[s1, s2, s3]（并夹杂重复/字符串形式兼容），删掉 s1 后零死 ID 残留
	if err := env.db.SetConfig(ctx, "RssSites", []any{s1.ID, s2.ID, strconv.FormatInt(s1.ID, 10)}); err != nil {
		t.Fatal(err)
	}
	if err := env.db.SetConfig(ctx, "IndexerSites", []any{s1.ID, s2.ID, s3.ID}); err != nil {
		t.Fatal(err)
	}

	resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodDelete, fmt.Sprintf("/api/v1/site/%d", s1.ID), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/site/%d 失败: %d %s", s1.ID, resp.StatusCode, string(body))
	}

	rssIDs, rssOK := mustReadSiteIDConfig(t, env.db, "RssSites")
	if !rssOK || !reflect.DeepEqual(rssIDs, []int64{s2.ID}) {
		t.Fatalf("删站后 RssSites 应为 [%d]，实际 ok=%v ids=%v", s2.ID, rssOK, rssIDs)
	}
	idxIDs, idxOK := mustReadSiteIDConfig(t, env.db, "IndexerSites")
	if !idxOK || !reflect.DeepEqual(idxIDs, []int64{s2.ID, s3.ID}) {
		t.Fatalf("删站后 IndexerSites 应为 [%d %d]，实际 ok=%v ids=%v", s2.ID, s3.ID, idxOK, idxIDs)
	}

	// 2. 重建新站点后，RssSites / IndexerSites 不再引用已删除的旧 ID s1
	recreatedResp, recreatedBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost, "/api/v1/site",
		`{"name":"TestSiteOneReborn","domain":"tracker-one.example.org","url":"https://tracker-one.example.org","is_active":true}`)
	if recreatedResp.StatusCode != http.StatusOK {
		t.Fatalf("重建站点失败: %d %s", recreatedResp.StatusCode, string(recreatedBody))
	}
	for _, key := range []string{"RssSites", "IndexerSites"} {
		ids, ok := mustReadSiteIDConfig(t, env.db, key)
		if !ok {
			t.Fatalf("重建站点后 %s 丢失", key)
		}
		for _, id := range ids {
			if id == s1.ID {
				t.Fatalf("重建站点后 %s 不应再引用已删除旧 ID %d: %v", key, s1.ID, ids)
			}
		}
	}

	// 3. 单站配置 RssSites=[s2]，删掉 s2 后 RssSites 应变为 []（不含死 ID s2）
	if err := env.db.SetConfig(ctx, "RssSites", []any{s2.ID}); err != nil {
		t.Fatal(err)
	}
	resp2, body2 := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodDelete, fmt.Sprintf("/api/v1/site/%d", s2.ID), "")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/site/%d 失败: %d %s", s2.ID, resp2.StatusCode, string(body2))
	}
	rssAfterSingle, rssSingleOK := mustReadSiteIDConfig(t, env.db, "RssSites")
	if !rssSingleOK || len(rssAfterSingle) != 0 {
		t.Fatalf("删掉唯一配置站点后 RssSites 应为空数组 []，实际 ok=%v ids=%v", rssSingleOK, rssAfterSingle)
	}
	idxAfterS2, idxAfterS2OK := mustReadSiteIDConfig(t, env.db, "IndexerSites")
	if !idxAfterS2OK || !reflect.DeepEqual(idxAfterS2, []int64{s3.ID}) {
		t.Fatalf("删掉 s2 后 IndexerSites 应为 [%d]，实际 ok=%v ids=%v", s3.ID, idxAfterS2OK, idxAfterS2)
	}
}

func TestIssue264_DeleteSiteLeavesUnconfiguredRssAndIndexerUnset(t *testing.T) {
	env := setupGroup5APIServer(t, "", "")
	ctx := context.Background()

	s1, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name: "TestSiteUnset", Domain: "pt-center.example.org", URL: "https://pt-center.example.org", IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 确认初始未配置 RssSites / IndexerSites
	for _, key := range []string{"RssSites", "IndexerSites"} {
		if _, ok, err := env.db.GetConfig(ctx, key); err != nil || ok {
			t.Fatalf("初始 %s 应为未配置态，实际 ok=%v err=%v", key, ok, err)
		}
	}

	resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodDelete, fmt.Sprintf("/api/v1/site/%d", s1.ID), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/site/%d 失败: %d %s", s1.ID, resp.StatusCode, string(body))
	}

	// 删站后严禁凭空写入 RssSites / IndexerSites，必须保持未配置态
	for _, key := range []string{"RssSites", "IndexerSites"} {
		if raw, ok, err := env.db.GetConfig(ctx, key); err != nil || ok {
			t.Fatalf("未配置 %s 时删站不应凭空写入配置键，实际 ok=%v raw=%v err=%v", key, ok, raw, err)
		}
	}
}
