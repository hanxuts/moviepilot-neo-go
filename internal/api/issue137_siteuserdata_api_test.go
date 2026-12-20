package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestIssue137SiteUserDataLatestAPIContract(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	// 1. 空表返回 HTTP 200 与空 JSON 数组 []
	respEmpty, bodyEmpty := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/site/userdata/latest", env.token, nil)
	if respEmpty.StatusCode != http.StatusOK {
		t.Fatalf("空表期望 200，实际=%d body=%s", respEmpty.StatusCode, string(bodyEmpty))
	}
	if strings.TrimSpace(string(bodyEmpty)) != "[]" {
		t.Fatalf("空表期望返回 []，实际=%s", string(bodyEmpty))
	}

	// 2. 写入整型 userid、空字符串 userid 与 NULL userid 记录，验证返回 JSON 契约中 userid 均为 string
	if _, err := env.db.Exec(ctx, `
		INSERT INTO siteuserdata (domain, name, username, userid, user_level, join_at, upload, download, ratio, seeding_info, err_msg, updated_day, updated_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"site1.example.com", "TestSite1", "alice", int64(5432109876), "Elite", "2024-06-01", 4096.0, 1024.0, 4.0, `{"0":[2,4096]}`, "", "2026-12-19", "10:00:00",
	); err != nil {
		t.Fatalf("插入整型 userid 测试行失败: %v", err)
	}
	if _, err := env.db.Exec(ctx, `
		INSERT INTO siteuserdata (domain, name, username, userid, user_level, join_at, upload, download, ratio, err_msg, updated_day, updated_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"site2.example.com", "TestSite2", "bob", "", "User", "", 1024.0, 256.0, 4.0, "", "2026-12-19", "09:30:00",
	); err != nil {
		t.Fatalf("插入空串 userid 测试行失败: %v", err)
	}
	if _, err := env.db.Exec(ctx, `
		INSERT INTO siteuserdata (domain, name, username, userid, user_level, join_at, upload, download, ratio, err_msg, updated_day, updated_time)
		VALUES (?, ?, ?, NULL, ?, NULL, ?, ?, ?, NULL, ?, ?)`,
		"site3.example.com", "TestSite3", "carol", "VIP", 2048.0, 512.0, 4.0, "2026-12-19", "09:00:00",
	); err != nil {
		t.Fatalf("插入 NULL userid 测试行失败: %v", err)
	}

	resp, body := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/site/userdata/latest", env.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("期望 200，实际=%d body=%s", resp.StatusCode, string(body))
	}

	var items []map[string]any
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("解码响应 JSON 失败: %v body=%s", err, string(body))
	}
	if len(items) != 3 {
		t.Fatalf("期望 3 条站点快照，实际=%d body=%s", len(items), string(body))
	}

	byDomain := make(map[string]map[string]any, len(items))
	for _, it := range items {
		dom, _ := it["domain"].(string)
		byDomain[dom] = it
		if _, isStr := it["userid"].(string); !isStr {
			t.Fatalf("站点 %s 的 userid 字段必须为 JSON string，实际=%#v", dom, it["userid"])
		}
	}
	if got := byDomain["site1.example.com"]["userid"]; got != "5432109876" {
		t.Fatalf("site1.example.com userid 期望 \"5432109876\"，实际=%#v", got)
	}
	if got := byDomain["site2.example.com"]["userid"]; got != "" {
		t.Fatalf("site2.example.com userid 期望空串，实际=%#v", got)
	}
	if got := byDomain["site3.example.com"]["userid"]; got != "" {
		t.Fatalf("site3.example.com userid 期望空串，实际=%#v", got)
	}
}
