package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type spyTransferScraper struct {
	mu       sync.Mutex
	tasks    []TransferTask
	outcomes []*TransferOutcome
}

func (s *spyTransferScraper) ScrapeAfterTransfer(_ context.Context, task TransferTask, outcome *TransferOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks = append(s.tasks, task)
	if outcome != nil {
		cp := *outcome
		s.outcomes = append(s.outcomes, &cp)
	}
	return nil
}

type spyMediaRefresher struct {
	mu      sync.Mutex
	targets []string
}

func (r *spyMediaRefresher) ScheduleRefresh(_ context.Context, _ string, targetPath string, _ domain.MediaType) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = append(r.targets, targetPath)
	return nil
}

type partialCompanionLocalExec struct {
	failSubtitle bool
}

func (e *partialCompanionLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	if e.failSubtitle && filepath.Ext(destPath) == ".ass" {
		return errors.New("mock subtitle io error")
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

type mockCloudScrapeExec struct {
	failCompRename bool
	existingStat   *CloudFileStat
}

func (m *mockCloudScrapeExec) UploadToCloud(_ context.Context, _, _, targetCloudPath string) (*CloudUploadResult, error) {
	return &CloudUploadResult{
		RemoteFileID: "fid-bd-1",
		PickCode:     "pc-bd-1",
		CloudPath:    targetCloudPath,
		FileSize:     128,
		Rapid:        true,
	}, nil
}

func (m *mockCloudScrapeExec) RenameCloudFile(_ context.Context, _, remoteFileID, _ string) error {
	if m.failCompRename && remoteFileID == "sub-fid-1" {
		return errors.New("mock cloud companion rename error")
	}
	return nil
}

func (m *mockCloudScrapeExec) MoveCloudFile(_ context.Context, _, remoteFileID, targetCloudDir string) (*CloudUploadResult, error) {
	return &CloudUploadResult{
		RemoteFileID: remoteFileID,
		PickCode:     "pc-moved-1",
		CloudPath:    targetCloudDir + "/Demo Show - S01E01.mkv",
		FileSize:     256,
	}, nil
}

func (m *mockCloudScrapeExec) StatCloudPath(_ context.Context, _, _ string) (*CloudFileStat, error) {
	return m.existingStat, nil
}

func (m *mockCloudScrapeExec) DeleteCloudFile(_ context.Context, _, _, _ string, _ bool) error {
	return nil
}

type stubStrmWriterForScrape struct{}

func (stubStrmWriterForScrape) WriteAtomicStrm(_ context.Context, strmPath string, _ *domain.StrmRecord) error {
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(strmPath, []byte("http://example.invalid/redirect"), 0o644)
}

func TestTransferChainScrapeOnSkippedAndCompanionPartialFailureAndCloudBDMV(t *testing.T) {
	ctx := context.Background()

	t.Run("local_overwrite_skipped_triggers_scrape", func(t *testing.T) {
		tmp := t.TempDir()
		srcDir := filepath.Join(tmp, "dl")
		libDir := filepath.Join(tmp, "lib")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		srcFile := filepath.Join(srcDir, "Demo.Movie.2025.mkv")
		if err := os.WriteFile(srcFile, []byte("src-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		rel, err := domain.NewMediaRelPath("Movies/Demo Movie (2025)/Demo Movie (2025).mkv")
		if err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libDir, filepath.FromSlash(rel.String()))
		if err := os.MkdirAll(filepath.Dir(destFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destFile, []byte("existing-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}

		scraper := &spyTransferScraper{}
		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libDir},
			LocalExec: &partialCompanionLocalExec{},
			Scraper:   scraper,
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcFile,
			DestStorage:   "local",
			MediaRelPath:  rel,
			Mode:          TransferModeLocalCopy,
			OverwriteMode: "never",
			Scraping:      true,
			Media:         &domain.MediaInfo{Title: "Demo Movie", Year: "2025", Type: domain.MediaTypeMovie, TMDBID: 1001},
		})
		if err != nil {
			t.Fatalf("Execute skipped failed: %v", err)
		}
		if !out.Skipped || !out.Status {
			t.Fatalf("期望 Skipped=true Status=true，实际=%+v", out)
		}
		if len(scraper.outcomes) != 1 || !scraper.outcomes[0].Skipped || scraper.outcomes[0].DestPath != destFile {
			t.Fatalf("覆盖跳过且 Scraping=true 时必须触发补刮，实际=%+v", scraper.outcomes)
		}
	})

	t.Run("local_companion_partial_failure_still_scrapes_and_refreshes", func(t *testing.T) {
		tmp := t.TempDir()
		srcDir := filepath.Join(tmp, "dl")
		libDir := filepath.Join(tmp, "lib")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		srcVideo := filepath.Join(srcDir, "Demo.Show.S01E01.mkv")
		srcSub := filepath.Join(srcDir, "Demo.Show.S01E01.zh.ass")
		if err := os.WriteFile(srcVideo, []byte("video-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcSub, []byte("sub-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		rel, err := domain.NewMediaRelPath("TV/Demo Show (2025)/Season 01/Demo Show - S01E01.mkv")
		if err != nil {
			t.Fatal(err)
		}

		scraper := &spyTransferScraper{}
		refresher := &spyMediaRefresher{}
		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libDir},
			LocalExec: &partialCompanionLocalExec{failSubtitle: true},
			Scraper:   scraper,
			Refresher: refresher,
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:   "local",
			SrcPath:      srcVideo,
			DestStorage:  "local",
			MediaRelPath: rel,
			Mode:         TransferModeLocalCopy,
			Scraping:     true,
			Season:       1,
			HasSeason:    true,
			Episodes:     []int{1},
			CompanionFiles: []CompanionFile{
				{SrcPath: srcSub, TargetName: "Demo Show - S01E01.zh.ass"},
			},
			Media: &domain.MediaInfo{Title: "Demo Show", Year: "2025", Type: domain.MediaTypeTV, TMDBID: 2002},
		})
		if err == nil {
			t.Fatalf("伴生字幕失败应仍返回部分失败错误")
		}
		if out == nil || len(out.CompanionErrors) == 0 || !out.MainMediaLanded() {
			t.Fatalf("主视频已落盘应满足 MainMediaLanded()=true，实际=%+v", out)
		}
		if len(scraper.outcomes) != 1 {
			t.Fatalf("伴生字幕部分失败仍必须触发刮削，实际触发次数=%d", len(scraper.outcomes))
		}
		if len(refresher.targets) != 1 {
			t.Fatalf("伴生字幕部分失败仍必须触发媒体服刷新，实际=%+v", refresher.targets)
		}
	})

	t.Run("cloud_move_companion_partial_failure_still_scrapes_and_refreshes", func(t *testing.T) {
		tmp := t.TempDir()
		strmRoot := filepath.Join(tmp, "strm")
		rel, err := domain.NewMediaRelPath("TV/Demo Show (2025)/Season 01/Demo Show - S01E01.mkv")
		if err != nil {
			t.Fatal(err)
		}
		scraper := &spyTransferScraper{}
		refresher := &spyMediaRefresher{}
		tc := NewTransferChain(TransferChainDeps{
			Projector:  domain.PathProjector{CloudRoot: "/CloudMedia", StrmRoot: strmRoot},
			CloudExec:  &mockCloudScrapeExec{failCompRename: true},
			StrmWriter: stubStrmWriterForScrape{},
			Scraper:    scraper,
			Refresher:  refresher,
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:      "u115",
			SrcPath:         "/Offline/Demo.Show.S01E01.mkv",
			SrcRemoteFileID: "main-fid-1",
			SrcPickCode:     "pc-1",
			DestStorage:     "u115",
			StorageSlug:     "u115",
			MediaRelPath:    rel,
			Mode:            TransferModeCloud115Move,
			Scraping:        true,
			Season:          1,
			HasSeason:       true,
			Episodes:        []int{1},
			CompanionFiles: []CompanionFile{
				{RemoteFileID: "sub-fid-1", TargetName: "Demo Show - S01E01.zh.ass"},
			},
			Media: &domain.MediaInfo{Title: "Demo Show", Year: "2025", Type: domain.MediaTypeTV, TMDBID: 2002},
		})
		if err == nil {
			t.Fatalf("云端伴生字幕失败应返回部分失败错误")
		}
		if out == nil || out.StrmPath == "" || !out.MainMediaLanded() {
			t.Fatalf("云端主视频 STRM 已落盘应满足 MainMediaLanded()=true，实际=%+v", out)
		}
		if len(scraper.outcomes) != 1 || scraper.outcomes[0].StrmPath != out.StrmPath {
			t.Fatalf("云端伴生字幕部分失败仍必须触发刮削，实际=%+v", scraper.outcomes)
		}
		if len(refresher.targets) != 1 || refresher.targets[0] != out.StrmPath {
			t.Fatalf("云端伴生字幕部分失败仍必须触发媒体服刷新，实际=%+v", refresher.targets)
		}
	})

	t.Run("cloud_bdmv_upload_passes_existing_local_mapped_dir_to_scraper", func(t *testing.T) {
		tmp := t.TempDir()
		bdSrc := filepath.Join(tmp, "dl", "Demo.Movie.BDMV")
		if err := os.MkdirAll(filepath.Join(bdSrc, "BDMV", "STREAM"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bdSrc, "BDMV", "index.bdmv"), []byte("INDX"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bdSrc, "BDMV", "STREAM", "00001.m2ts"), []byte("stream"), 0o644); err != nil {
			t.Fatal(err)
		}

		strmRoot := filepath.Join(tmp, "strm")
		rel, err := domain.NewMediaRelPath("Movies/Demo Movie (2025)")
		if err != nil {
			t.Fatal(err)
		}
		localMappedDir := filepath.Join(strmRoot, "Movies", "Demo Movie (2025)")
		if err := os.MkdirAll(localMappedDir, 0o755); err != nil {
			t.Fatal(err)
		}

		scraper := &spyTransferScraper{}
		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{CloudRoot: "/CloudMedia", StrmRoot: strmRoot},
			CloudExec: &mockCloudScrapeExec{},
			Scraper:   scraper,
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:   "local",
			SrcPath:      bdSrc,
			DestStorage:  "u115",
			StorageSlug:  "u115",
			MediaRelPath: rel,
			Mode:         TransferModeLocalUpload115,
			Scraping:     true,
			Media:        &domain.MediaInfo{Title: "Demo Movie", Year: "2025", Type: domain.MediaTypeMovie, TMDBID: 3003},
		})
		if err != nil {
			t.Fatalf("cloud BDMV Execute failed: %v", err)
		}
		if out.StrmPath != localMappedDir {
			t.Fatalf("云盘 BDMV 本地映射目录存在时应回填 StrmPath=%q，实际=%q", localMappedDir, out.StrmPath)
		}
		if len(scraper.outcomes) != 1 || scraper.outcomes[0].StrmPath != localMappedDir {
			t.Fatalf("云盘 BDMV 刮削应收到本地映射目录 %q，实际=%+v", localMappedDir, scraper.outcomes)
		}
	})
}
