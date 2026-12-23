package api

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

const issue258TVRenameFormat = "{{title}}{% if year %} ({{year}}){% endif %}/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}.{{videoCodec}}.{{releaseGroup}}{{fileExt}}"

type issue258StubMetadata struct {
	media        *domain.MediaInfo
	seenParsed   []*domain.ParsedMedia
}

func (m *issue258StubMetadata) SearchMedia(context.Context, string, domain.MediaType, int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (m *issue258StubMetadata) RecognizeMedia(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if parsed != nil {
		cp := *parsed
		m.seenParsed = append(m.seenParsed, &cp)
	}
	if m.media == nil {
		return nil, nil
	}
	out := *m.media
	return &out, nil
}

func (m *issue258StubMetadata) GetMediaDetail(context.Context, string, string, domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}

func (m *issue258StubMetadata) GetEpisodeAirDates(context.Context, int, int, int, string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}

func (m *issue258StubMetadata) GetEpisodeGroups(context.Context, int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}

func (m *issue258StubMetadata) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func newIssue258TestServer(t *testing.T, tvFormat string, stubMeta *issue258StubMetadata) (*Server, *metainfo.Engine) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue258.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if tvFormat != "" {
		if err := database.SetConfig(ctx, "TV_RENAME_FORMAT", tvFormat); err != nil {
			t.Fatalf("写入 TV_RENAME_FORMAT 失败: %v", err)
		}
	}

	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	deps := Dependencies{
		DB:         database,
		Recognizer: engine,
		LexEngine:  engine,
	}
	if stubMeta != nil {
		deps.MediaChain = chain.NewMediaChain(engine, stubMeta)
	}
	return &Server{deps: deps}, engine
}

func renderSingleFileExpectedName(
	t *testing.T,
	engine *metainfo.Engine,
	fileName string,
	dirChain []string,
	media *domain.MediaInfo,
	tpl string,
) string {
	t.Helper()
	parsed, err := engine.Parse(context.Background(), fileName, "", dirChain, true)
	if err != nil || parsed == nil {
		t.Fatalf("单文件识别失败: err=%v parsed=%v", err, parsed)
	}
	m := media
	if m == nil {
		m = &domain.MediaInfo{
			Title: strings.TrimSpace(parsed.Title),
			Year:  parsed.Year,
			Type:  domain.MediaTypeTV,
		}
	}
	ext := filepath.Ext(fileName)
	ctxMap := metainfo.BuildRenameContext(parsed, m, ext)
	rendered, err := metainfo.RenderRenamePath(tpl, ctxMap, "")
	if err != nil || strings.TrimSpace(rendered) == "" {
		t.Fatalf("单文件模板渲染失败: err=%v rendered=%q", err, rendered)
	}
	normOut := strings.Trim(strings.ReplaceAll(rendered, `\`, "/"), "/")
	return strings.TrimSpace(path.Base(normOut))
}

func TestDirChainFor(t *testing.T) {
	const (
		renamedDir = "世界巨星 (2023)"
		origDir    = "[BDrip] World Dai Star S01 [7³ACG]"
	)

	cases := []struct {
		name           string
		rootDirName    string
		fallbackDir    string
		virtualRelPath string
		want           []string
	}{
		{
			name:           "根层文件无相对前缀保留双目录线索且原始发布目录居尾",
			rootDirName:    renamedDir,
			fallbackDir:    origDir,
			virtualRelPath: "ep02.mkv",
			want:           []string{renamedDir, origDir},
		},
		{
			name:           "根层文件带当前目录前缀不重复且原始目录在作品目录位",
			rootDirName:    renamedDir,
			fallbackDir:    origDir,
			virtualRelPath: renamedDir + "/ep02.mkv",
			want:           []string{renamedDir, origDir},
		},
		{
			name:           "根层文件带原始目录前缀去重不重复拼接",
			rootDirName:    renamedDir,
			fallbackDir:    origDir,
			virtualRelPath: origDir + "/ep02.mkv",
			want:           []string{renamedDir, origDir},
		},
		{
			name:           "Season 1 子目录文件保持祖父到父目录顺序",
			rootDirName:    renamedDir,
			fallbackDir:    origDir,
			virtualRelPath: renamedDir + "/Season 1/ep02.mkv",
			want:           []string{renamedDir, origDir, "Season 1"},
		},
		{
			name:           "超过四段深层子目录截取末尾四段",
			rootDirName:    renamedDir,
			fallbackDir:    origDir,
			virtualRelPath: renamedDir + "/Season 1/SubA/SubB/ep02.mkv",
			want:           []string{origDir, "Season 1", "SubA", "SubB"},
		},
		{
			name:           "原始目录与当前目录相同时去重为单段",
			rootDirName:    origDir,
			fallbackDir:    origDir,
			virtualRelPath: origDir + "/Season 1/ep02.mkv",
			want:           []string{origDir, "Season 1"},
		},
		{
			name:           "当前目录与原始目录均为空或无效字符时保持 extractDirChain 原行为",
			rootDirName:    ".",
			fallbackDir:    "/",
			virtualRelPath: "Anime/Season 1/ep02.mkv",
			want:           []string{"Anime", "Season 1"},
		},
		{
			name:           "均为空且无相对前缀返回 nil",
			rootDirName:    "",
			fallbackDir:    "",
			virtualRelPath: "ep02.mkv",
			want:           nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newDirMediaCache(nil, context.Background(), tc.rootDirName, tc.fallbackDir)
			got := cache.dirChainFor(tc.virtualRelPath)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("dirChainFor(%q) = %#v, want %#v", tc.virtualRelPath, got, tc.want)
			}
		})
	}
}

func TestIssue258_AutoRenameDirFilesLocal_RenamedDirRetainsReleaseGroup(t *testing.T) {
	const (
		origDirName    = "[BDrip] World Dai Star S01 [7³ACG]"
		renamedDirName = "世界巨星 (2023)"
		rootVideo      = "World Dai Star S01E01-[1080p][BDRIP][x265.FLAC].mkv"
		rootSub        = "World Dai Star S01E01-[1080p][BDRIP][x265.FLAC].zh.ass"
		seasonVideo    = "World Dai Star S01E02-[1080p][BDRIP][x265.FLAC].mkv"
		seasonSub      = "World Dai Star S01E02-[1080p][BDRIP][x265.FLAC].zh.ass"
	)

	stubMedia := &domain.MediaInfo{
		Title: "世界巨星",
		Year:  "2023",
		Type:  domain.MediaTypeTV,
	}
	stubMeta := &issue258StubMetadata{media: stubMedia}
	srv, engine := newIssue258TestServer(t, issue258TVRenameFormat, stubMeta)

	// 模拟目录已从原始发布名改名为规范目录名，目录根层与 Season 1 子目录各含视频及伴生字幕
	workRoot := filepath.Join(t.TempDir(), renamedDirName)
	seasonDir := filepath.Join(workRoot, "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(workRoot, rootVideo),
		filepath.Join(workRoot, rootSub),
		filepath.Join(seasonDir, seasonVideo),
		filepath.Join(seasonDir, seasonSub),
	} {
		if err := os.WriteFile(p, []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	summary := srv.autoRenameDirFilesLocal(context.Background(), workRoot, origDirName)
	if summary.RenamedFiles != 2 || summary.RenamedSubtitles != 2 || summary.FailedFiles != 0 {
		t.Fatalf("批量重命名汇总不符预期: %+v", summary)
	}

	// 验证 resolveRootMedia 按新目录名识别且未被旧发布目录名污染
	if len(stubMeta.seenParsed) == 0 {
		t.Fatalf("预期触发目录级作品元数据识别")
	}
	if stubMeta.seenParsed[0].Title != "世界巨星" || stubMeta.seenParsed[0].Year != "2023" {
		t.Fatalf("resolveRootMedia 识别结果被污染: got title=%q year=%q", stubMeta.seenParsed[0].Title, stubMeta.seenParsed[0].Year)
	}

	// 对比单文件识别路径（Recognizer.Parse 带原始发布目录链）渲染结果完全一致
	wantRootVideo := renderSingleFileExpectedName(t, engine, rootVideo, []string{renamedDirName, origDirName}, stubMedia, issue258TVRenameFormat)
	wantSeasonVideo := renderSingleFileExpectedName(t, engine, seasonVideo, []string{renamedDirName, origDirName, "Season 1"}, stubMedia, issue258TVRenameFormat)
	if !strings.Contains(wantRootVideo, "7³ACG") || !strings.Contains(wantSeasonVideo, "7³ACG") {
		t.Fatalf("单文件基准渲染未包含 7³ACG: root=%q season=%q", wantRootVideo, wantSeasonVideo)
	}

	wantRootSub := strings.TrimSuffix(wantRootVideo, filepath.Ext(wantRootVideo)) + ".zh.ass"
	wantSeasonSub := strings.TrimSuffix(wantSeasonVideo, filepath.Ext(wantSeasonVideo)) + ".zh.ass"

	for _, expectedPath := range []string{
		filepath.Join(workRoot, wantRootVideo),
		filepath.Join(workRoot, wantRootSub),
		filepath.Join(seasonDir, wantSeasonVideo),
		filepath.Join(seasonDir, wantSeasonSub),
	} {
		if _, err := os.Stat(expectedPath); err != nil {
			t.Fatalf("期望重命名产物缺失 %q: %v", filepath.Base(expectedPath), err)
		}
	}

	// 无 MediaChain（纯 NeoLex 目录链识别）下同样应同时保留新目录片名/年份与原始发布目录的 7³ACG
	t.Run("pure_neolex_without_mediachain", func(t *testing.T) {
		pureSrv, pureEngine := newIssue258TestServer(t, issue258TVRenameFormat, nil)
		pureRoot := filepath.Join(t.TempDir(), renamedDirName)
		pureSeason := filepath.Join(pureRoot, "Season 1")
		if err := os.MkdirAll(pureSeason, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pureSeason, seasonVideo), []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := pureSrv.autoRenameDirFilesLocal(context.Background(), pureRoot, origDirName)
		if sum.RenamedFiles != 1 || sum.FailedFiles != 0 {
			t.Fatalf("纯 NeoLex 路径批量重命名汇总不符: %+v", sum)
		}
		wantPure := renderSingleFileExpectedName(t, pureEngine, seasonVideo, []string{renamedDirName, origDirName, "Season 1"}, nil, issue258TVRenameFormat)
		if !strings.Contains(wantPure, "7³ACG") {
			t.Fatalf("纯 NeoLex 单文件基准渲染未包含 7³ACG: %q", wantPure)
		}
		if _, err := os.Stat(filepath.Join(pureSeason, wantPure)); err != nil {
			t.Fatalf("纯 NeoLex 路径重命名产物缺失 %q: %v", wantPure, err)
		}
	})
}

func TestIssue258_AutoRenameDirFilesLocal_UnrenamedDirRetainsReleaseGroup(t *testing.T) {
	const (
		origDirName = "[BDrip] World Dai Star S01 [7³ACG]"
		rootVideo   = "World Dai Star S01E01-[1080p][BDRIP][x265.FLAC].mkv"
		rootSub     = "World Dai Star S01E01-[1080p][BDRIP][x265.FLAC].zh.ass"
		seasonVideo = "World Dai Star S01E02-[1080p][BDRIP][x265.FLAC].mkv"
		seasonSub   = "World Dai Star S01E02-[1080p][BDRIP][x265.FLAC].zh.ass"
	)

	stubMedia := &domain.MediaInfo{
		Title: "世界巨星",
		Year:  "2023",
		Type:  domain.MediaTypeTV,
	}
	stubMeta := &issue258StubMetadata{media: stubMedia}
	srv, engine := newIssue258TestServer(t, issue258TVRenameFormat, stubMeta)

	workRoot := filepath.Join(t.TempDir(), origDirName)
	seasonDir := filepath.Join(workRoot, "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(workRoot, rootVideo),
		filepath.Join(workRoot, rootSub),
		filepath.Join(seasonDir, seasonVideo),
		filepath.Join(seasonDir, seasonSub),
	} {
		if err := os.WriteFile(p, []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	summary := srv.autoRenameDirFilesLocal(context.Background(), workRoot, origDirName)
	if summary.RenamedFiles != 2 || summary.RenamedSubtitles != 2 || summary.FailedFiles != 0 {
		t.Fatalf("未改名目录批量重命名汇总不符预期: %+v", summary)
	}
	if len(stubMeta.seenParsed) == 0 || !strings.EqualFold(strings.TrimSpace(stubMeta.seenParsed[0].Title), "World Dai Star") {
		t.Fatalf("未改名目录 resolveRootMedia 识别异常: %+v", stubMeta.seenParsed)
	}

	wantRootVideo := renderSingleFileExpectedName(t, engine, rootVideo, []string{origDirName}, stubMedia, issue258TVRenameFormat)
	wantSeasonVideo := renderSingleFileExpectedName(t, engine, seasonVideo, []string{origDirName, "Season 1"}, stubMedia, issue258TVRenameFormat)
	if !strings.Contains(wantRootVideo, "7³ACG") || !strings.Contains(wantSeasonVideo, "7³ACG") {
		t.Fatalf("单文件基准渲染未包含 7³ACG: root=%q season=%q", wantRootVideo, wantSeasonVideo)
	}

	for _, expectedPath := range []string{
		filepath.Join(workRoot, wantRootVideo),
		filepath.Join(workRoot, strings.TrimSuffix(wantRootVideo, ".mkv")+".zh.ass"),
		filepath.Join(seasonDir, wantSeasonVideo),
		filepath.Join(seasonDir, strings.TrimSuffix(wantSeasonVideo, ".mkv")+".zh.ass"),
	} {
		if _, err := os.Stat(expectedPath); err != nil {
			t.Fatalf("未改名目录期望重命名产物缺失 %q: %v", filepath.Base(expectedPath), err)
		}
	}
}
