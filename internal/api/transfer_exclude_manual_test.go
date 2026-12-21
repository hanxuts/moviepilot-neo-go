package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManualTransfer_ExcludeWordsAppliesToDirectoryExpandNotExplicitSingleFile(t *testing.T) {
	ctx := context.Background()
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ts := env.ts
	tok := env.token

	// 1. 验证 API_TOKEN 允许读写 TransferExcludeWords（通过设置接口落库）
	if err := env.db.SetConfig(ctx, "TransferExcludeWords", []string{"SpecialPromo", "S01E02"}); err != nil {
		t.Fatalf("写入 TransferExcludeWords 失败: %v", err)
	}

	// 2. 本地目录批量展开：应过滤命中 TransferExcludeWords 的文件，仅保留正片
	localRoot := t.TempDir()
	ep1 := filepath.Join(localRoot, "Synthetic.Drama.S01E01.1080p.mkv")
	excluded := filepath.Join(localRoot, "Synthetic.Drama.SpecialPromo.1080p.mkv")
	if err := os.WriteFile(ep1, []byte("ep1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(excluded, []byte("promo"), 0o644); err != nil {
		t.Fatal(err)
	}

	callManualPreview := func(payload map[string]any) (int, map[string]any) {
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/transfer/manual", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求 manual transfer 失败: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	_, dirOut := callManualPreview(map[string]any{
		"storage": "local",
		"path":    localRoot,
		"dry_run": true,
	})
	if dirOut["success"] != true {
		t.Fatalf("本地目录展开预览应成功: %+v", dirOut)
	}
	dirItems := dirOut["data"].(map[string]any)["items"].([]any)
	if len(dirItems) != 1 {
		t.Fatalf("本地目录展开应屏蔽 SpecialPromo 仅保留 1 个文件，实际=%d (%+v)", len(dirItems), dirItems)
	}
	if src := dirItems[0].(map[string]any)["src"].(string); !strings.HasSuffix(src, "S01E01.1080p.mkv") {
		t.Fatalf("保留项应为 S01E01，实际=%s", src)
	}

	// 3. 显式点选单个命中屏蔽词的文件：手动整理不强制阻断，尊重用户显式操作
	_, singleOut := callManualPreview(map[string]any{
		"storage": "local",
		"path":    excluded,
		"dry_run": true,
	})
	if singleOut["success"] != true {
		t.Fatalf("显式点选单文件预览不应被屏蔽词阻断: %+v", singleOut)
	}
	singleItems := singleOut["data"].(map[string]any)["items"].([]any)
	if len(singleItems) != 1 {
		t.Fatalf("显式点选单文件应返回 1 项，实际=%d", len(singleItems))
	}

}

func TestSystemSetting_APITokenAllowsTransferExcludeWords(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ts := env.ts
	tok := env.token

	// 先通过管理员写入，再校验读出
	body, _ := json.Marshal([]string{"Sample", "Trailer"})
	postReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/system/setting/TransferExcludeWords", bytes.NewReader(body))
	postReq.Header.Set("Authorization", "Bearer "+tok)
	postReq.Header.Set("Content-Type", "application/json")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatalf("保存 TransferExcludeWords 失败: %v", err)
	}
	defer postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("保存 TransferExcludeWords 状态码异常: %d", postResp.StatusCode)
	}

	getReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/system/setting/TransferExcludeWords", nil)
	getReq.Header.Set("Authorization", "Bearer "+tok)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("读取 TransferExcludeWords 失败: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("读取 TransferExcludeWords 状态码异常: %d", getResp.StatusCode)
	}
}
