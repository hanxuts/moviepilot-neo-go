package chain

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestDBSubscribeRepository_ReplaceOldOnUpgradeNoteRoundTrip(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "sub.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:                "葬送的芙莉莲",
		Year:                "2023",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		State:               SubscribeStateRunning,
		BestVersion:         true,
		HoldForBestVersion:  true,
		ReplaceOldOnUpgrade: true,
		UserNote:            "优先字幕组内嵌双语",
	})
	if err != nil || subID <= 0 {
		t.Fatalf("创建订阅失败: id=%d err=%v", subID, err)
	}

	got, err := repo.GetSubscribe(ctx, subID)
	if err != nil || got == nil {
		t.Fatalf("回读订阅失败: %v", err)
	}
	if !got.ReplaceOldOnUpgrade || !got.BestVersion || !got.HoldForBestVersion {
		t.Fatalf("回读开关丢失: ReplaceOldOnUpgrade=%v BestVersion=%v Hold=%v", got.ReplaceOldOnUpgrade, got.BestVersion, got.HoldForBestVersion)
	}
	if got.UserNote != "优先字幕组内嵌双语" {
		t.Fatalf("UserNote 不应丢失，实际=%q", got.UserNote)
	}

	// 校验底层 subscribe.note 列 JSON 零 DDL 持久化
	var rawNote string
	if err := database.QueryRow(ctx, `SELECT note FROM subscribe WHERE id = ?`, subID).Scan(&rawNote); err != nil {
		t.Fatalf("读取 subscribe.note 失败: %v", err)
	}
	var noteMap map[string]any
	if err := json.Unmarshal([]byte(rawNote), &noteMap); err != nil {
		t.Fatalf("解析 subscribe.note JSON 失败: %v (raw=%s)", err, rawNote)
	}
	if v, ok := noteMap["replace_old_on_upgrade"].(bool); !ok || !v {
		t.Fatalf("subscribe.note 缺少 replace_old_on_upgrade=true: %v", noteMap)
	}

	// 关闭开关并 SaveSubscribe 往返验证
	got.ReplaceOldOnUpgrade = false
	if err := repo.SaveSubscribe(ctx, got); err != nil {
		t.Fatalf("保存订阅失败: %v", err)
	}
	got2, err := repo.GetSubscribe(ctx, subID)
	if err != nil || got2 == nil {
		t.Fatalf("再次回读失败: %v", err)
	}
	if got2.ReplaceOldOnUpgrade {
		t.Fatalf("关闭 ReplaceOldOnUpgrade 后应为 false")
	}

	// 验证分类规则预设与 AddSubscribe 自动填充 ReplaceOldOnUpgrade
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo: repo,
		CategoryRules: []SubscribeCategoryRule{
			{
				ID:                  "anime_rule",
				Type:                "电视剧",
				Categories:          []string{"日番"},
				BestVersion:         true,
				HoldForBest:         true,
				ReplaceOldOnUpgrade: true,
			},
		},
	})
	preset := sc.BuildSubscribeFormPreset(ctx, &domain.MediaInfo{
		Title:    "迷宫饭",
		Type:     domain.MediaTypeTV,
		Category: "日番",
	}, 1)
	if !preset.ReplaceOldOnUpgrade || !preset.BestVersion {
		t.Fatalf("BuildSubscribeFormPreset 应填充 ReplaceOldOnUpgrade=true，实际=%+v", preset)
	}
	autoSub := &SubscribeRecord{
		Name:          "迷宫饭",
		Year:          "2024",
		Type:          domain.MediaTypeTV,
		TMDBID:        222001,
		Season:        1,
		MediaCategory: "日番",
	}
	autoID, err := sc.AddSubscribe(ctx, autoSub, true, false)
	if err != nil || autoID <= 0 {
		t.Fatalf("AddSubscribe 失败: %v", err)
	}
	autoGot, err := repo.GetSubscribe(ctx, autoID)
	if err != nil || autoGot == nil || !autoGot.ReplaceOldOnUpgrade {
		t.Fatalf("AddSubscribe 应自动套用分类规则 ReplaceOldOnUpgrade=true，实际=%+v err=%v", autoGot, err)
	}
}
