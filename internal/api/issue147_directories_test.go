package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestIssue147_DirectoriesLibraryTypeFolderFalseRoundTrip(t *testing.T) {
	srv, _, _, cleanup := newTestServer(t)
	defer cleanup()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 登录获取管理员交互式 JWT
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	loginResp, err := http.Post(ts.URL+"/api/v1/login/access-token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("管理员登录失败: resp=%v err=%v", loginResp, err)
	}
	var loginData struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&loginData); err != nil {
		t.Fatalf("解析登录响应失败: %v", err)
	}
	loginResp.Body.Close()

	doReq := func(method, path string, payload any) *http.Response {
		t.Helper()
		var body *bytes.Reader
		if payload != nil {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("序列化请求失败: %v", err)
			}
			body = bytes.NewReader(raw)
		} else {
			body = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, ts.URL+path, body)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+loginData.AccessToken)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求失败 %s %s: %v", method, path, err)
		}
		return resp
	}

	dirsPayload := []map[string]any{
		{
			"name":                    "通用媒体总库",
			"storage":                 "local",
			"download_path":           "/downloads",
			"priority":                0,
			"monitor_type":            "downloader",
			"transfer_type":           "link",
			"library_storage":         "local",
			"library_path":            "/media",
			"library_type_folder":     true,
			"library_category_folder": true,
			"renaming":                true,
			"scraping":                true,
			"notify":                  true,
		},
		{
			"name":                    "日番专用目录",
			"storage":                 "u115",
			"download_path":           "/云下载",
			"priority":                1,
			"monitor_type":            "downloader",
			"media_type":              "电视剧",
			"media_category":          "日番",
			"transfer_type":           "move",
			"library_storage":         "u115",
			"library_path":            "/media/Anime/日番",
			"library_type_folder":     false,
			"library_category_folder": false,
			"renaming":                true,
			"scraping":                true,
			"notify":                  true,
		},
	}

	saveResp := doReq(http.MethodPost, "/api/v1/system/setting/Directories", dirsPayload)
	if saveResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/system/setting/Directories 失败: status=%d", saveResp.StatusCode)
	}
	saveResp.Body.Close()

	// 1. 单键读取：验证 library_type_folder=false 与 true 均精确保留
	getResp := doReq(http.MethodGet, "/api/v1/system/setting/Directories", nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/system/setting/Directories 失败: status=%d", getResp.StatusCode)
	}
	var singleOut struct {
		Success bool `json:"success"`
		Data    struct {
			Value []map[string]any `json:"value"`
		} `json:"data"`
	}
	if err := json.NewDecoder(getResp.Body).Decode(&singleOut); err != nil {
		t.Fatalf("解析 Directories 响应失败: %v", err)
	}
	getResp.Body.Close()
	if !singleOut.Success || len(singleOut.Data.Value) != 2 {
		t.Fatalf("Directories 返回异常: %+v", singleOut)
	}
	if v, ok := singleOut.Data.Value[0]["library_type_folder"].(bool); !ok || !v {
		t.Fatalf("第 0 条目录应保留 library_type_folder=true，实际=%#v", singleOut.Data.Value[0]["library_type_folder"])
	}
	if v, ok := singleOut.Data.Value[1]["library_type_folder"].(bool); !ok || v {
		t.Fatalf("第 1 条目录应无损保留 library_type_folder=false，实际=%#v", singleOut.Data.Value[1]["library_type_folder"])
	}
	if v, ok := singleOut.Data.Value[1]["library_category_folder"].(bool); !ok || v {
		t.Fatalf("第 1 条目录应无损保留 library_category_folder=false，实际=%#v", singleOut.Data.Value[1]["library_category_folder"])
	}

	// 2. 批量读取接口（SettingsPage 实际使用）：验证同样无损保留 false
	batchResp := doReq(http.MethodGet, "/api/v1/system/settings/batch?keys=Directories", nil)
	if batchResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/system/settings/batch 失败: status=%d", batchResp.StatusCode)
	}
	var batchOut struct {
		Success bool `json:"success"`
		Data    struct {
			Values struct {
				Directories []map[string]any `json:"Directories"`
			} `json:"values"`
		} `json:"data"`
	}
	if err := json.NewDecoder(batchResp.Body).Decode(&batchOut); err != nil {
		t.Fatalf("解析批量配置响应失败: %v", err)
	}
	batchResp.Body.Close()
	if len(batchOut.Data.Values.Directories) != 2 {
		t.Fatalf("批量返回 Directories 长度异常: %+v", batchOut.Data.Values.Directories)
	}
	if v, ok := batchOut.Data.Values.Directories[1]["library_type_folder"].(bool); !ok || v {
		t.Fatalf("批量接口应无损保留 library_type_folder=false，实际=%#v", batchOut.Data.Values.Directories[1]["library_type_folder"])
	}

	// 3. 修改目录别名再次保存后，仍精确保留 library_type_folder=false
	dirsPayload[1]["name"] = "日番专用目录-更新"
	resaveResp := doReq(http.MethodPost, "/api/v1/system/setting/Directories", dirsPayload)
	if resaveResp.StatusCode != http.StatusOK {
		t.Fatalf("再次保存 Directories 失败: status=%d", resaveResp.StatusCode)
	}
	resaveResp.Body.Close()

	getAgainResp := doReq(http.MethodGet, "/api/v1/system/setting/Directories", nil)
	defer getAgainResp.Body.Close()
	var againOut struct {
		Data struct {
			Value []map[string]any `json:"value"`
		} `json:"data"`
	}
	if err := json.NewDecoder(getAgainResp.Body).Decode(&againOut); err != nil {
		t.Fatalf("解析二次读取响应失败: %v", err)
	}
	if v, ok := againOut.Data.Value[1]["library_type_folder"].(bool); !ok || v {
		t.Fatalf("修改其他字段后再次保存，library_type_folder=false 不得丢失或覆写，实际=%#v", againOut.Data.Value[1]["library_type_folder"])
	}
}
