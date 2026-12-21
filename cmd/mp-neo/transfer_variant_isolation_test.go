package main

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestDefaultTVRenameFormatHasVariant(t *testing.T) {
	mgr := config.NewManager(nil, nil)
	got := mgr.GetString(context.Background(), "TV_RENAME_FORMAT", "")
	if !strings.Contains(got, "variant") {
		t.Fatalf("默认 TV_RENAME_FORMAT 必须包含 variant 占位符: %q", got)
	}
}

func TestEnrichParsedFromTorrentNameCopiesContentVariant(t *testing.T) {
	dst := &domain.ParsedMedia{Title: "Show"}
	src := &domain.ParsedMedia{Title: "Show", ContentVariant: domain.ContentVariant("Pure")}

	// 多文件非裸名：不盲目污染单集
	enrichParsedFromTorrentName(dst, src, false, false)
	if dst.ContentVariant != "" {
		t.Fatalf("多文件非裸名不应盲拷 ContentVariant，实际=%q", dst.ContentVariant)
	}
	// 单文件：必须回填
	enrichParsedFromTorrentName(dst, src, false, true)
	if dst.ContentVariant != domain.ContentVariant("Pure") {
		t.Fatalf("单文件应回填 ContentVariant=Pure，实际=%q", dst.ContentVariant)
	}
	// 裸名/sim_ 文件：必须回填
	dstBare := &domain.ParsedMedia{Title: "sim_001"}
	enrichParsedFromTorrentName(dstBare, src, true, false)
	if dstBare.ContentVariant != domain.ContentVariant("Pure") {
		t.Fatalf("裸名文件应回填 ContentVariant=Pure，实际=%q", dstBare.ContentVariant)
	}
}

func TestTransferPublishFailureCarriesContentVariant(t *testing.T) {
	bus := eventbus.New(4)
	defer bus.Close()
	gotCh := make(chan chain.TransferFailedEventPayload, 1)
	unsub := bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, ev domain.Event) {
		if p, ok := ev.Payload.(chain.TransferFailedEventPayload); ok {
			gotCh <- p
		}
	})
	defer unsub()

	tc := chain.NewTransferChain(chain.TransferChainDeps{Events: bus})
	defer tc.Close()
	tc.RecordBlockedFailure(context.Background(), chain.TransferTask{
		SrcPath:  "/dl/Show.S01E02.Pure.mkv",
		Parsed:   &domain.ParsedMedia{ContentVariant: domain.ContentVariant("Pure")},
		Season:   1,
		Episodes: []int{2},
	}, "test blocked")

	select {
	case p := <-gotCh:
		if p.ContentVariant != domain.ContentVariant("Pure") {
			t.Fatalf("失败事件未透传 ContentVariant=Pure，实际=%q", p.ContentVariant)
		}
	default:
		// 等待异步总线投递
		_ = bus.WaitIdle(context.Background())
		select {
		case p := <-gotCh:
			if p.ContentVariant != domain.ContentVariant("Pure") {
				t.Fatalf("失败事件未透传 ContentVariant=Pure，实际=%q", p.ContentVariant)
			}
		default:
			t.Fatalf("未收到 EventTransferFailed")
		}
	}

	// 验证辅助函数 detectHistoryRowVariant 能从 src 兜底识别
	vm := metainfo.GetContentVariantMatcher(nil)
	if v := detectHistoryRowVariant(vm, "/media/Show/Season 01/Show - S01E02.mkv", "/dl/Show.S01E02.加更版.1080p.mkv"); v != "Plus" {
		t.Fatalf("detectHistoryRowVariant 期望 Plus，实际=%q", v)
	}

	// 验证 detectEpisodeTailVariant 仅看 SxxExx 锚点及之后尾段，剧名含变体词绝不误伤
	if v := detectEpisodeTailVariant(vm, "/media/奔跑吧 纯享版/Season 01/奔跑吧 纯享版 - S01E02.mkv"); v != "" {
		t.Fatalf("剧名自带纯享版正片不应被判为变体，实际=%q", v)
	}
	if v := detectEpisodeTailVariant(vm, "/media/奔跑吧 纯享版/Season 01/奔跑吧 纯享版 - S01E02 [Pure].mkv"); v != "Pure" {
		t.Fatalf("尾段含 [Pure] 应被判为 Pure，实际=%q", v)
	}
	if v := detectEpisodeTailVariant(vm, "/media/Show/Pure.mkv"); v != "" {
		t.Fatalf("无季集锚点文件不应被判为变体，实际=%q", v)
	}
	customVM := metainfo.GetContentVariantMatcher([]string{`自定义幕后 => BTS`})
	if v := detectEpisodeTailVariant(customVM, "/media/奔跑吧/Season 01/奔跑吧 - S01E02 - 1080p [自定义幕后].mkv"); v != "BTS" {
		t.Fatalf("自定义规则尾段应识别为 BTS，实际=%q", v)
	}
}

func ptrBool(b bool) *bool { return &b }
