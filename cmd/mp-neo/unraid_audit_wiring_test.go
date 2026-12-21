package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestResourceSecretKeyDeterministicAndDirectoryMultiCategoryMatching(t *testing.T) {
	ctx := context.Background()

	// 1. 验证未设置 RESOURCE_SECRET_KEY 时，基于持久化 SECRET_KEY 跨重启确定性派生，防止 .strm 签名 403
	cfgDir := t.TempDir()
	envPath := filepath.Join(cfgDir, "app.env")
	if err := os.WriteFile(envPath, []byte("SECRET_KEY=stable_unraid_secret_key_for_test_12345678\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", cfgDir)
	t.Setenv("SECRET_KEY", "")
	t.Setenv("RESOURCE_SECRET_KEY", "")

	boot1, err := config.LoadBootstrap(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	boot2, err := config.LoadBootstrap(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	if boot1.ResourceSecretKey == "" || boot1.ResourceSecretKey != boot2.ResourceSecretKey {
		t.Fatalf("ResourceSecretKey 未基于 SECRET_KEY 确定性派生: k1=%q k2=%q", boot1.ResourceSecretKey, boot2.ResourceSecretKey)
	}

	// 2. 验证多条规则共享 download_path 时按 media_type + media_category 精准匹配
	dbPath := filepath.Join(cfgDir, "dir_match.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	dirs := []map[string]any{
		{"name": "日番", "priority": 0, "download_path": "/media/Raw/Anime", "media_type": "电视剧", "media_category": "日番", "library_storage": "u115", "library_path": "/media/Anime/日番/", "monitor_type": "downloader"},
		{"name": "国漫", "priority": 1, "download_path": "/media/Raw/Anime", "media_type": "电视剧", "media_category": "国漫", "library_storage": "u115", "library_path": "/media/Anime/国漫/", "monitor_type": "downloader"},
		{"name": "剧集", "priority": 3, "download_path": "/media/Raw/Series", "media_type": "电视剧", "media_category": "", "library_storage": "u115", "library_path": "/media/Series/", "monitor_type": "downloader"},
		{"name": "电影", "priority": 4, "download_path": "/media/Raw/Movie", "media_type": "电影", "media_category": "", "library_storage": "u115", "library_path": "/media/Movie/", "monitor_type": "downloader"},
		{"name": "BT-Anime", "priority": 5, "download_path": "/Seed/BT", "media_type": "电视剧", "media_category": "日番", "library_storage": "u115", "library_path": "/media/Anime/日番/", "monitor_type": "downloader"},
		{"name": "BT-Movie", "priority": 6, "download_path": "/Seed/BT", "media_type": "电影", "media_category": "", "library_storage": "u115", "library_path": "/media/Movie/", "monitor_type": "downloader"},
	}
	if err := database.SetConfig(ctx, "Directories", dirs); err != nil {
		t.Fatal(err)
	}

	// 共用 /media/Raw/Anime：国漫必须命中 /media/Anime/国漫/ 而非 priority=0 的日番
	polCN := resolveDirectoryRuleForMediaSource(ctx, database, "/media/Raw/Anime/LingJing.S01E01.mkv", domain.MediaTypeTV, "国漫", "/fallback")
	if polCN.DestStorage != "local" || polCN.DestRoot != "/media/Anime/国漫/" {
		t.Fatalf("国漫共享目录应命中 /media/Anime/国漫/，实际=%+v", polCN)
	}
	// 共用 /Seed/BT：电影必须命中 /media/Movie/ 而非 BT-Anime
	polBTMovie := resolveDirectoryRuleForMediaSource(ctx, database, "/Seed/BT/Dune.2024.mkv", domain.MediaTypeMovie, "外语电影", "/fallback")
	if polBTMovie.DestStorage != "local" || polBTMovie.DestRoot != "/media/Movie/" {
		t.Fatalf("BT 电影应命中 /media/Movie/，实际=%+v", polBTMovie)
	}
	// 未命中前缀（落在 /media 根目录）时按媒体分类回退
	polRoot := resolveDirectoryRuleForMediaSource(ctx, database, "/media/LingJing.S01E01.mkv", domain.MediaTypeTV, "国漫", "/fallback")
	if polRoot.DestRoot != "/media/Anime/国漫/" {
		t.Fatalf("根目录下载回退应命中 /media/Anime/国漫/，实际=%+v", polRoot)
	}
	// 下单下载目录反查
	if got := resolveDownloadDirForMedia(ctx, database, domain.MediaTypeTV, "国漫"); got != "/media/Raw/Anime" {
		t.Fatalf("国漫下单目录应为 /media/Raw/Anime，实际=%q", got)
	}
	if got := resolveDownloadDirForMedia(ctx, database, domain.MediaTypeMovie, "外语电影"); got != "/media/Raw/Movie" {
		t.Fatalf("电影下单目录应为 /media/Raw/Movie，实际=%q", got)
	}
}
