package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPhase3B_HistoryDeleteCompanionCleanup(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	rootTmp := t.TempDir()
	dlRoot := filepath.Join(rootTmp, "downloads")
	libRoot := filepath.Join(rootTmp, "library")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := env.db.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "default",
			"download_path": dlRoot,
			"library_path":  libRoot,
		},
	}); err != nil {
		t.Fatalf("配置 Directories 失败: %v", err)
	}

	mustWrite := func(p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("创建目录失败 %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("写入文件失败 %s: %v", p, err)
		}
	}
	assertGone := func(p string) {
		t.Helper()
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("期望路径已被删除: %s (lstat err=%v)", p, err)
		}
	}
	assertExists := func(p string) {
		t.Helper()
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("期望路径完好保留: %s (lstat err=%v)", p, err)
		}
	}
	insertHistory := func(src, dest string) int64 {
		t.Helper()
		res, err := env.db.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', ?, 'local', 'link', '电影', 'SampleTitle', 95001, ?, '2026-12-20 01:00:00')`,
			src, dest, true)
		if err != nil {
			t.Fatalf("插入整理历史失败: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}

	t.Run("deletedest_cleans_strict_companions_and_preserves_unrelated_files", func(t *testing.T) {
		movieDir := filepath.Join(libRoot, "Movie (2025)")
		mainVideo := filepath.Join(movieDir, "Movie - 1080p.mkv")
		mustWrite(mainVideo, "video")

		shouldDelete := []string{
			filepath.Join(movieDir, "Movie - 1080p.chs.srt"),
			filepath.Join(movieDir, "Movie - 1080p.zh.ass"),
			filepath.Join(movieDir, "Movie - 1080p.srt"),
			filepath.Join(movieDir, "Movie - 1080p.sup"),
			filepath.Join(movieDir, "Movie - 1080p.ssa"),
			filepath.Join(movieDir, "Movie - 1080p.sub"),
			filepath.Join(movieDir, "Movie - 1080p.idx"),
			filepath.Join(movieDir, "Movie - 1080p.vtt"),
			filepath.Join(movieDir, "Movie - 1080p.mka"),
		}
		for _, p := range shouldDelete {
			mustWrite(p, "sub")
		}

		// 易误伤边界文件：连字符/空格拼接、无关字幕、海报、以及同目录另一更长 stem 视频及其伴生字幕
		shouldKeep := []string{
			filepath.Join(movieDir, "Movie - 1080p-part2.srt"),
			filepath.Join(movieDir, "Movie - 1080p (Director Cut).srt"),
			filepath.Join(movieDir, "other.srt"),
			filepath.Join(movieDir, "poster.jpg"),
			filepath.Join(movieDir, "Movie - 1080p.part2.mkv"),
			filepath.Join(movieDir, "Movie - 1080p.part2.chs.srt"),
		}
		for _, p := range shouldKeep {
			mustWrite(p, "keep")
		}

		id := insertHistory(filepath.Join(dlRoot, "missing-src.mkv"), mainVideo)
		resp, body := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id, 10)+"&deletedest=true", env.token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
		}
		var out struct {
			Success bool `json:"success"`
			Data    struct {
				DestDeleted bool `json:"dest_deleted"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode resp: %v", err)
		}
		if !out.Success || !out.Data.DestDeleted {
			t.Fatalf("期望删除成功，实际=%s", string(body))
		}

		assertGone(mainVideo)
		for _, p := range shouldDelete {
			assertGone(p)
		}
		for _, p := range shouldKeep {
			assertExists(p)
		}
		assertExists(movieDir)
	})

	t.Run("deletedest_multi_episode_and_safe_empty_dir_pruning", func(t *testing.T) {
		showDir := filepath.Join(libRoot, "Drama (2025)")
		seasonDir := filepath.Join(showDir, "Season 01")
		ep1 := filepath.Join(seasonDir, "Drama - S01E01.mkv")
		ep1Sub1 := filepath.Join(seasonDir, "Drama - S01E01.chs.srt")
		ep1Sub2 := filepath.Join(seasonDir, "Drama - S01E01.zh.ass")
		ep2 := filepath.Join(seasonDir, "Drama - S01E02.mkv")
		ep2Sub := filepath.Join(seasonDir, "Drama - S01E02.chs.srt")
		for _, p := range []string{ep1, ep1Sub1, ep1Sub2, ep2, ep2Sub} {
			mustWrite(p, "data")
		}

		id1 := insertHistory("", ep1)
		id2 := insertHistory("", ep2)

		// 先删 E01：E01 及其伴生删净，E02 及目录保留
		resp1, body1 := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&deletedest=true", env.token, nil)
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("ep1 status=%d body=%s", resp1.StatusCode, string(body1))
		}
		assertGone(ep1)
		assertGone(ep1Sub1)
		assertGone(ep1Sub2)
		assertExists(ep2)
		assertExists(ep2Sub)
		assertExists(seasonDir)

		// 再删 E02：全部清空后安全回收 Season 01 和 Drama (2025)，绝不触碰 libRoot
		resp2, body2 := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id2, 10)+"&deletedest=true", env.token, nil)
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("ep2 status=%d body=%s", resp2.StatusCode, string(body2))
		}
		assertGone(ep2)
		assertGone(ep2Sub)
		assertGone(seasonDir)
		assertGone(showDir)
		assertExists(libRoot)
	})

	t.Run("deletesrc_cleans_strict_companions_and_empty_subdir", func(t *testing.T) {
		packDir := filepath.Join(dlRoot, "MixedPack")
		srcVideo := filepath.Join(packDir, "Film.2025.1080p.mkv")
		srcSub1 := filepath.Join(packDir, "Film.2025.1080p.chs.srt")
		srcSub2 := filepath.Join(packDir, "Film.2025.1080p.sup")
		srcKeep := filepath.Join(packDir, "Film.2025.1080p-extra.srt")
		for _, p := range []string{srcVideo, srcSub1, srcSub2, srcKeep} {
			mustWrite(p, "src")
		}

		id1 := insertHistory(srcVideo, "")
		resp1, body1 := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&deletesrc=true", env.token, nil)
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("deletesrc mixed status=%d body=%s", resp1.StatusCode, string(body1))
		}
		assertGone(srcVideo)
		assertGone(srcSub1)
		assertGone(srcSub2)
		assertExists(srcKeep)
		assertExists(packDir)

		// 独立单视频源目录删净后，空子目录回收但 dlRoot 完好
		singleDir := filepath.Join(dlRoot, "SingleSrcSubdir")
		srcSingle := filepath.Join(singleDir, "Solo.2025.1080p.mkv")
		srcSingleSub := filepath.Join(singleDir, "Solo.2025.1080p.zh.ass")
		mustWrite(srcSingle, "v")
		mustWrite(srcSingleSub, "s")

		id2 := insertHistory(srcSingle, "")
		resp2, body2 := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id2, 10)+"&deletesrc=true", env.token, nil)
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("deletesrc single status=%d body=%s", resp2.StatusCode, string(body2))
		}
		assertGone(srcSingle)
		assertGone(srcSingleSub)
		assertGone(singleDir)
		assertExists(dlRoot)
	})

	t.Run("deletedest_false_preserves_video_and_companions", func(t *testing.T) {
		keepDir := filepath.Join(libRoot, "KeepMovie (2025)")
		keepVideo := filepath.Join(keepDir, "KeepMovie - 1080p.mkv")
		keepSub := filepath.Join(keepDir, "KeepMovie - 1080p.chs.srt")
		mustWrite(keepVideo, "video")
		mustWrite(keepSub, "sub")

		id := insertHistory("", keepVideo)
		resp, body := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id, 10)+"&deletedest=false", env.token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
		}
		assertExists(keepVideo)
		assertExists(keepSub)
		assertExists(keepDir)
	})

	t.Run("bdmv_directory_delete_behavior_no_regression", func(t *testing.T) {
		bdmvRoot := filepath.Join(libRoot, "BlurayDisc (2025)")
		mustWrite(filepath.Join(bdmvRoot, "BDMV", "index.bdmv"), "idx")
		mustWrite(filepath.Join(bdmvRoot, "BDMV", "STREAM", "00001.m2ts"), "stream")
		siblingSub := filepath.Join(libRoot, "BlurayDisc (2025).chs.srt")
		mustWrite(siblingSub, "should_not_touch_on_dir_delete")

		id := insertHistory("", bdmvRoot)
		resp, body := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id, 10)+"&deletedest=true", env.token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("bdmv status=%d body=%s", resp.StatusCode, string(body))
		}
		assertGone(bdmvRoot)
		assertExists(libRoot)
		assertExists(siblingSub)
	})
}
