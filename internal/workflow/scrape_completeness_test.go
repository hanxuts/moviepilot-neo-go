package workflow

import (
	"context"
	"path"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type outcomeAwareTransferGW struct {
	destBySrc map[string][]FileItem
}

func (g *outcomeAwareTransferGW) IsTransferred(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (g *outcomeAwareTransferGW) Transfer(_ context.Context, _ FileItem) error {
	return nil
}

func (g *outcomeAwareTransferGW) TransferWithOutcomes(_ context.Context, item FileItem) ([]FileItem, error) {
	return g.destBySrc[item.Path], nil
}

type recordingScrapeMediaGW struct {
	scrapedPaths []string
}

func (g *recordingScrapeMediaGW) RecognizeByMeta(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}

func (g *recordingScrapeMediaGW) RecognizeByPath(_ context.Context, filePath string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	return &domain.ParsedMedia{Title: path.Base(filePath), Type: domain.MediaTypeMovie},
		&domain.MediaInfo{Title: "Demo Movie", Year: "2025", Type: domain.MediaTypeMovie, TMDBID: 5001},
		nil
}

func (g *recordingScrapeMediaGW) ScrapeMetadata(_ context.Context, file FileItem, _ *domain.ParsedMedia, _ *domain.MediaInfo) error {
	g.scrapedPaths = append(g.scrapedPaths, file.Path)
	return nil
}

func (g *recordingScrapeMediaGW) MediaExists(_ context.Context, _ *domain.MediaInfo) (*ExistMediaInfo, error) {
	return &ExistMediaInfo{}, nil
}

func (g *recordingScrapeMediaGW) FetchRanking(_ context.Context, _ string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *recordingScrapeMediaGW) FetchCustomAPI(_ context.Context, _ string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type existOnlyPathsStorageGW struct {
	existing map[string]bool
}

func (s *existOnlyPathsStorageGW) GetFileItem(_ context.Context, storage, dirPath string) (*FileItem, error) {
	return &FileItem{Storage: storage, Path: dirPath, Name: path.Base(dirPath)}, nil
}

func (s *existOnlyPathsStorageGW) ListFiles(_ context.Context, _ FileItem, _ bool) ([]FileItem, error) {
	return nil, nil
}

func (s *existOnlyPathsStorageGW) Exists(_ context.Context, item FileItem) (bool, error) {
	return s.existing[item.Path], nil
}

func TestTransferFileActionPassesDestPathsToDownstreamScrapeFileAction(t *testing.T) {
	ctx := context.Background()

	t.Run("source_fileitems_move_passes_dest_and_strm_to_scrape", func(t *testing.T) {
		srcPath := "/downloads/Demo.Movie.2025.mkv"
		destStrmPath := "/strm/Movies/Demo Movie (2025)/Demo Movie (2025).strm"

		mediaGW := &recordingScrapeMediaGW{}
		deps := &ActionDeps{
			Transfer: &outcomeAwareTransferGW{
				destBySrc: map[string][]FileItem{
					srcPath: {{Storage: "local", Type: "file", Path: destStrmPath, Name: "Demo Movie (2025).strm"}},
				},
			},
			Media: mediaGW,
			// 模拟 move 后源路径已不存在，只有目标路径存在
			Storage: &existOnlyPathsStorageGW{existing: map[string]bool{destStrmPath: true}},
		}

		ac := NewActionContext()
		ac.FileItems = []FileItem{{Storage: "local", Type: "file", Path: srcPath, Name: "Demo.Movie.2025.mkv"}}
		state := NewStateAccess(nil)

		trRes := (transferFileAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "tr-move", Type: "TransferFileAction", Data: map[string]any{"source": "fileitems"}},
			Context: ac,
			State:   state,
			Deps:    deps,
		})
		if !trRes.Success {
			t.Fatalf("TransferFileAction 应成功，msg=%q", trRes.Message)
		}
		if len(ac.FileItems) != 1 || ac.FileItems[0].Path != destStrmPath {
			t.Fatalf("ac.FileItems 应输出整理后的目标/STRM 路径 %q，实际=%+v", destStrmPath, ac.FileItems)
		}

		scRes := (scrapeFileAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "sc-after", Type: "ScrapeFileAction"},
			Context: ac,
			State:   state,
			Deps:    deps,
		})
		if !scRes.Success {
			t.Fatalf("下游 ScrapeFileAction 应成功，msg=%q", scRes.Message)
		}
		if len(mediaGW.scrapedPaths) != 1 || mediaGW.scrapedPaths[0] != destStrmPath {
			t.Fatalf("下游 ScrapeFileAction 必须刮削目标路径 %q 而非源路径，实际=%+v", destStrmPath, mediaGW.scrapedPaths)
		}
	})

	t.Run("source_downloads_passes_dest_to_ac_fileitems", func(t *testing.T) {
		dlPath := "/downloads/Demo.Show.S01E01.mkv"
		destPath := "/media/TV/Demo Show (2025)/Season 01/Demo Show - S01E01.mkv"

		mediaGW := &recordingScrapeMediaGW{}
		deps := &ActionDeps{
			Transfer: &outcomeAwareTransferGW{
				destBySrc: map[string][]FileItem{
					dlPath: {{Storage: "local", Type: "file", Path: destPath, Name: "Demo Show - S01E01.mkv"}},
				},
			},
			Media:   mediaGW,
			Storage: &existOnlyPathsStorageGW{existing: map[string]bool{destPath: true}},
		}

		ac := NewActionContext()
		ac.Downloads = []DownloadTask{{DownloadID: "dl-1", Path: dlPath, Completed: true}}
		state := NewStateAccess(nil)

		trRes := (transferFileAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "tr-dl", Type: "TransferFileAction", Data: map[string]any{"source": "downloads"}},
			Context: ac,
			State:   state,
			Deps:    deps,
		})
		if !trRes.Success {
			t.Fatalf("TransferFileAction(downloads) 应成功，msg=%q", trRes.Message)
		}
		if len(ac.FileItems) != 1 || ac.FileItems[0].Path != destPath {
			t.Fatalf("downloads 来源整理后 ac.FileItems 应为目标路径 %q，实际=%+v", destPath, ac.FileItems)
		}
	})
}
