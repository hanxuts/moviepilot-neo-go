package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type bug214LocalExec struct {
	failPath string
}

func (e *bug214LocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	if srcPath == e.failPath {
		return errors.New("injected local subtitle copy failure")
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

type bug214EventRecorder struct {
	events []domain.EventType
}

func (r *bug214EventRecorder) Publish(_ context.Context, evType domain.EventType, _ any) {
	r.events = append(r.events, evType)
}

func (r *bug214EventRecorder) DispatchChain(_ context.Context, _ domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Payload: payload}, nil
}

// TestBug214_LocalCompanionFailureMarksPartialFailureAndNoCompleteEvent 验证 BUG-214：
// 本地整理主视频成功但伴生字幕/音轨失败时，保留主视频落盘路径与 TransferID，
// 但必须返回错误、标记 outcome.Status=false、记录带错历史与 CompanionErrors，并发布失败事件而非 transfer.complete。
func TestBug214_LocalCompanionFailureMarksPartialFailureAndNoCompleteEvent(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	dstRoot := t.TempDir()

	srcMKV := filepath.Join(srcDir, "Fight Club (1999).mkv")
	srcASS := filepath.Join(srcDir, "Fight Club (1999).zh.ass")
	if err := os.WriteFile(srcMKV, []byte("fake-mkv-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcASS, []byte("[Script Info]"), 0o644); err != nil {
		t.Fatal(err)
	}

	hist := &bugfixMemHistoryStore{}
	evRec := &bug214EventRecorder{}
	tc := NewTransferChain(TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: dstRoot},
		PathMutex:    keylock.NewPathMutex(),
		LocalExec:    &bug214LocalExec{failPath: srcASS},
		HistoryStore: hist,
		Events:       evRec,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("电影/Fight Club (1999)/Fight Club (1999).mkv")
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalCopy,
		SrcStorage:   "local",
		SrcPath:      srcMKV,
		DestStorage:  "local",
		MediaRelPath: rel,
		CompanionFiles: []CompanionFile{{
			SrcPath:    srcASS,
			TargetName: "Fight Club (1999).zh.ass",
		}},
	})
	if err == nil {
		t.Fatalf("BUG-214 回归：本地伴生字幕失败必须返回明确错误，实际 err=nil outcome=%+v", outcome)
	}
	if outcome == nil {
		t.Fatalf("主视频已落盘，必须返回非空 outcome 保留 DestPath 与 TransferID")
	}
	if outcome.Status {
		t.Fatalf("BUG-214 回归：伴生文件失败时 outcome.Status 必须为 false")
	}
	if outcome.DestPath == "" || outcome.TransferID <= 0 {
		t.Fatalf("应保留主视频真实 DestPath 与 TransferID，实际 dest=%q tid=%d", outcome.DestPath, outcome.TransferID)
	}
	if _, statErr := os.Stat(outcome.DestPath); statErr != nil {
		t.Fatalf("主视频文件应保持落盘不被误删: %v", statErr)
	}
	if len(outcome.CompanionErrors) != 1 || !strings.Contains(outcome.CompanionErrors[0], "Fight Club (1999).zh.ass") {
		t.Fatalf("outcome.CompanionErrors 应记录失败的伴生文件，实际=%v", outcome.CompanionErrors)
	}
	if len(hist.records) != 1 || hist.records[0].Status || hist.records[0].ErrMsg == "" {
		t.Fatalf("整理历史应标记 status=false 并记录错误信息，实际=%+v", hist.records)
	}
	hasFailed := false
	for _, ev := range evRec.events {
		if ev == domain.EventTransferComplete {
			t.Fatalf("BUG-214 回归：伴生文件失败时严禁发布 transfer.complete 事件，实际事件=%v", evRec.events)
		}
		if ev == domain.EventTransferFailed {
			hasFailed = true
		}
	}
	if !hasFailed {
		t.Fatalf("伴生文件失败应发布 transfer.failed 事件，实际事件=%v", evRec.events)
	}
}
