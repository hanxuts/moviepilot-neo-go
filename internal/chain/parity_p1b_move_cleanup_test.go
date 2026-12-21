package chain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type p1bLocalExec struct {
	failPaths map[string]error
	noopPaths map[string]bool // 返回 nil 但不写目标文件，测试二次落盘核验
	moveMode  bool
}

func (e *p1bLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, mode TransferMode) error {
	if err := e.failPaths[filepath.Clean(srcPath)]; err != nil {
		return err
	}
	if e.noopPaths[filepath.Clean(srcPath)] {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if mode == TransferModeLocalMove || e.moveMode {
		return os.Rename(srcPath, destPath)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

// TestParityP1B_D103_LocalToCloudMovePreservesUnsyncedCompanions 验证本地->云盘 move 防丢伴生数据：
// 仅删除已确认同步落盘的伴生文件，绝对保留 .mka 外挂音轨、关闭 followSubs 未同步字幕、同步失败字幕与未落盘目标，且不被空目录回收误删。
func TestParityP1B_D103_LocalToCloudMovePreservesUnsyncedCompanions(t *testing.T) {
	ctx := context.Background()

	t.Run("保留未同步mka音轨且仅删已确认落盘字幕", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		torDir := filepath.Join(dlRoot, "Sample.Movie.2025")
		srcVideo := filepath.Join(torDir, "Sample.Movie.2025.mkv")
		srcSub := filepath.Join(torDir, "Sample.Movie.2025.zh.ass")
		srcMka := filepath.Join(torDir, "Sample.Movie.2025.chs.mka")
		mustWriteFile(t, srcVideo, "video-bytes")
		mustWriteFile(t, srcSub, "sub-bytes")
		mustWriteFile(t, srcMka, "mka-audio-bytes")

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{
				LocalRoot: filepath.Join(tmp, "library"),
				CloudRoot: "/media",
				StrmRoot:  filepath.Join(tmp, "strm"),
			},
			LocalExec:  &p1bLocalExec{},
			CloudExec:  &reorgMockCloudExec{uploadRes: &CloudUploadResult{RemoteFileID: "fid-d103-1", PickCode: "pc-d103-1", Rapid: true, FileSize: 11}},
			StrmWriter: &realFileStrmWriter{},
			StrmStore:  newReorgMockStrmStore(),
		})
		defer tc.Close()

		rel, _ := domain.NewMediaRelPath("Movies/Sample Movie (2025)/Sample Movie (2025).mkv")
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
				{SrcPath: srcSub, TargetName: "Sample Movie (2025).zh.ass"},
				{SrcPath: srcMka, TargetName: "Sample Movie (2025).chs.mka"},
			},
		})
		if err != nil || !out.Status {
			t.Fatalf("Execute 失败: err=%v out=%+v", err, out)
		}
		if _, err := os.Stat(srcVideo); !os.IsNotExist(err) {
			t.Fatalf("主视频应已删源: %v", err)
		}
		if _, err := os.Stat(srcSub); !os.IsNotExist(err) {
			t.Fatalf("已同步落盘的字幕应已删源: %v", err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(out.StrmPath), "Sample Movie (2025).zh.ass")); err != nil {
			t.Fatalf("STRM 目录应存在已同步字幕: %v", err)
		}
		if _, err := os.Stat(srcMka); err != nil {
			t.Fatalf("未同步的 .mka 外挂音轨绝不可被删除: %v", err)
		}
	})

	t.Run("关闭followSubs时保留本地字幕且不被空目录回收误删", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		torDir := filepath.Join(dlRoot, "NoFollow.Movie.2025")
		srcVideo := filepath.Join(torDir, "NoFollow.Movie.2025.mkv")
		srcSub := filepath.Join(torDir, "Subs", "NoFollow.Movie.2025.zh.srt")
		mustWriteFile(t, srcVideo, "video")
		mustWriteFile(t, srcSub, "important-sub")
		mustWriteFile(t, filepath.Join(torDir, "README.txt"), "info")

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{
				LocalRoot: filepath.Join(tmp, "library"),
				CloudRoot: "/media",
				StrmRoot:  filepath.Join(tmp, "strm"),
			},
			LocalExec:           &p1bLocalExec{},
			CloudExec:           &reorgMockCloudExec{uploadRes: &CloudUploadResult{RemoteFileID: "fid-d103-2", PickCode: "pc-d103-2", Rapid: true, FileSize: 5}},
			StrmWriter:          &realFileStrmWriter{},
			StrmStore:           newReorgMockStrmStore(),
			StrmFollowSubtitles: func() bool { return false },
		})
		defer tc.Close()

		rel, _ := domain.NewMediaRelPath("Movies/NoFollow Movie (2025)/NoFollow Movie (2025).mkv")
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
				{SrcPath: srcSub, TargetName: "NoFollow Movie (2025).zh.srt"},
			},
		})
		if err != nil || !out.Status {
			t.Fatalf("Execute 失败: err=%v out=%+v", err, out)
		}
		if _, err := os.Stat(srcVideo); !os.IsNotExist(err) {
			t.Fatalf("主视频应已删源: %v", err)
		}
		if _, err := os.Stat(srcSub); err != nil {
			t.Fatalf("关闭 followSubs 未同步的本地字幕绝不可被删除（含空目录清理阶段）: %v", err)
		}
	})

	t.Run("字幕同步失败或目标未真实落盘时均保留原文件", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		torDir := filepath.Join(dlRoot, "PartialFail.Show.S01E01")
		srcVideo := filepath.Join(torDir, "PartialFail.Show.S01E01.mkv")
		srcOK := filepath.Join(torDir, "PartialFail.Show.S01E01.zh.ass")
		srcFail := filepath.Join(torDir, "PartialFail.Show.S01E01.en.srt")
		srcNoop := filepath.Join(torDir, "PartialFail.Show.S01E01.jp.srt")
		mustWriteFile(t, srcVideo, "video")
		mustWriteFile(t, srcOK, "zh-ok")
		mustWriteFile(t, srcFail, "en-fail")
		mustWriteFile(t, srcNoop, "jp-noop")

		exec := &p1bLocalExec{
			failPaths: map[string]error{filepath.Clean(srcFail): errors.New("cross-device link failed")},
			noopPaths: map[string]bool{filepath.Clean(srcNoop): true},
		}
		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{
				LocalRoot: filepath.Join(tmp, "library"),
				CloudRoot: "/media",
				StrmRoot:  filepath.Join(tmp, "strm"),
			},
			LocalExec:  exec,
			CloudExec:  &reorgMockCloudExec{uploadRes: &CloudUploadResult{RemoteFileID: "fid-d103-3", PickCode: "pc-d103-3", Rapid: true, FileSize: 5}},
			StrmWriter: &realFileStrmWriter{},
			StrmStore:  newReorgMockStrmStore(),
		})
		defer tc.Close()

		rel, _ := domain.NewMediaRelPath("TV/PartialFail/Season 01/PartialFail - S01E01.mkv")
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
				{SrcPath: srcOK, TargetName: "PartialFail - S01E01.zh.ass"},
				{SrcPath: srcFail, TargetName: "PartialFail - S01E01.en.srt"},
				{SrcPath: srcNoop, TargetName: "PartialFail - S01E01.jp.srt"},
			},
		})
		if err != nil || !out.Status {
			t.Fatalf("Execute 失败: err=%v out=%+v", err, out)
		}
		if _, err := os.Stat(srcOK); !os.IsNotExist(err) {
			t.Fatalf("成功落盘的 zh 字幕应已删源: %v", err)
		}
		if _, err := os.Stat(srcFail); err != nil {
			t.Fatalf("同步失败的 en 字幕绝不可被删除: %v", err)
		}
		if _, err := os.Stat(srcNoop); err != nil {
			t.Fatalf("目标未真实落盘的 jp 字幕绝不可被删除: %v", err)
		}
	})
}

// TestParityP1B_D102_MoveEmptySourceParentsWithHarmlessJunkAndGuard 验证本地 move 空源目录清理：
// 自动清理无害杂项与嵌套空子目录，同时严格保护有效音频、未移走伴生字幕与活跃跨下载器种子目录守卫。
func TestParityP1B_D102_MoveEmptySourceParentsWithHarmlessJunkAndGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("含无害杂项与嵌套空子目录可完整回收并止步SourceRoot", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "Junk.Movie.2025")
		srcVideo := filepath.Join(torDir, "Junk.Movie.2025.mkv")
		mustWriteFile(t, srcVideo, "video")
		mustWriteFile(t, filepath.Join(torDir, "release.nfo"), "nfo")
		mustWriteFile(t, filepath.Join(torDir, "README.txt"), "txt")
		mustWriteFile(t, filepath.Join(torDir, "Screen", "snap.jpg"), "jpg")
		if err := os.MkdirAll(filepath.Join(torDir, "EmptyA", "EmptyB"), 0o755); err != nil {
			t.Fatal(err)
		}

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libRoot},
			LocalExec: &p1bLocalExec{moveMode: true},
		})
		defer tc.Close()

		rel, _ := domain.NewMediaRelPath("Movies/Junk Movie (2025)/Junk Movie (2025).mkv")
		out, err := tc.Execute(ctx, TransferTask{
			Mode:         TransferModeLocalMove,
			SrcStorage:   "local",
			SrcPath:      srcVideo,
			DestStorage:  "local",
			DestRoot:     libRoot,
			SourceRoot:   dlRoot,
			MediaRelPath: rel,
		})
		if err != nil || !out.Status {
			t.Fatalf("Execute move 失败: err=%v out=%+v", err, out)
		}
		if _, err := os.Stat(torDir); !os.IsNotExist(err) {
			t.Fatalf("含无害杂项与嵌套空子目录的源目录应被回收: %v", err)
		}
		if _, err := os.Stat(dlRoot); err != nil {
			t.Fatalf("SourceRoot 绝不可被删除: %v", err)
		}
	})

	t.Run("活跃跨下载器种子守卫生效时绝不清理目录与杂项", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "Guarded.Movie.2025")
		srcVideo := filepath.Join(torDir, "Guarded.Movie.2025.mkv")
		nfoPath := filepath.Join(torDir, "Guarded.Movie.2025.nfo")
		mustWriteFile(t, srcVideo, "video")
		mustWriteFile(t, nfoPath, "nfo")

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libRoot},
			LocalExec: &p1bLocalExec{moveMode: true},
			SourceDirGuard: func(context.Context) func(string) bool {
				return func(dir string) bool {
					return strings.EqualFold(filepath.ToSlash(filepath.Clean(dir)), filepath.ToSlash(filepath.Clean(torDir)))
				}
			},
		})
		defer tc.Close()

		rel, _ := domain.NewMediaRelPath("Movies/Guarded Movie (2025)/Guarded Movie (2025).mkv")
		out, err := tc.Execute(ctx, TransferTask{
			Mode:         TransferModeLocalMove,
			SrcStorage:   "local",
			SrcPath:      srcVideo,
			DestStorage:  "local",
			DestRoot:     libRoot,
			SourceRoot:   dlRoot,
			MediaRelPath: rel,
		})
		if err != nil || !out.Status {
			t.Fatalf("Execute move 失败: err=%v out=%+v", err, out)
		}
		if _, err := os.Stat(nfoPath); err != nil {
			t.Fatalf("活跃种子目录守卫拦截时绝不可删除目录内杂项: %v", err)
		}
	})

	t.Run("overwrite跳过未移走伴生字幕时绝不被空目录回收误删", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "KeepSub.Movie.2025")
		srcVideo := filepath.Join(torDir, "KeepSub.Movie.2025.mkv")
		srcSub := filepath.Join(torDir, "KeepSub.Movie.2025.zh.ass")
		mustWriteFile(t, srcVideo, "video")
		mustWriteFile(t, srcSub, "src-sub")
		// 目标已存在同名伴生字幕，overwrite_mode=never 会跳过伴生移动
		destSub := filepath.Join(libRoot, "Movies", "KeepSub Movie (2025)", "KeepSub Movie (2025).zh.ass")
		mustWriteFile(t, destSub, "existing-dest-sub")

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libRoot},
			LocalExec: &p1bLocalExec{moveMode: true},
		})
		defer tc.Close()

		rel, _ := domain.NewMediaRelPath("Movies/KeepSub Movie (2025)/KeepSub Movie (2025).mkv")
		out, err := tc.Execute(ctx, TransferTask{
			Mode:          TransferModeLocalMove,
			OverwriteMode: "never",
			SrcStorage:    "local",
			SrcPath:       srcVideo,
			DestStorage:   "local",
			DestRoot:      libRoot,
			SourceRoot:    dlRoot,
			MediaRelPath:  rel,
			CompanionFiles: []CompanionFile{
				{SrcPath: srcSub, TargetName: "KeepSub Movie (2025).zh.ass"},
			},
		})
		if err != nil || !out.Status {
			t.Fatalf("Execute move 失败: err=%v out=%+v", err, out)
		}
		if _, err := os.Stat(srcSub); err != nil {
			t.Fatalf("因 overwrite=never 未移走的源伴生字幕绝不可被空目录回收误删: %v", err)
		}
	})
}

type p1bCloudNode struct {
	id    string
	name  string
	dir   string
	size  int64
	isDir bool
}

func (n *p1bCloudNode) fullPath() string {
	if n.dir == "" || n.dir == "/" {
		return "/" + n.name
	}
	return path.Join(n.dir, n.name)
}

type p1bStatefulCloudExec struct {
	mu           sync.Mutex
	nodes        map[string]*p1bCloudNode // id -> node
	failMoveIDs  map[string]error
	deletedPaths []string
	renameLog    []string
	moveLog      []string
}

func newP1BStatefulCloudExec() *p1bStatefulCloudExec {
	return &p1bStatefulCloudExec{
		nodes:       make(map[string]*p1bCloudNode),
		failMoveIDs: make(map[string]error),
	}
}

func (s *p1bStatefulCloudExec) addFile(id, fullPath string, size int64) {
	norm := path.Clean("/" + strings.TrimLeft(fullPath, "/"))
	s.nodes[id] = &p1bCloudNode{
		id:   id,
		name: path.Base(norm),
		dir:  path.Dir(norm),
		size: size,
	}
}

func (s *p1bStatefulCloudExec) addDir(id, fullPath string) {
	norm := path.Clean("/" + strings.TrimLeft(fullPath, "/"))
	s.nodes[id] = &p1bCloudNode{
		id:    id,
		name:  path.Base(norm),
		dir:   path.Dir(norm),
		isDir: true,
	}
}

func (s *p1bStatefulCloudExec) UploadToCloud(context.Context, string, string, string) (*CloudUploadResult, error) {
	return nil, errors.New("not implemented")
}

func (s *p1bStatefulCloudExec) RenameCloudFile(_ context.Context, _, remoteFileID, newFileName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[remoteFileID]
	if !ok {
		return fmt.Errorf("not found: %s", remoteFileID)
	}
	n.name = newFileName
	s.renameLog = append(s.renameLog, remoteFileID+":"+newFileName)
	return nil
}

func (s *p1bStatefulCloudExec) MoveCloudFile(_ context.Context, _, remoteFileID, targetCloudDir string) (*CloudUploadResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failMoveIDs[remoteFileID]; err != nil {
		return nil, err
	}
	n, ok := s.nodes[remoteFileID]
	if !ok {
		return nil, fmt.Errorf("not found: %s", remoteFileID)
	}
	normDir := path.Clean("/" + strings.TrimLeft(targetCloudDir, "/"))
	n.dir = normDir
	s.moveLog = append(s.moveLog, remoteFileID+"->"+normDir)
	return &CloudUploadResult{
		RemoteFileID: n.id,
		PickCode:     "pc-" + n.id,
		CloudPath:    n.fullPath(),
		FileSize:     n.size,
	}, nil
}

func (s *p1bStatefulCloudExec) StatCloudPath(_ context.Context, _, cloudPath string) (*CloudFileStat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm := path.Clean("/" + strings.TrimLeft(cloudPath, "/"))
	for _, n := range s.nodes {
		if n.fullPath() == norm {
			return &CloudFileStat{
				RemoteFileID: n.id,
				Size:         n.size,
				IsDir:        n.isDir,
			}, nil
		}
	}
	return nil, os.ErrNotExist
}

func (s *p1bStatefulCloudExec) ListCloudDir(_ context.Context, _, cloudDirPath string) (string, []CloudDirEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm := path.Clean("/" + strings.TrimLeft(cloudDirPath, "/"))
	var dirID string
	for _, n := range s.nodes {
		if n.isDir && n.fullPath() == norm {
			dirID = n.id
			break
		}
	}
	if dirID == "" {
		return "", nil, os.ErrNotExist
	}
	var entries []CloudDirEntry
	for _, n := range s.nodes {
		if n.dir == norm {
			entries = append(entries, CloudDirEntry{
				Name:         n.name,
				Path:         n.fullPath(),
				RemoteFileID: n.id,
				IsDir:        n.isDir,
			})
		}
	}
	return dirID, entries, nil
}

func (s *p1bStatefulCloudExec) DeleteCloudFile(_ context.Context, _, remoteFileID, cloudPath string, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nodes, remoteFileID)
	s.deletedPaths = append(s.deletedPaths, cloudPath)
	return nil
}

var (
	_ CloudOverwriteHelper = (*p1bStatefulCloudExec)(nil)
	_ CloudDirCleaner      = (*p1bStatefulCloudExec)(nil)
)

// TestParityP1B_D104_CloudMoveOverwriteRollbackAndEmptyParentCleanup 验证云端 TransferModeCloud115Move：
// 覆盖策略（never/size/always/latest）、秒移失败原子回滚（伴生+主文件+旧目标备份）以及空云端源父目录安全回收。
func TestParityP1B_D104_CloudMoveOverwriteRollbackAndEmptyParentCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("overwrite_mode_never与size精准跳过及覆盖清理旧目标", func(t *testing.T) {
		cloud := newP1BStatefulCloudExec()
		cloud.addDir("dir-bt", "/BT")
		cloud.addDir("dir-src", "/BT/DemoMovie")
		cloud.addFile("fid-src", "/BT/DemoMovie/raw.mkv", 1000)
		cloud.addFile("fid-dst", "/media/Movies/Demo (2025)/Demo (2025).mkv", 2000)

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{CloudRoot: "/media", StrmRoot: filepath.Join(t.TempDir(), "strm")},
			CloudExec: cloud,
			StrmStore: newReorgMockStrmStore(),
		})
		defer tc.Close()
		rel, _ := domain.NewMediaRelPath("Movies/Demo (2025)/Demo (2025).mkv")

		// 1. never -> 跳过
		outNever, err := tc.Execute(ctx, TransferTask{
			Mode:            TransferModeCloud115Move,
			OverwriteMode:   "never",
			SrcStorage:      "u115",
			SrcPath:         "/BT/DemoMovie/raw.mkv",
			SrcRemoteFileID: "fid-src",
			DestStorage:     "u115",
			StorageSlug:     "u115",
			FileSize:        1000,
			MediaRelPath:    rel,
		})
		if err != nil || !outNever.Status || !outNever.Skipped {
			t.Fatalf("overwrite=never 应跳过: out=%+v err=%v", outNever, err)
		}
		if len(cloud.renameLog) != 0 || len(cloud.moveLog) != 0 {
			t.Fatalf("overwrite=never 跳过时绝不应调改名或移动: rename=%v move=%v", cloud.renameLog, cloud.moveLog)
		}

		// 2. size (1000 <= 2000) -> 跳过
		outSizeSkip, err := tc.Execute(ctx, TransferTask{
			Mode:            TransferModeCloud115Move,
			OverwriteMode:   "size",
			SrcStorage:      "u115",
			SrcPath:         "/BT/DemoMovie/raw.mkv",
			SrcRemoteFileID: "fid-src",
			DestStorage:     "u115",
			StorageSlug:     "u115",
			FileSize:        1000,
			MediaRelPath:    rel,
		})
		if err != nil || !outSizeSkip.Status || !outSizeSkip.Skipped {
			t.Fatalf("overwrite=size(src<=dst) 应跳过: out=%+v err=%v", outSizeSkip, err)
		}

		// 3. size (5000 > 2000) -> 允许覆盖并清理旧备份，同时回收空源目录 /BT/DemoMovie（保留 /BT）
		cloud.nodes["fid-src"].size = 5000
		outSizeOver, err := tc.Execute(ctx, TransferTask{
			Mode:            TransferModeCloud115Move,
			OverwriteMode:   "size",
			SrcStorage:      "u115",
			SrcPath:         "/BT/DemoMovie/raw.mkv",
			SrcRemoteFileID: "fid-src",
			DestStorage:     "u115",
			StorageSlug:     "u115",
			SourceRoot:      "/BT",
			FileSize:        5000,
			MediaRelPath:    rel,
		})
		if err != nil || !outSizeOver.Status || outSizeOver.Skipped {
			t.Fatalf("overwrite=size(src>dst) 应覆盖成功: out=%+v err=%v", outSizeOver, err)
		}
		if _, exists := cloud.nodes["fid-dst"]; exists {
			t.Fatalf("覆盖成功后旧目标备份文件应已被清理")
		}
		if _, exists := cloud.nodes["dir-src"]; exists {
			t.Fatalf("空云端源子目录 /BT/DemoMovie 应已被安全回收")
		}
		if _, exists := cloud.nodes["dir-bt"]; !exists {
			t.Fatalf("云端停止边界根目录 /BT 绝不可被删除")
		}
	})

	t.Run("主文件秒移失败完整回滚伴生文件主文件名与目标旧备份", func(t *testing.T) {
		cloud := newP1BStatefulCloudExec()
		cloud.addDir("dir-bt", "/BT")
		cloud.addDir("dir-ep", "/BT/ShowPack")
		cloud.addDir("dir-subs", "/BT/ShowPack/Subs")
		cloud.addFile("fid-main", "/BT/ShowPack/raw_ep01.mkv", 4000)
		cloud.addFile("fid-sub", "/BT/ShowPack/Subs/raw_ep01.zh.ass", 100)
		cloud.addFile("fid-old-dst", "/media/TV/Show (2025)/Season 01/Show - S01E01.mkv", 2000)
		cloud.failMoveIDs["fid-main"] = errors.New("cloud api 503 timeout")

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{CloudRoot: "/media", StrmRoot: filepath.Join(t.TempDir(), "strm")},
			CloudExec: cloud,
			StrmStore: newReorgMockStrmStore(),
		})
		defer tc.Close()
		rel, _ := domain.NewMediaRelPath("TV/Show (2025)/Season 01/Show - S01E01.mkv")

		_, err := tc.Execute(ctx, TransferTask{
			Mode:            TransferModeCloud115Move,
			OverwriteMode:   "always",
			SrcStorage:      "u115",
			SrcPath:         "/BT/ShowPack/raw_ep01.mkv",
			SrcRemoteFileID: "fid-main",
			DestStorage:     "u115",
			StorageSlug:     "u115",
			SourceRoot:      "/BT",
			FileSize:        4000,
			MediaRelPath:    rel,
			CompanionFiles: []CompanionFile{
				{SrcPath: "/BT/ShowPack/Subs/raw_ep01.zh.ass", RemoteFileID: "fid-sub", TargetName: "Show - S01E01.zh.ass"},
			},
		})
		if err == nil {
			t.Fatalf("主文件秒移失败应返回错误")
		}
		if got := cloud.nodes["fid-main"].fullPath(); got != "/BT/ShowPack/raw_ep01.mkv" {
			t.Fatalf("主文件应回滚至原路径与原名，实际=%s", got)
		}
		if got := cloud.nodes["fid-sub"].fullPath(); got != "/BT/ShowPack/Subs/raw_ep01.zh.ass" {
			t.Fatalf("伴生文件应回滚移回原目录并恢复原名，实际=%s", got)
		}
		if got := cloud.nodes["fid-old-dst"].fullPath(); got != "/media/TV/Show (2025)/Season 01/Show - S01E01.mkv" {
			t.Fatalf("目标旧备份文件应恢复原名，实际=%s", got)
		}
		if _, exists := cloud.nodes["dir-ep"]; !exists {
			t.Fatalf("失败时绝不可清理源目录")
		}
	})

	t.Run("非空云端源父目录绝不误删", func(t *testing.T) {
		cloud := newP1BStatefulCloudExec()
		cloud.addDir("dir-bt", "/BT")
		cloud.addDir("dir-pack", "/BT/SeasonPack")
		cloud.addFile("fid-ep1", "/BT/SeasonPack/ep01.mkv", 1000)
		cloud.addFile("fid-ep2", "/BT/SeasonPack/ep02.mkv", 1000)

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{CloudRoot: "/media", StrmRoot: filepath.Join(t.TempDir(), "strm")},
			CloudExec: cloud,
			StrmStore: newReorgMockStrmStore(),
		})
		defer tc.Close()
		rel, _ := domain.NewMediaRelPath("TV/SeasonPack/Season 01/SeasonPack - S01E01.mkv")

		out, err := tc.Execute(ctx, TransferTask{
			Mode:            TransferModeCloud115Move,
			SrcStorage:      "u115",
			SrcPath:         "/BT/SeasonPack/ep01.mkv",
			SrcRemoteFileID: "fid-ep1",
			DestStorage:     "u115",
			StorageSlug:     "u115",
			SourceRoot:      "/BT",
			FileSize:        1000,
			MediaRelPath:    rel,
		})
		if err != nil || !out.Status {
			t.Fatalf("移动 ep01 应成功: out=%+v err=%v", out, err)
		}
		if _, exists := cloud.nodes["dir-pack"]; !exists {
			t.Fatalf("仍含 ep02.mkv 的非空云端目录绝不可被删除")
		}
	})
}

type p1bMockDownloader struct {
	name     string
	torrents []downloader.TorrentItem
	files    map[string][]downloader.TorrentFile
	removed  []string
	tagged   map[string][]string
}

func (m *p1bMockDownloader) Type() string                      { return downloader.TypeQBittorrent }
func (m *p1bMockDownloader) Name() string                      { return m.name }
func (m *p1bMockDownloader) Ping(context.Context) (string, error) { return "v5.3.0", nil }
func (m *p1bMockDownloader) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return append([]downloader.TorrentItem(nil), m.torrents...), nil
}
func (m *p1bMockDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (m *p1bMockDownloader) StartTorrents(context.Context, []string) error { return nil }
func (m *p1bMockDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (m *p1bMockDownloader) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*downloader.DeleteResult, error) {
	m.removed = append(m.removed, hashes...)
	return &downloader.DeleteResult{DeletedCount: len(hashes)}, nil
}
func (m *p1bMockDownloader) SetTorrentTags(_ context.Context, hashes []string, tags []string, _ bool) error {
	if m.tagged == nil {
		m.tagged = make(map[string][]string)
	}
	for _, h := range hashes {
		m.tagged[h] = append(m.tagged[h], tags...)
	}
	return nil
}
func (m *p1bMockDownloader) SetTorrentCategory(context.Context, []string, string) error { return nil }
func (m *p1bMockDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error  { return nil }
func (m *p1bMockDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (m *p1bMockDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	return append([]downloader.TorrentFile(nil), m.files[hash]...), nil
}
func (m *p1bMockDownloader) SetWantedFiles(context.Context, string, []int, []int) error { return nil }
func (m *p1bMockDownloader) Reannounce(context.Context, []string) error                  { return nil }

// TestParityP1B_D105_AutoDeleteExemptsExcludeWordsAndUnwantedPriority0 验证自动删种：
// 豁免 TransferExcludeWords 屏蔽文件与明确未勾选文件（Priority==0 && !Wanted），
// 同时绝不放松对未整理有效正片、全零值清单与跨站保种（cross-seed）的 Fail-Closed 保护。
func TestParityP1B_D105_AutoDeleteExemptsExcludeWordsAndUnwantedPriority0(t *testing.T) {
	ctx := context.Background()

	t.Run("豁免TransferExcludeWords与Priority0未勾选文件并安全删种", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "SeasonPack.S01")
		// ep01 已移走至媒体库；Bonus.Promo.mkv 命中屏蔽词；ep02 未勾选下载(Priority==0)但残留空壳占位文件
		destEp1 := filepath.Join(libRoot, "SeasonPack - S01E01.mkv")
		mustWriteFile(t, destEp1, "moved-ep1")
		mustWriteFile(t, filepath.Join(torDir, "Bonus.Promo.mkv"), "excluded-bonus")
		mustWriteFile(t, filepath.Join(torDir, "SeasonPack.S01E02.mkv"), "unwanted-ep2")

		h := strings.Repeat("a", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "SeasonPack.S01",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv := &p1bMockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "SeasonPack.S01/SeasonPack.S01E01.mkv", Priority: 1, Wanted: true},
					{Name: "SeasonPack.S01/Bonus.Promo.mkv", Priority: 1, Wanted: true},
					{Name: "SeasonPack.S01/SeasonPack.S01E02.mkv", Priority: 0, Wanted: false},
				},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true, DownloadRoot: dlRoot}, drv)

		matcher := CompileTransferExcludeMatcher([]string{"Bonus\\.Promo"}, nil)
		res := AutoDeleteMovedTorrent(ctx, MoveCleanupDeps{
			Downloader:     mgr,
			ExcludeMatcher: matcher,
		}, AutoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destEp1},
			SourceRoots:    []string{dlRoot},
		})
		if !res.Deleted || len(drv.removed) != 1 || drv.removed[0] != h {
			t.Fatalf("命中屏蔽词与未勾选文件豁免后应安全自动删种: res=%+v removed=%v", res, drv.removed)
		}
	})

	t.Run("有效未整理视频与全零值清单与跨站保种均严格FailClosed阻断删种", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "GuardPack.S01")
		destEp1 := filepath.Join(libRoot, "GuardPack - S01E01.mkv")
		mustWriteFile(t, destEp1, "moved-ep1")
		mustWriteFile(t, filepath.Join(torDir, "GuardPack.S01E02.mkv"), "live-ep2")

		h := strings.Repeat("b", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "GuardPack.S01",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		// 1. 存在未命中屏蔽词且已勾选的有效 ep02 -> 必须阻断
		drv1 := &p1bMockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "GuardPack.S01/GuardPack.S01E01.mkv", Priority: 1, Wanted: true},
					{Name: "GuardPack.S01/GuardPack.S01E02.mkv", Priority: 1, Wanted: true},
				},
			},
		}
		mgr1 := downloader.NewMultiManager(nil)
		mgr1.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, drv1)
		res1 := AutoDeleteMovedTorrent(ctx, MoveCleanupDeps{
			Downloader:     mgr1,
			ExcludeMatcher: CompileTransferExcludeMatcher([]string{"Bonus"}, nil),
		}, AutoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			DestLocalPaths: []string{destEp1},
			SourceRoots:    []string{dlRoot},
		})
		if res1.Deleted || res1.SkipReason != "remaining_feature_video" {
			t.Fatalf("残留已勾选有效视频绝不可删种: res=%+v", res1)
		}

		// 2. 全量零值（驱动未填 Wanted/Priority）-> Fail-Closed 不得误豁免
		drv2 := &p1bMockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "GuardPack.S01/GuardPack.S01E01.mkv"},
					{Name: "GuardPack.S01/GuardPack.S01E02.mkv"},
				},
			},
		}
		mgr2 := downloader.NewMultiManager(nil)
		mgr2.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, drv2)
		res2 := AutoDeleteMovedTorrent(ctx, MoveCleanupDeps{Downloader: mgr2}, AutoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			DestLocalPaths: []string{destEp1},
			SourceRoots:    []string{dlRoot},
		})
		if res2.Deleted || res2.SkipReason != "remaining_feature_video" {
			t.Fatalf("全零值文件清单必须 Fail-Closed 保护: res=%+v", res2)
		}

		// 3. 即使豁免了未勾选 ep02，存在跨站保种 peer -> 必须严格阻断删种
		hPeer := strings.Repeat("c", 40)
		peerTor := downloader.TorrentItem{
			Hash:        hPeer,
			Name:        "GuardPack.S01.Peer",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv3 := &p1bMockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor, peerTor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "GuardPack.S01/GuardPack.S01E01.mkv", Priority: 1, Wanted: true},
					{Name: "GuardPack.S01/GuardPack.S01E02.mkv", Priority: 0, Wanted: false},
				},
			},
		}
		mgr3 := downloader.NewMultiManager(nil)
		mgr3.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, drv3)
		res3 := AutoDeleteMovedTorrent(ctx, MoveCleanupDeps{Downloader: mgr3}, AutoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			DestLocalPaths: []string{destEp1},
			SourceRoots:    []string{dlRoot},
		})
		if res3.Deleted || res3.SkipReason != "cross_seed_detected" {
			t.Fatalf("存在跨站保种时绝不可放宽删种保护: res=%+v", res3)
		}
	})
}
