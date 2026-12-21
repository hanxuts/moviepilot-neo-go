package downloader

import (
	"context"
	"testing"
)

func TestIssue193_CheckExistingTorrentOwnership_Matrix(t *testing.T) {
	tests := []struct {
		name            string
		input           ExistingTorrentOwnershipInput
		wantOwned       bool
		wantForeignTag  bool
		wantPathMatch   bool
		wantPathMismtch bool
	}{
		{
			name: "issue193_v3_tag_and_v3_path_blocked",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					Tags:     []string{"MOVIEPILOT"},
					SavePath: "/downloads/v3/tv",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/downloads/neo/tv",
			},
			wantOwned:       false,
			wantForeignTag:  true,
			wantPathMismtch: true,
		},
		{
			name: "custom_tag_blocks_foreign_default_tag_even_without_path_constraint",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					Tags: []string{"MOVIEPILOT"},
				},
				RequiredTags: []string{"MP-NEO"},
				ExpectedTags: []string{"MP-NEO"},
			},
			wantOwned:      false,
			wantForeignTag: true,
		},
		{
			name: "same_default_tag_blocks_mismatched_save_path",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "cccccccccccccccccccccccccccccccccccccccc",
					Tags:     []string{"MOVIEPILOT"},
					SavePath: "/downloads/v3/tv",
				},
				RequiredTags:     []string{"MOVIEPILOT"},
				ExpectedTags:     []string{"MOVIEPILOT"},
				ExpectedSavePath: "/downloads/neo/tv",
			},
			wantOwned:       false,
			wantPathMismtch: true,
		},
		{
			name: "untagged_torrent_in_external_dir_blocked",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "dddddddddddddddddddddddddddddddddddddddd",
					SavePath: "/downloads/external/movies",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/downloads/neo/tv",
				DownloadRoot:     "/downloads",
			},
			wantOwned:       false,
			wantPathMismtch: true,
		},
		{
			name: "own_tag_and_matching_subdir_case_and_trailing_slash_allowed",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
					Tags:     []string{"mp-neo", TransferredTag},
					SavePath: "/Downloads/Neo/TV/ShowA/",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/downloads/neo/tv",
			},
			wantOwned:     true,
			wantPathMatch: true,
		},
		{
			name: "manual_untagged_torrent_inside_neo_dir_allowed",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "ffffffffffffffffffffffffffffffffffffffff",
					SavePath: "/downloads/neo/tv",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/downloads/neo/tv",
			},
			wantOwned:     true,
			wantPathMatch: true,
		},
		{
			name: "known_in_neo_history_always_owned",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "1111111111111111111111111111111111111111",
					Tags:     []string{"MOVIEPILOT"},
					SavePath: "/downloads/legacy/tv",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/downloads/neo/tv",
				KnownInHistory:   true,
			},
			wantOwned:       true,
			wantForeignTag:  true,
			wantPathMismtch: true,
		},
		{
			name: "path_mappings_match_container_and_host_path",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "2222222222222222222222222222222222222222",
					Tags:     []string{"MP-NEO"},
					SavePath: "/downloads/neo/tv",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/mnt/media/downloads/neo/tv",
				PathMappings: []PathMapping{
					{RemotePrefix: "/downloads", LocalPrefix: "/mnt/media/downloads"},
				},
			},
			wantOwned:     true,
			wantPathMatch: true,
		},
		{
			name: "path_mappings_block_foreign_container_path",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "3333333333333333333333333333333333333333",
					Tags:     []string{"MOVIEPILOT"},
					SavePath: "/downloads/v3/tv",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/mnt/media/downloads/neo/tv",
				PathMappings: []PathMapping{
					{RemotePrefix: "/downloads", LocalPrefix: "/mnt/media/downloads"},
				},
			},
			wantOwned:       false,
			wantForeignTag:  true,
			wantPathMismtch: true,
		},
		{
			name: "own_custom_tag_inside_neo_download_root_sibling_subdir_allowed",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash:     "4444444444444444444444444444444444444444",
					Tags:     []string{"MP-NEO"},
					SavePath: "/downloads/neo/anime",
				},
				RequiredTags:     []string{"MP-NEO"},
				ExpectedTags:     []string{"MP-NEO"},
				ExpectedSavePath: "/downloads/neo/tv",
				DownloadRoot:     "/downloads/neo",
			},
			wantOwned:     true,
			wantPathMatch: true,
		},
		{
			name: "minimal_stub_without_paths_or_conflict_tags_backwards_compatible",
			input: ExistingTorrentOwnershipInput{
				Existing: TorrentItem{
					Hash: "5555555555555555555555555555555555555555",
				},
				ExpectedTags: []string{DefaultTorrentTag},
			},
			wantOwned: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckExistingTorrentOwnership(tc.input)
			if got.Owned != tc.wantOwned {
				t.Fatalf("Owned = %v, want %v (res=%+v)", got.Owned, tc.wantOwned, got)
			}
			if got.HasForeignMPTag != tc.wantForeignTag {
				t.Fatalf("HasForeignMPTag = %v, want %v (res=%+v)", got.HasForeignMPTag, tc.wantForeignTag, got)
			}
			if got.PathMatched != tc.wantPathMatch {
				t.Fatalf("PathMatched = %v, want %v (res=%+v)", got.PathMatched, tc.wantPathMatch, got)
			}
			if got.PathMismatched != tc.wantPathMismtch {
				t.Fatalf("PathMismatched = %v, want %v (res=%+v)", got.PathMismatched, tc.wantPathMismtch, got)
			}
		})
	}
}

type issue193LookupStubDriver struct {
	stubDriver
	items []TorrentItem
}

func (d *issue193LookupStubDriver) ListTorrents(context.Context, ListFilter) ([]TorrentItem, error) {
	return append([]TorrentItem(nil), d.items...), nil
}

func TestIssue193_FindExistingTorrentByHashes_ExactAndHybrid(t *testing.T) {
	ctx := context.Background()
	v2Full := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	v2Trunc := v2Full[:40]
	drv := &issue193LookupStubDriver{
		items: []TorrentItem{
			{Hash: "9999999999999999999999999999999999999999", SavePath: "/downloads/other"},
			{Hash: v2Trunc, InfoHashV2: v2Full, SavePath: "/downloads/v3/tv", Tags: []string{"MOVIEPILOT"}},
		},
	}

	// 非匹配 hash 不应误命中 stub 全量列表中的其他种子
	if _, _, found, err := FindExistingTorrentByHashes(ctx, drv, []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, false); err != nil || found {
		t.Fatalf("无关 hash 不应命中，got found=%v err=%v", found, err)
	}

	// 大写 64 位 v2 hash 应精确命中截断 40 位索引
	item, matchedHash, found, err := FindExistingTorrentByHashes(ctx, drv, []string{"0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"}, false)
	if err != nil || !found {
		t.Fatalf("期望命中 v2 Hybrid 种子，got found=%v err=%v", found, err)
	}
	if matchedHash != v2Trunc || item.SavePath != "/downloads/v3/tv" {
		t.Fatalf("命中结果异常: hash=%q item=%+v", matchedHash, item)
	}
}
