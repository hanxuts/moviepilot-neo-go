package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func mustWriteFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestFindSiblingMediaSidecars_VideoAndStrmAndLongerStemProtection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Demo Show (2025)", "Season 01")
	primaryVideo := filepath.Join(dir, "Demo Show - S01E01.mkv")
	primaryStrm := filepath.Join(dir, "Demo Show - S01E02.strm")
	longerVideo := filepath.Join(dir, "Demo Show - S01E01.PROPER.mkv")
	longerStrm := filepath.Join(dir, "Demo Show - S01E02.REPACK.strm")

	// 应匹配 primaryVideo 的伴生文件
	videoSubs := []string{
		filepath.Join(dir, "Demo Show - S01E01.ass"),
		filepath.Join(dir, "Demo Show - S01E01.zh-cn.ass"),
		filepath.Join(dir, "Demo Show - S01E01.chs&eng.srt"),
		filepath.Join(dir, "Demo Show - S01E01.jpn.mka"),
	}
	videoScrape := []string{
		filepath.Join(dir, "Demo Show - S01E01.nfo"),
		filepath.Join(dir, "Demo Show - S01E01-thumb.jpg"),
		filepath.Join(dir, "Demo Show - S01E01-poster.png"),
		filepath.Join(dir, "Demo Show - S01E01-fanart.webp"),
		filepath.Join(dir, "Demo Show - S01E01-backdrop1.jpg"),
		filepath.Join(dir, "Demo Show - S01E01-clearlogo.png"),
		filepath.Join(dir, "Demo Show - S01E01-landscape.jpg"),
		filepath.Join(dir, "Demo Show - S01E01-disc.png"),
		filepath.Join(dir, "Demo Show - S01E01-banner.jpg"),
		filepath.Join(dir, "Demo Show - S01E01-mediainfo.json"),
		filepath.Join(dir, "Demo Show - S01E01-320-10.bif"),
		filepath.Join(dir, "Demo Show - S01E01.tbn"),
		filepath.Join(dir, "Demo Show - S01E01.jpg"),
	}
	// 应匹配 primaryStrm 的伴生文件
	strmExpected := []string{
		filepath.Join(dir, "Demo Show - S01E02.zh-cn.ass"),
		filepath.Join(dir, "Demo Show - S01E02.nfo"),
		filepath.Join(dir, "Demo Show - S01E02-thumb.jpg"),
		filepath.Join(dir, "Demo Show - S01E02-mediainfo.json"),
	}
	// 绝对不能误匹配的文件（更长同前缀主文件伴生、共享目录资产、用户无关文件）
	protected := []string{
		longerVideo,
		filepath.Join(dir, "Demo Show - S01E01.PROPER.zh.ass"),
		filepath.Join(dir, "Demo Show - S01E01.PROPER.nfo"),
		filepath.Join(dir, "Demo Show - S01E01.PROPER-thumb.jpg"),
		longerStrm,
		filepath.Join(dir, "Demo Show - S01E02.REPACK.zh.ass"),
		filepath.Join(dir, "Demo Show - S01E02.REPACK.nfo"),
		filepath.Join(dir, "poster.jpg"),
		filepath.Join(dir, "fanart.jpg"),
		filepath.Join(dir, "season.nfo"),
		filepath.Join(dir, "tvshow.nfo"),
		filepath.Join(dir, "notes.pdf"),
	}

	mustWriteFile(t, primaryVideo, "v1")
	mustWriteFile(t, primaryStrm, "http://127.0.0.1/e2")
	for _, p := range append(append(append(append([]string{}, videoSubs...), videoScrape...), strmExpected...), protected...) {
		mustWriteFile(t, p, "data")
	}

	// 1. includeScrapeAssets=false 仅返回字幕与音轨
	gotSubsOnly := FindSiblingMediaSidecars(primaryVideo, false)
	wantSubsOnly := append([]string(nil), videoSubs...)
	sort.Strings(wantSubsOnly)
	if !reflect.DeepEqual(gotSubsOnly, wantSubsOnly) {
		t.Fatalf("includeScrapeAssets=false 不符:\ngot =%v\nwant=%v", gotSubsOnly, wantSubsOnly)
	}

	// 2. includeScrapeAssets=true 返回全部字幕+刮削伴生，绝不误伤更长主文件与共享图片
	gotAll := FindSiblingMediaSidecars(primaryVideo, true)
	wantAll := append(append([]string(nil), videoSubs...), videoScrape...)
	sort.Strings(wantAll)
	if !reflect.DeepEqual(gotAll, wantAll) {
		t.Fatalf("includeScrapeAssets=true 不符:\ngot =%v\nwant=%v", gotAll, wantAll)
	}

	// 3. FindSiblingScrapeAssets 仅返回刮削资产（保留外挂字幕）
	gotScrapeOnly := FindSiblingScrapeAssets(primaryVideo)
	wantScrapeOnly := append([]string(nil), videoScrape...)
	sort.Strings(wantScrapeOnly)
	if !reflect.DeepEqual(gotScrapeOnly, wantScrapeOnly) {
		t.Fatalf("FindSiblingScrapeAssets 不符:\ngot =%v\nwant=%v", gotScrapeOnly, wantScrapeOnly)
	}

	// 4. .strm 主文件同样支持全套伴生匹配且保护更长 .strm 伴生
	gotStrm := FindSiblingMediaSidecars(primaryStrm, true)
	sort.Strings(strmExpected)
	if !reflect.DeepEqual(gotStrm, strmExpected) {
		t.Fatalf(".strm 伴生匹配不符:\ngot =%v\nwant=%v", gotStrm, strmExpected)
	}
}

func TestCleanupOrphanLibraryParents_CascadeAndFailClosed(t *testing.T) {
	t.Run("多季剧集删光S01保留共享元数据_删光全部季后级联清净并止步库根", func(t *testing.T) {
		libRoot := filepath.Join(t.TempDir(), "library")
		showDir := filepath.Join(libRoot, "Demo Show (2025)")
		s1Dir := filepath.Join(showDir, "Season 01")
		s2Dir := filepath.Join(showDir, "Season 02")

		// 剧集共享元数据
		tvshowNFO := filepath.Join(showDir, "tvshow.nfo")
		showPoster := filepath.Join(showDir, "poster.jpg")
		showFanart := filepath.Join(showDir, "fanart.jpg")
		showLogo := filepath.Join(showDir, "clearlogo.png")
		mustWriteFile(t, tvshowNFO, "<tvshow/>")
		mustWriteFile(t, showPoster, "poster")
		mustWriteFile(t, showFanart, "fanart")
		mustWriteFile(t, showLogo, "logo")

		// Season 01 仅剩孤立元数据与系统垃圾
		mustWriteFile(t, filepath.Join(s1Dir, "season.nfo"), "<season/>")
		mustWriteFile(t, filepath.Join(s1Dir, "season01-poster.jpg"), "s1poster")
		mustWriteFile(t, filepath.Join(s1Dir, ".DS_Store"), "ds")
		mustWriteFile(t, filepath.Join(s1Dir, "Thumbs.db"), "thumbs")

		// Season 02 仍有存活正片
		s2Video := filepath.Join(s2Dir, "Demo Show - S02E01.mkv")
		mustWriteFile(t, s2Video, "ep")
		mustWriteFile(t, filepath.Join(s2Dir, "season.nfo"), "<season2/>")

		removed1 := CleanupOrphanLibraryParents(s1Dir, []string{libRoot})
		if len(removed1) != 1 || removed1[0] != s1Dir {
			t.Fatalf("期望仅回收 Season 01，实际=%v", removed1)
		}
		if _, err := os.Stat(s1Dir); !os.IsNotExist(err) {
			t.Fatalf("Season 01 应已删除: %v", err)
		}
		// Season 02 存活，剧集共享元数据必须完好保留
		for _, keep := range []string{showDir, tvshowNFO, showPoster, showFanart, showLogo, s2Video} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("Season 02 存活时不得误删 %s: %v", keep, err)
			}
		}

		// 现在移除 Season 02 最后正片，级联回收 Season 02 + 剧集根目录，但绝不删 libRoot
		if err := os.Remove(s2Video); err != nil {
			t.Fatal(err)
		}
		removed2 := CleanupOrphanLibraryParents(s2Dir, []string{libRoot})
		if len(removed2) != 2 {
			t.Fatalf("期望级联回收 Season 02 与剧集目录，实际=%v", removed2)
		}
		if _, err := os.Stat(showDir); !os.IsNotExist(err) {
			t.Fatalf("删光全部季后剧集目录应已回收: %v", err)
		}
		if _, err := os.Stat(libRoot); err != nil {
			t.Fatalf("媒体库根目录绝不可被删除: %v", err)
		}
	})

	t.Run("目录内存在用户未知文件或BDMV原盘时Fail-Closed绝不清空", func(t *testing.T) {
		libRoot := filepath.Join(t.TempDir(), "library")
		// Case A: 用户手放 .zip / .pdf
		movieZipDir := filepath.Join(libRoot, "Archive Movie (2025)")
		userZip := filepath.Join(movieZipDir, "booklet.zip")
		movieNFO := filepath.Join(movieZipDir, "movie.nfo")
		mustWriteFile(t, userZip, "zip")
		mustWriteFile(t, movieNFO, "<movie/>")

		removedZip := CleanupOrphanLibraryParents(movieZipDir, []string{libRoot})
		if len(removedZip) != 0 {
			t.Fatalf("含未知 .zip 时必须 Fail-Closed 不清理，实际=%v", removedZip)
		}
		if _, err := os.Stat(userZip); err != nil {
			t.Fatalf("用户未知 .zip 被误删: %v", err)
		}
		if _, err := os.Stat(movieNFO); err != nil {
			t.Fatalf("Fail-Closed 时同目录元数据应保持原样: %v", err)
		}

		// Case B: 同剧集下仍有存活 BDMV 原盘
		showDir := filepath.Join(libRoot, "Bluray Show (2025)")
		bdmvDir := filepath.Join(showDir, "Disc 01", "BDMV", "STREAM")
		mustWriteFile(t, filepath.Join(bdmvDir, "00001.m2ts"), "stream")
		mustWriteFile(t, filepath.Join(showDir, "tvshow.nfo"), "<tvshow/>")
		emptyS2 := filepath.Join(showDir, "Season 02")
		mustWriteFile(t, filepath.Join(emptyS2, "season.nfo"), "<s2/>")

		removedBD := CleanupOrphanLibraryParents(emptyS2, []string{libRoot})
		if len(removedBD) != 1 || removedBD[0] != emptyS2 {
			t.Fatalf("仅应回收空季目录 Season 02，实际=%v", removedBD)
		}
		if _, err := os.Stat(filepath.Join(showDir, "tvshow.nfo")); err != nil {
			t.Fatalf("存在存活 BDMV 原盘时剧集 tvshow.nfo 必须保留: %v", err)
		}
	})

	t.Run("禁止越界删除根目录本身或符号链接目录", func(t *testing.T) {
		tmp := t.TempDir()
		libRoot := filepath.Join(tmp, "library")
		outside := filepath.Join(tmp, "outside")
		mustWriteFile(t, filepath.Join(outside, "movie.nfo"), "<movie/>")
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(libRoot, "escape-link")
		if err := os.Symlink(outside, symDir); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		if got := CleanupOrphanLibraryParents(symDir, []string{libRoot}); len(got) != 0 {
			t.Fatalf("符号链接目录绝不可清理，实际=%v", got)
		}
		if got := CleanupOrphanLibraryParents(libRoot, []string{libRoot}); len(got) != 0 {
			t.Fatalf("根目录本身绝不可清理，实际=%v", got)
		}
		if _, err := os.Stat(filepath.Join(outside, "movie.nfo")); err != nil {
			t.Fatalf("越界符号链接目标被误删: %v", err)
		}
	})
}

func TestUpgradeReplace_CleansOldScrapeSidecarsAndCrossDirOrphanParents(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	localRoot := filepath.Join(tmpDir, "library")
	rawDir := filepath.Join(tmpDir, "downloads")

	// 旧目录与旧文件 + 全套刮削伴生 + 季/剧集孤立元数据
	oldShowDir := filepath.Join(localRoot, "Wrong Show (2025)")
	oldSeasonDir := filepath.Join(oldShowDir, "Season 01")
	oldVideo := filepath.Join(oldSeasonDir, "Wrong Show - S01E01.mkv")
	oldNFO := filepath.Join(oldSeasonDir, "Wrong Show - S01E01.nfo")
	oldThumb := filepath.Join(oldSeasonDir, "Wrong Show - S01E01-thumb.jpg")
	oldMI := filepath.Join(oldSeasonDir, "Wrong Show - S01E01-mediainfo.json")
	oldMKA := filepath.Join(oldSeasonDir, "Wrong Show - S01E01.jpn.mka")
	mustWriteFile(t, oldVideo, "old-video")
	mustWriteFile(t, oldNFO, "<episodedetails/>")
	mustWriteFile(t, oldThumb, "thumb")
	mustWriteFile(t, oldMI, "{}")
	mustWriteFile(t, oldMKA, "mka")
	mustWriteFile(t, filepath.Join(oldSeasonDir, "season.nfo"), "<season/>")
	mustWriteFile(t, filepath.Join(oldShowDir, "tvshow.nfo"), "<tvshow/>")
	mustWriteFile(t, filepath.Join(oldShowDir, "poster.jpg"), "poster")

	newSrc := filepath.Join(rawDir, "Right.Show.S01E01.mkv")
	mustWriteFile(t, newSrc, "new-video")

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: localRoot},
		LocalExec: &reorgLocalExec{},
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("Right Show (2025)/Season 01/Right Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		Mode:          TransferModeLocalCopy,
		SrcStorage:    "local",
		SrcPath:       newSrc,
		DestStorage:   "local",
		DestRoot:      localRoot,
		MediaRelPath:  rel,
		ReplaceReason: "upgrade",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{
				LogID:       77,
				Dest:        oldVideo,
				DestStorage: "local",
			},
		},
	})
	if err != nil || !out.Status {
		t.Fatalf("洗版跨目录重整理失败: err=%v out=%+v", err, out)
	}
	for _, gone := range []string{oldVideo, oldNFO, oldThumb, oldMI, oldMKA, oldSeasonDir, oldShowDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("期望旧文件/孤立旧目录已清理(%s): err=%v", gone, err)
		}
	}
	if _, err := os.Stat(out.DestPath); err != nil {
		t.Fatalf("新目标视频应完好存在: %v", err)
	}
	if _, err := os.Stat(localRoot); err != nil {
		t.Fatalf("媒体库根目录绝不可被删除: %v", err)
	}
}

type mockCleanupGuardDownloader struct {
	name     string
	torrents []downloader.TorrentItem
	files    map[string][]downloader.TorrentFile
	listErr  error
	filesErr error
}

func (m *mockCleanupGuardDownloader) Name() string                      { return m.name }
func (m *mockCleanupGuardDownloader) Type() string                      { return downloader.TypeQBittorrent }
func (m *mockCleanupGuardDownloader) Ping(context.Context) (string, error) { return "v5.3.0", nil }
func (m *mockCleanupGuardDownloader) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return append([]downloader.TorrentItem(nil), m.torrents...), nil
}
func (m *mockCleanupGuardDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (m *mockCleanupGuardDownloader) StartTorrents(context.Context, []string) error { return nil }
func (m *mockCleanupGuardDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (m *mockCleanupGuardDownloader) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (m *mockCleanupGuardDownloader) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (m *mockCleanupGuardDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (m *mockCleanupGuardDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (m *mockCleanupGuardDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (m *mockCleanupGuardDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	if m.filesErr != nil {
		return nil, m.filesErr
	}
	return append([]downloader.TorrentFile(nil), m.files[hash]...), nil
}
func (m *mockCleanupGuardDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (m *mockCleanupGuardDownloader) Reannounce(context.Context, []string) error { return nil }

func TestCleanupHarmlessSourceDirParents_Matrix(t *testing.T) {
	ctx := context.Background()

	t.Run("无害PT杂项与噪音样片全部清理并回收目录_止步下载根目录", func(t *testing.T) {
		dlRoot := filepath.Join(t.TempDir(), "downloads")
		torDir := filepath.Join(dlRoot, "Demo.Show.S01E01.1080p")
		mustWriteFile(t, filepath.Join(torDir, "README.txt"), "readme")
		mustWriteFile(t, filepath.Join(torDir, "info.nfo"), "nfo")
		mustWriteFile(t, filepath.Join(torDir, "release.html"), "<html/>")
		mustWriteFile(t, filepath.Join(torDir, "check.sfv"), "sfv")
		mustWriteFile(t, filepath.Join(torDir, "site.url"), "url")
		mustWriteFile(t, filepath.Join(torDir, ".DS_Store"), "ds")
		mustWriteFile(t, filepath.Join(torDir, "Sample", "sample.mkv"), "sample")
		mustWriteFile(t, filepath.Join(torDir, "Subs", "leftover.srt"), "srt")
		mustWriteFile(t, filepath.Join(torDir, "Proof", "proof.jpg"), "jpg")

		removed := CleanupHarmlessSourceDirParents(filepath.Join(torDir, "Subs"), []string{dlRoot}, nil)
		if len(removed) < 2 {
			t.Fatalf("期望回收 Subs 与种子目录，实际=%v", removed)
		}
		if _, err := os.Stat(torDir); !os.IsNotExist(err) {
			t.Fatalf("仅剩无害 PT 杂项的种子目录应已回收: %v", err)
		}
		if _, err := os.Stat(dlRoot); err != nil {
			t.Fatalf("下载根目录绝不可被删除: %v", err)
		}
	})

	t.Run("未移完正片_未知zip_多集Subs邻集字幕均Fail-Closed保护", func(t *testing.T) {
		dlRoot := filepath.Join(t.TempDir(), "downloads")

		// 1. 存在未移完正片
		liveDir := filepath.Join(dlRoot, "Live.Show.S01")
		liveSubDir := filepath.Join(liveDir, "Subs")
		e2Video := filepath.Join(liveDir, "Live.Show.S01E02.mkv")
		e2Sub := filepath.Join(liveSubDir, "Live.Show.S01E02.zh.ass")
		mustWriteFile(t, e2Video, "ep2")
		mustWriteFile(t, e2Sub, "ep2-sub")
		mustWriteFile(t, filepath.Join(liveDir, "README.txt"), "txt")

		// 从 Subs/ 开始清理时，因父目录仍有 E02 正片，Subs/ 下邻集字幕不得被误删
		if got := CleanupHarmlessSourceDirParents(liveSubDir, []string{dlRoot}, nil); len(got) != 0 {
			t.Fatalf("父目录仍有存活正片时不得误删 Subs/ 邻集字幕，实际=%v", got)
		}
		if _, err := os.Stat(e2Sub); err != nil {
			t.Fatalf("邻集字幕被误删: %v", err)
		}

		// 2. 存在未知 .zip 文件
		zipDir := filepath.Join(dlRoot, "User.Archive")
		userZip := filepath.Join(zipDir, "extras.zip")
		mustWriteFile(t, userZip, "zip")
		mustWriteFile(t, filepath.Join(zipDir, "README.txt"), "txt")
		if got := CleanupHarmlessSourceDirParents(zipDir, []string{dlRoot}, nil); len(got) != 0 {
			t.Fatalf("含未知 .zip 时必须 Fail-Closed 不删，实际=%v", got)
		}
		if _, err := os.Stat(userZip); err != nil {
			t.Fatalf("未知 .zip 被误删: %v", err)
		}
	})

	t.Run("2层挂载路径如downloads下种子目录允许清理且严守根边界", func(t *testing.T) {
		if _, ok := isStrictlyUnderAnyCleanupRoot("/downloads/Show.S01E01", []string{"/downloads"}); !ok {
			t.Fatalf("期望 2 层挂载路径 /downloads/<TorrentDir> 通过安全边界校验")
		}
		if _, ok := isStrictlyUnderAnyCleanupRoot("/downloads", []string{"/downloads"}); ok {
			t.Fatalf("下载根目录 /downloads 本身绝不可通过边界校验")
		}
	})

	t.Run("活跃种子占用与跨下载器查询异常均Fail-Closed阻止清理", func(t *testing.T) {
		dlRoot := filepath.Join(t.TempDir(), "downloads")
		torDir := filepath.Join(dlRoot, "Seeded.Show.S01E01")
		mustWriteFile(t, filepath.Join(torDir, "README.txt"), "txt")

		// 情况 A：存在同目录活跃辅种
		activeDrv := &mockCleanupGuardDownloader{
			name: "qb-seed",
			torrents: []downloader.TorrentItem{
				{
					Hash:        strings.Repeat("1", 40),
					Name:        "Seeded.Show.S01E01",
					SavePath:    dlRoot,
					ContentPath: torDir,
				},
			},
		}
		mgrActive := downloader.NewMultiManager(nil)
		mgrActive.RegisterDriver(downloader.InstanceConfig{Name: "qb-seed", Type: downloader.TypeQBittorrent, Enabled: true}, activeDrv)
		guardActive := NewActiveTorrentDirGuard(ctx, mgrActive)
		if got := CleanupHarmlessSourceDirParents(torDir, []string{dlRoot}, guardActive); len(got) != 0 {
			t.Fatalf("存在活跃辅种占用时绝不可清理，实际=%v", got)
		}
		if _, err := os.Stat(torDir); err != nil {
			t.Fatalf("活跃辅种目录被误删: %v", err)
		}

		// 情况 B：下载器查询报错 → Fail-Closed 阻止清理
		errDrv := &mockCleanupGuardDownloader{
			name:    "qb-down",
			listErr: errors.New("connection refused"),
		}
		mgrErr := downloader.NewMultiManager(nil)
		mgrErr.RegisterDriver(downloader.InstanceConfig{Name: "qb-down", Type: downloader.TypeQBittorrent, Enabled: true}, errDrv)
		guardErr := NewActiveTorrentDirGuard(ctx, mgrErr)
		if got := CleanupHarmlessSourceDirParents(torDir, []string{dlRoot}, guardErr); len(got) != 0 {
			t.Fatalf("下载器查询异常时必须 Fail-Closed 阻止清理，实际=%v", got)
		}
	})
}

type linkedCleanupCopyLocalExec struct{}

func (linkedCleanupCopyLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

func TestCrossStorageMoveCleanupMovedLocalSource_RemovesSubsSubdir(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlRoot := filepath.Join(tmpDir, "downloads")
	torDir := filepath.Join(dlRoot, "CloudMove.Show.S01E01")
	subDir := filepath.Join(torDir, "Subs")
	srcVideo := filepath.Join(torDir, "CloudMove.Show.S01E01.mkv")
	srcSub := filepath.Join(subDir, "CloudMove.Show.S01E01.zh.ass")
	mustWriteFile(t, srcVideo, "video")
	mustWriteFile(t, srcSub, "sub")
	mustWriteFile(t, filepath.Join(torDir, "README.txt"), "release notes")

	cloudExec := &reorgMockCloudExec{
		uploadRes: &CloudUploadResult{
			RemoteFileID: "fid_move_01",
			PickCode:     "pc_move_01",
			Rapid:        true,
			FileSize:     5,
		},
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "library"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:  linkedCleanupCopyLocalExec{},
		CloudExec:  cloudExec,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  newReorgMockStrmStore(),
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("CloudMove Show (2025)/Season 01/CloudMove Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115,
		SrcStorage:   "local",
		SrcPath:      srcVideo,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		SourceRoot:   dlRoot,
		DeleteSource: true,
		MediaRelPath: rel,
		CompanionFiles: []CompanionFile{
			{SrcPath: srcSub, TargetName: "CloudMove Show - S01E01.zh.ass"},
		},
	})
	if err != nil || !out.Status {
		t.Fatalf("跨存储 move 上传失败: err=%v out=%+v", err, out)
	}
	if _, err := os.Stat(subDir); !os.IsNotExist(err) {
		t.Fatalf("跨存储 move 删完 Subs/ 下伴生字幕后应同步回收 Subs/: %v", err)
	}
	if _, err := os.Stat(torDir); !os.IsNotExist(err) {
		t.Fatalf("含无害 README.txt 的源目录应一并回收: %v", err)
	}
	if _, err := os.Stat(dlRoot); err != nil {
		t.Fatalf("下载根目录绝不可被删除: %v", err)
	}
}
