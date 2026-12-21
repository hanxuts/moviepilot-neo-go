package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

type wfDirTestLocalExec struct {
	mu    sync.Mutex
	moves [][2]string
}

func (e *wfDirTestLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ chain.TransferMode) error {
	e.mu.Lock()
	e.moves = append(e.moves, [2]string{srcPath, destPath})
	e.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	b, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, b, 0o644)
}

type wfDirTestMetaGW struct {
	media *domain.MediaInfo
}

func (m *wfDirTestMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (m *wfDirTestMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	cp := *m.media
	return &cp, nil
}
func (m *wfDirTestMetaGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	cp := *m.media
	return &cp, nil
}
func (m *wfDirTestMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (m *wfDirTestMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (m *wfDirTestMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestWorkflowTransferGateway_RecursivelyExpandsLocalDirAndBlocksUnexpandedCloudDir(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	showDir := filepath.Join(tmpDir, "downloads", "败犬女主太多了！(2024)")
	seasonDir := filepath.Join(showDir, "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		filepath.Join(seasonDir, "败犬女主太多了！ - S01E01.mkv"),
		filepath.Join(seasonDir, "败犬女主太多了！ - S01E02.mkv"),
		filepath.Join(seasonDir, "NCOP01.mkv"),
	} {
		if err := os.WriteFile(f, []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	localExec := &wfDirTestLocalExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		LocalExec: localExec,
	})
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	mc := chain.NewMediaChain(rec, &wfDirTestMetaGW{
		media: &domain.MediaInfo{Title: "败犬女主太多了！", Year: "2024", Type: domain.MediaTypeTV, TMDBID: 241535},
	})

	gw := &workflowTransferGateway{
		transferChain:    tc,
		mediaChain:       mc,
		recognizer:       rec,
		defaultMediaRoot: filepath.Join(tmpDir, "library"),
	}

	// 1. 本地整季文件夹进入工作流整理：自动展开为 2 集正片视频（剔除 NCOP01.mkv），绝不把目录当成 .mkv
	if err := gw.Transfer(ctx, workflow.FileItem{
		Storage: "local",
		Type:    "dir",
		Path:    showDir,
		Name:    filepath.Base(showDir),
	}); err != nil {
		t.Fatalf("工作流本地整季目录整理失败: %v", err)
	}
	if len(localExec.moves) != 2 {
		t.Fatalf("期望展开并整理 2 个正片视频，实际=%d (%+v)", len(localExec.moves), localExec.moves)
	}
	for _, mv := range localExec.moves {
		if strings.Contains(mv[0], "NCOP") {
			t.Fatalf("噪音文件 NCOP 不应被整理: %+v", mv)
		}
		if !strings.Contains(mv[1], "S01E01") && !strings.Contains(mv[1], "S01E02") {
			t.Fatalf("整理目标必须包含规范集号而非目录名.mkv: %+v", mv)
		}
	}

	// 2. 云端目录且未装配 storageGW：必须阻断，绝不降级成 .mkv 单文件
	err := gw.Transfer(ctx, workflow.FileItem{
		Storage: "u115",
		Type:    "dir",
		Path:    "/MediaVault/电视剧/日番/JOJO的奇妙冒险 (2012) {tmdbid=45790}",
	})
	if err == nil {
		t.Fatalf("不支持的存储目录无法展开时必须阻断，实际 err=nil")
	}
}
