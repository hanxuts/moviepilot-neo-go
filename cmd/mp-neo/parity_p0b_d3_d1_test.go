package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

// TestParityP0B_D3_01_RestartRecoversLeaseSubOffsetAndUpgradeReplace 验证 D3-01：
// 模拟下载期间服务重启（完全清空内存 EpisodeLease，仅靠 downloadhistory.subscribe_id 落库记录），
// 验证 runTransferJob 自动恢复 leaseSub，使 EpisodeOffset（EP-12）、绑定 TMDBID 与洗版替旧（含旧 .nfo/-thumb.jpg）完整生效。
func TestParityP0B_D3_01_RestartRecoversLeaseSubOffsetAndUpgradeReplace(t *testing.T) {
	h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
		NonRapidStrategy:   domain.NonRapidDirect,
		CheckInstantUpload: true,
	})

	// 1. 预置旧版 S01E01 云端记录、.strm 及严格同主干 .nfo / -thumb.jpg / .srt
	oldCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E01 - 1080p CR.mkv"
	oldHistID, oldStrm := h.seedOldCR(t, oldCloud, "fid_old_e01", "pc_old_e01", []string{".zh.srt"})
	if _, err := h.database.Exec(h.ctx, `UPDATE transferhistory SET episodes = 'E01' WHERE id = ?`, oldHistID); err != nil {
		t.Fatal(err)
	}
	oldStem := strings.TrimSuffix(oldStrm, ".strm")
	oldNfo := oldStem + ".nfo"
	oldThumb := oldStem + "-thumb.jpg"
	tvshowNfo := filepath.Join(filepath.Dir(oldStrm), "tvshow.nfo")
	for _, f := range []string{oldNfo, oldThumb, tvshowNfo} {
		if err := os.WriteFile(f, []byte("meta"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 2. 创建带 EpisodeOffset="EP-12" + HoldForBestVersion + ReplaceOldOnUpgrade 的订阅（模拟 State="H" 待机洗版）
	subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
		Name:                "Frieren",
		Year:                "2023",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		TotalEpisode:        12,
		State:               chain.SubscribeStateHold,
		BestVersion:         false, // 故意关闭 BestVersion，验证 State="H" / HoldForBestVersion 同样触发替旧
		HoldForBestVersion:  true,
		ReplaceOldOnUpgrade: true,
		EpisodeOffset:       "EP-12",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. 模拟 DispatchDownload 已将 SubscribeID 写入 downloadhistory，且重启后 SubscribeChain 为 nil / 无任何内存租约
	torHash := "deadbeef00001111222233334444555566667777"
	torDir := filepath.Join(h.rawDir, "Frieren.Ep13.SubGroup")
	if err := os.MkdirAll(torDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 文件名携带绝对集号 S01E13，经 EpisodeOffset="EP-12" 后应精确映射为 S01E01 并替换旧 S01E01
	srcVideo := filepath.Join(torDir, "Frieren.S01E13.2160p.WEB-DL-SubGroup.mkv")
	if err := os.WriteFile(srcVideo, []byte("new-4k-ep13-mapped-ep01"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
		Path:         torDir,
		Type:         string(domain.MediaTypeTV),
		Title:        "Frieren",
		Year:         "2023",
		TMDBID:       209867,
		Seasons:      "S01",
		Episodes:     "E01",
		Downloader:   "qb",
		DownloadHash: torHash,
		TorrentName:  "Frieren.S01E13.2160p.WEB-DL-SubGroup",
		Channel:      "Subscribe",
		SubscribeID:  &subID,
	}); err != nil {
		t.Fatalf("写入 downloadhistory 失败: %v", err)
	}

	h.stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        torHash,
			Name:        "Frieren.S01E13.2160p.WEB-DL-SubGroup",
			SavePath:    h.rawDir,
			ContentPath: torDir,
			Progress:    100,
			IsCompleted: true,
			Tags:        []string{"MoviePilot"},
		},
	}

	// 确认此时无内存租约（模拟刚重启）
	h.deps.SubscribeChain = nil

	if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
		t.Fatalf("重启恢复后 runTransferJob 失败: %v", err)
	}

	// 4. 验证 EpisodeOffset="EP-12" 生效：落盘为 S01E01 而非 S01E13
	newStrm := filepath.Join(filepath.Dir(oldStrm), "Frieren - S01E01 - 2160p SubGroup.strm")
	if _, err := os.Stat(newStrm); err != nil {
		t.Fatalf("重启恢复 EpisodeOffset 后应落盘 S01E01 STRM(%s): %v", newStrm, err)
	}
	wrongStrm := filepath.Join(filepath.Dir(oldStrm), "Frieren - S01E13 - 2160p SubGroup.strm")
	if _, err := os.Stat(wrongStrm); !os.IsNotExist(err) {
		t.Fatalf("不应落盘未偏移的 S01E13 STRM: %s", wrongStrm)
	}

	// 5. 验证洗版替旧生效：旧云端 file_id、旧 .strm、旧 .srt、旧 .nfo、旧 -thumb.jpg 全部清理，tvshow.nfo 保留
	delFIDs, _ := h.cloudExec.snapshotDeleted()
	if len(delFIDs) != 1 || delFIDs[0] != "fid_old_e01" {
		t.Fatalf("重启后 State=H/HoldForBestVersion 应触发替旧清理 fid_old_e01，实际=%v", delFIDs)
	}
	for _, removed := range []string{oldStrm, oldStem + ".zh.srt", oldNfo, oldThumb} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("旧目标及同主干刮削资产应已清理(%s)，err=%v", removed, err)
		}
	}
	if _, err := os.Stat(tvshowNfo); err != nil {
		t.Fatalf("tvshow.nfo 绝不可被误删: %v", err)
	}
}

// TestParityP0B_D1_01_CollectUpgradeReplaceHoldAndSingleVersionRuleAndCoexistGuard 验证 D1-01：
// 1. HoldForBestVersion / State=="H"（sub.BestVersion=false）且 ReplaceOldOnUpgrade=true 时返回旧目标；
// 2. 多版本订阅 VersionMode=="all" 中仅单条 VersionRule.BestVersion=true：
//    - 命中该洗版版本时仅替旧该版本自身旧路径，绝不误删共存的另一版本；
//    - 命中非洗版版本时不触发替旧；
//    - isMultiVersionCoexistSubscribe 为 true 保护 overwrite_mode=latest 不跨版本删旧；
// 3. ReplaceOldOnUpgrade=false 时始终尊重配置不删旧。
func TestParityP0B_D1_01_CollectUpgradeReplaceHoldAndSingleVersionRuleAndCoexistGuard(t *testing.T) {
	h := newUpgradeHarness(t, true, nil)

	media := &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Frieren", Year: "2023", TMDBID: 209867}
	s1, e11 := 1, 11
	parsed := &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e11}
	dirRule := resolvedDirectoryPolicy{DestStorage: "u115", DestRoot: "/media"}

	// 预置旧记录
	oldCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p Old.mkv"
	h.seedOldCR(t, oldCloud, "fid_hold_old", "pc_hold_old", nil)
	newRel, _ := domain.NewMediaRelPath("Frieren (2023)/Season 01/Frieren - S01E11 - 2160p New.mkv")

	// Case 1: HoldForBestVersion=true (BestVersion=false) + ReplaceOldOnUpgrade=true -> 应返回旧目标
	subHold := &chain.SubscribeRecord{
		ID:                  101,
		Name:                "Frieren",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		State:               chain.SubscribeStateRunning,
		BestVersion:         false,
		HoldForBestVersion:  true,
		ReplaceOldOnUpgrade: true,
	}
	gotHold := collectUpgradeReplaceOldTargets(h.ctx, h.deps, subHold, media, parsed, dirRule, newRel, "/raw/new.mkv", 1, []int{11}, "", 1, false, false, false, false)
	if len(gotHold) != 1 || gotHold[0].RemoteFileID != "fid_hold_old" {
		t.Fatalf("HoldForBestVersion=true 应收集到旧目标 fid_hold_old，实际=%+v", gotHold)
	}

	// Case 2: ReplaceOldOnUpgrade=false -> 绝不删旧
	subHoldOff := *subHold
	subHoldOff.ReplaceOldOnUpgrade = false
	if got := collectUpgradeReplaceOldTargets(h.ctx, h.deps, &subHoldOff, media, parsed, dirRule, newRel, "/raw/new.mkv", 1, []int{11}, "", 1, false, false, false, false); len(got) != 0 {
		t.Fatalf("ReplaceOldOnUpgrade=false 时绝不应收集旧目标，实际=%+v", got)
	}

	// Case 3: 多版本订阅 VersionMode=="all"，sub.BestVersion=false，v1 非洗版、v2 开启 BestVersion=true
	v1Rel := "Frieren (2023)/Season 01/Frieren - S01E11 - 1080p V1.mkv"
	v2OldRel := "Frieren (2023)/Season 01/Frieren - S01E11 - 2160p V2Old.mkv"
	h.seedOldCR(t, "/media/"+v1Rel, "fid_v1_keep", "pc_v1_keep", nil)
	h.seedOldCR(t, "/media/"+v2OldRel, "fid_v2_old", "pc_v2_old", nil)

	subMV := &chain.SubscribeRecord{
		ID:                  102,
		Name:                "Frieren",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		State:               chain.SubscribeStateRunning,
		BestVersion:         false,
		ReplaceOldOnUpgrade: true,
		VersionMode:         "all",
		VersionRules: []chain.VersionRule{
			{VersionID: "v1-1080p", BestVersion: false},
			{VersionID: "v2-4k", BestVersion: true},
		},
		VersionProgress: map[string]chain.VersionProgress{
			"v1-1080p": {ExistingRelPaths: map[int]string{11: v1Rel}},
			"v2-4k":    {ExistingRelPaths: map[int]string{11: v2OldRel}},
		},
	}

	if !isMultiVersionCoexistSubscribe(subMV) {
		t.Fatalf("VersionMode=all 且双版本启用时 isMultiVersionCoexistSubscribe 应为 true")
	}

	// 3a: v2-4k（开启 BestVersion）仅替旧 v2 自身旧文件，绝不触碰 v1-1080p
	gotV2 := collectUpgradeReplaceOldTargets(h.ctx, h.deps, subMV, media, parsed, dirRule, newRel, "/raw/new4k.mkv", 1, []int{11}, "v2-4k", 1, false, false, false, false)
	if len(gotV2) != 1 || gotV2[0].RemoteFileID != "fid_v2_old" {
		t.Fatalf("多版本单条洗版规则 v2-4k 应仅返回 fid_v2_old，实际=%+v", gotV2)
	}

	// 3b: v1-1080p（未开启 BestVersion）不触发替旧
	if gotV1 := collectUpgradeReplaceOldTargets(h.ctx, h.deps, subMV, media, parsed, dirRule, newRel, "/raw/new1080.mkv", 1, []int{11}, "v1-1080p", 1, false, false, false, false); len(gotV1) != 0 {
		t.Fatalf("非洗版规则 v1-1080p 不应触发替旧，实际=%+v", gotV1)
	}

	// 3c: 未指定 versionID 时绝不盲目跨版本删旧
	if gotEmptyVID := collectUpgradeReplaceOldTargets(h.ctx, h.deps, subMV, media, parsed, dirRule, newRel, "/raw/new4k.mkv", 1, []int{11}, "", 1, false, false, false, false); len(gotEmptyVID) != 0 {
		t.Fatalf("多版本缺失 versionID 时绝不可跨版本删旧，实际=%+v", gotEmptyVID)
	}
}
