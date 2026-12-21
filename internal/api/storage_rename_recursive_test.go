package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStorageRename_RecursiveAutoRenameDirFilesAndSubtitles(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	mediaRoot := filepath.Join(t.TempDir(), "media")
	if err := os.MkdirAll(mediaRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := env.db.SetConfig(ctx, "Directories", []map[string]any{{
		"name":            "本地媒体库",
		"storage":         "local",
		"library_storage": "local",
		"download_path":   filepath.Join(env.configDir, "downloads"),
		"library_path":    mediaRoot,
		"enabled":         true,
	}}); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(mediaRoot, "[ToonsHub] Ghost Meets Gal")
	seasonDir := filepath.Join(srcDir, "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ep1 := filepath.Join(srcDir, "[ToonsHub] Ghost Meets Gal - S01E01 [1080p WEB-DL].mkv")
	ep1Sub := filepath.Join(srcDir, "[ToonsHub] Ghost Meets Gal - S01E01 [1080p WEB-DL].zh.ass")
	ep2 := filepath.Join(seasonDir, "[ToonsHub] Ghost Meets Gal - S01E02 [1080p WEB-DL].mkv")
	ep2Sub := filepath.Join(seasonDir, "[ToonsHub] Ghost Meets Gal - S01E02 [1080p WEB-DL].srt")
	for _, f := range []string{ep1, ep1Sub, ep2, ep2Sub} {
		if err := os.WriteFile(f, []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 重命名文件夹并勾选 recursive=true：目录本身改名 + 目录内两集视频与两个伴生字幕均同步自动重命名
	resp, raw := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/storage/rename", env.token, map[string]any{
		"storage":   "local",
		"path":      srcDir,
		"type":      "dir",
		"new_name":  "Ghost Meets Gal (2026)",
		"recursive": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("递归重命名接口失败: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var out struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			DirRenamed       bool `json:"dir_renamed"`
			RenamedFiles     int  `json:"renamed_files"`
			RenamedSubtitles int  `json:"renamed_subtitles"`
			SkippedFiles     int  `json:"skipped_files"`
			FailedFiles      int  `json:"failed_files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析响应失败: %v body=%s", err, string(raw))
	}
	if !out.Success || !out.Data.DirRenamed || out.Data.RenamedFiles != 2 || out.Data.RenamedSubtitles != 2 {
		t.Fatalf("递归重命名汇总不符合预期: %+v raw=%s", out, string(raw))
	}

	dstDir := filepath.Join(mediaRoot, "Ghost Meets Gal (2026)")
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatalf("读取新目录失败: %v", err)
	}
	var foundVideo, foundAss bool
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".mkv") && strings.Contains(name, "S01E01") && !strings.Contains(name, "[ToonsHub]") {
			foundVideo = true
		}
		if strings.HasSuffix(name, ".zh.ass") && strings.Contains(name, "S01E01") && !strings.Contains(name, "[ToonsHub]") {
			foundAss = true
		}
	}
	if !foundVideo || !foundAss {
		t.Fatalf("根目录内视频或 .zh.ass 伴生字幕未按模板重命名: entries=%v", entries)
	}

	seasonEntries, err := os.ReadDir(filepath.Join(dstDir, "Season 1"))
	if err != nil {
		t.Fatalf("读取 Season 1 子目录失败: %v", err)
	}
	var foundSubVideo, foundSrt bool
	for _, e := range seasonEntries {
		name := e.Name()
		if strings.HasSuffix(name, ".mkv") && strings.Contains(name, "S01E02") && !strings.Contains(name, "[ToonsHub]") {
			foundSubVideo = true
		}
		if strings.HasSuffix(name, ".srt") && strings.Contains(name, "S01E02") && !strings.Contains(name, "[ToonsHub]") {
			foundSrt = true
		}
	}
	if !foundSubVideo || !foundSrt {
		t.Fatalf("子目录 Season 1 内视频或 .srt 伴生字幕未按模板重命名: entries=%v", seasonEntries)
	}

	// 2. 不改目录名，仅勾选 recursive=true 再次执行应全部识别为同名跳过（幂等、不覆盖、不报错）
	resp2, raw2 := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/storage/rename", env.token, map[string]any{
		"storage":   "local",
		"path":      dstDir,
		"type":      "dir",
		"new_name":  "Ghost Meets Gal (2026)",
		"recursive": true,
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("同名目录递归重命名失败: status=%d body=%s", resp2.StatusCode, string(raw2))
	}
	var out2 struct {
		Success bool `json:"success"`
		Data    struct {
			DirRenamed   bool `json:"dir_renamed"`
			RenamedFiles int  `json:"renamed_files"`
			SkippedFiles int  `json:"skipped_files"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw2, &out2)
	if !out2.Success || out2.Data.DirRenamed || out2.Data.RenamedFiles != 0 || out2.Data.SkippedFiles != 2 {
		t.Fatalf("二次幂等执行应跳过 2 个已规范命名视频，实际=%+v raw=%s", out2, string(raw2))
	}
}
