package chain

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bugfixMemHistoryStore struct {
	mu      sync.Mutex
	records []*TransferHistoryRecord
}

func (s *bugfixMemHistoryStore) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	cp.ID = int64(len(s.records) + 1)
	s.records = append(s.records, &cp)
	return cp.ID, nil
}

func (s *bugfixMemHistoryStore) all() []*TransferHistoryRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*TransferHistoryRecord, len(s.records))
	copy(out, s.records)
	return out
}

type bugfixExdevFallbackLocalExec struct {
	mu    sync.Mutex
	calls []TransferMode
}

func (e *bugfixExdevFallbackLocalExec) TransferLocal(ctx context.Context, srcPath, destPath string, mode TransferMode) error {
	_, _, err := e.TransferLocalWithOutcome(ctx, srcPath, destPath, mode)
	return err
}

func (e *bugfixExdevFallbackLocalExec) TransferLocalWithOutcome(_ context.Context, srcPath, destPath string, mode TransferMode) (TransferMode, string, error) {
	e.mu.Lock()
	e.calls = append(e.calls, mode)
	e.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return "", "", err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(destPath, data, 0o644); err != nil {
		return "", "", err
	}
	if mode == TransferModeLocalLink {
		return TransferModeLocalCopy, "跨挂载点或文件系统不支持硬链接，已自动降级为复制", nil
	}
	return mode, "", nil
}

func TestBug004_CrossMountHardlinkFallbackRecordsCopyModeAndLogsWarn(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "downloads", "Dune.2021.1080p.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("dune-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	subFile := filepath.Join(tmpDir, "downloads", "Dune.2021.1080p.chs.ass")
	if err := os.WriteFile(subFile, []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	histStore := &bugfixMemHistoryStore{}
	localExec := &bugfixExdevFallbackLocalExec{}

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "library"),
		},
		LocalExec:    localExec,
		HistoryStore: histStore,
		Logger:       logger,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("电影/沙丘 (2021)/沙丘 (2021).mkv")
	if err != nil {
		t.Fatal(err)
	}

	out, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalLink,
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		CompanionFiles: []CompanionFile{
			{SrcPath: subFile, TargetName: "沙丘 (2021).chs.ass"},
		},
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("整理应成功完成: out=%+v err=%v", out, err)
	}
	if out.ActualMode != TransferModeLocalCopy {
		t.Fatalf("跨挂载点硬链接降级后 outcome.ActualMode 应为 copy，实际=%q", out.ActualMode)
	}
	records := histStore.all()
	if len(records) != 1 || records[0].Mode != string(TransferModeLocalCopy) {
		t.Fatalf("整理历史记录 mode 应为真实生效的 copy，实际=%+v", records)
	}
	logOutput := logBuf.String()
	if !strings.Contains(logOutput, "level=WARN") || !strings.Contains(logOutput, "跨挂载点") {
		t.Fatalf("应输出 WARN 日志明确提示硬链接降级为复制，实际日志=%s", logOutput)
	}
}
