package chain

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue270_NestedCategoryLocalTransferAndCleanupProtection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	localRoot := filepath.Join(tmp, "library")
	rawDir := filepath.Join(tmp, "downloads")

	// 旧版本地位于两级分类目录「剧集/华语剧集」下
	oldLocalShowDir := filepath.Join(localRoot, "剧集", "华语剧集", "OldShow (2024)")
	oldLocalSeasonDir := filepath.Join(oldLocalShowDir, "Season 01")
	oldLocalFile := filepath.Join(oldLocalSeasonDir, "OldShow - S01E01.mkv")
	mustWriteFile(t, oldLocalFile, "old-local")
	mustWriteFile(t, filepath.Join(oldLocalShowDir, "tvshow.nfo"), "<tvshow/>")

	newSrc := filepath.Join(rawDir, "Example.Show.S01E01.mkv")
	mustWriteFile(t, newSrc, "new-video")

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: localRoot},
		LocalExec: &testCopyLocalExec{},
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("剧集/华语剧集/Example Show (2025)/Season 1/Example Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		Mode:          TransferModeLocalCopy,
		SrcStorage:    "local",
		SrcPath:       newSrc,
		DestStorage:   "local",
		MediaRelPath:  rel,
		Media:         &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Example Show", Category: "剧集/华语剧集"},
		ReplaceReason: "upgrade",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{Dest: oldLocalFile, DestStorage: "local"},
		},
	})
	if err != nil || !out.Status {
		t.Fatalf("多级分类本地整理与洗版替旧失败: err=%v out=%+v", err, out)
	}

	wantDest := filepath.Join(localRoot, "剧集", "华语剧集", "Example Show (2025)", "Season 1", "Example Show - S01E01.mkv")
	if filepath.Clean(out.DestPath) != wantDest {
		t.Fatalf("落盘路径不符: got %q, want %q", out.DestPath, wantDest)
	}
	if _, err := os.Stat(wantDest); err != nil {
		t.Fatalf("期望多级分类目标文件已落盘(%s): %v", wantDest, err)
	}

	// 旧剧集与旧季空目录应被安全回收
	for _, gone := range []string{oldLocalFile, oldLocalSeasonDir, oldLocalShowDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("期望旧文件/空目录被回收(%s): err=%v", gone, err)
		}
	}

	// 多级分类的末级目录「剧集/华语剧集」与中间级目录「剧集」均必须完好保留
	for _, keep := range []string{
		localRoot,
		filepath.Join(localRoot, "剧集"),
		filepath.Join(localRoot, "剧集", "华语剧集"),
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("多级分类边界目录绝不可被误删(%s): %v", keep, err)
		}
	}
}

func TestIssue270_SubscribeCategoryRule_NestedSlashPreserved(t *testing.T) {
	rules := []SubscribeCategoryRule{
		{
			ID:         "rule-v2-array",
			Type:       "电视剧",
			Categories: []string{"剧集/华语剧集", "动漫/日韩动漫"},
			Downloader: "qB-Main",
		},
		{
			ID:         "rule-v2-legacy-str",
			Type:       "电影",
			Category:   "电影/华语电影,电影/外语电影",
			Downloader: "TR-Main",
		},
	}

	if got := MatchSubscribeCategoryRule(domain.MediaTypeTV, "剧集/华语剧集", rules); got == nil || got.ID != "rule-v2-array" {
		t.Fatalf("多级分类数组匹配失败: got %+v", got)
	}
	if got := MatchSubscribeCategoryRule(domain.MediaTypeMovie, "电影/华语电影", rules); got == nil || got.ID != "rule-v2-legacy-str" {
		t.Fatalf("多级分类旧字符串匹配失败: got %+v", got)
	}
	if bad := MatchSubscribeCategoryRule(domain.MediaTypeMovie, "电影", rules); bad != nil {
		t.Fatalf("不应将「电影/华语电影」按 '/' 拆成「电影」导致误命中: got %+v", bad)
	}
}
