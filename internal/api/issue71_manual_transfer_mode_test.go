package api

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestResolveManualItemTransferPolicyReadsDirectoryTransferType(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "剧集本地移动",
			"storage":         "local",
			"download_path":   "/downloads/tv",
			"library_storage": "local",
			"library_path":    "/media/tv",
			"transfer_type":   "move",
			"enabled":         true,
		},
		map[string]any{
			"name":            "电影移动",
			"storage":         "local",
			"download_path":   "/downloads/movie",
			"library_storage": "local",
			"library_path":    "/media/movie",
			"transfer_type":   "move",
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{deps: Dependencies{DB: database}}

	st1, root1, tt1 := srv.resolveManualItemTransferPolicy(ctx, "/downloads/tv/Show.S01E01.mkv", domain.MediaTypeTV, "", "", "", nil)
	if st1 != "local" || root1 != "/media/tv" || tt1 != "move" {
		t.Fatalf("unexpected local move policy: st=%q root=%q tt=%q", st1, root1, tt1)
	}
	if mode1 := resolveManualTransferMode("local", st1, tt1); mode1 != chain.TransferModeLocalMove {
		t.Fatalf("expected TransferModeLocalMove, got %q", mode1)
	}

	st2, root2, tt2 := srv.resolveManualItemTransferPolicy(ctx, "/downloads/movie/Test.Movie.2026.mkv", domain.MediaTypeMovie, "", "", "", nil)
	if st2 != "local" || root2 != "/media/movie" || tt2 != "move" {
		t.Fatalf("unexpected local movie move policy: st=%q root=%q tt=%q", st2, root2, tt2)
	}
	if mode2 := resolveManualTransferMode("local", st2, tt2); mode2 != chain.TransferModeLocalMove {
		t.Fatalf("expected TransferModeLocalMove, got %q", mode2)
	}
}
