package chain

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
)

// h03LocalDirCopyExec 用于本地 BDMV 与单文件回归测试（支持向已有目录原地写入）。
type h03LocalDirCopyExec struct{}

func (h03LocalDirCopyExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	fi, err := os.Stat(srcPath)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		data, rerr := os.ReadFile(srcPath)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(destPath, data, 0o644)
	}
	return filepath.WalkDir(srcPath, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(srcPath, p)
		if rerr != nil {
			return rerr
		}
		target := destPath
		if rel != "." {
			target = filepath.Join(destPath, rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func makeH03BlurayDir(t *testing.T, root string, streamFile string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "BDMV", "STREAM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "CERTIFICATE"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "BDMV", "index.bdmv"), []byte("INDX0200"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "BDMV", "STREAM", streamFile), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CERTIFICATE", "id.bdmv"), []byte("CERT"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBatchH03_Loop1_01_SetProjectorConcurrentRace 验证 LOOP1-01：
// 并发热更新 SetProjector 同时执行本地 BDMV 覆盖整理与 ReplaceOldTargets 清理，-race 下零数据竞争。
func TestBatchH03_Loop1_01_SetProjectorConcurrentRace(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	libRoot := filepath.Join(base, "library")
	strmRoot := filepath.Join(base, "strm")
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	tc := NewTransferChain(TransferChainDeps{
		LocalExec: h03LocalDirCopyExec{},
		Projector: domain.PathProjector{
			LocalRoot: libRoot,
			StrmRoot:  strmRoot,
			CloudRoot: "/cloud",
		},
	})

	stopCh := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopCh:
				return
			default:
				tc.SetProjector(domain.PathProjector{
					LocalRoot: libRoot,
					StrmRoot:  strmRoot,
					CloudRoot: fmt.Sprintf("/cloud_%d", i%3),
				})
			}
		}
	}()

	var workerWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		idx := i
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			srcBD := filepath.Join(base, fmt.Sprintf("src_bd_%d", idx))
			makeH03BlurayDir(t, srcBD, "00001.m2ts", "new-stream-payload")
			rel, _ := domain.NewMediaRelPath(fmt.Sprintf("Movies/RaceMovie%d (2024)", idx))
			destDir := filepath.Join(libRoot, fmt.Sprintf("Movies/RaceMovie%d (2024)", idx))
			makeH03BlurayDir(t, destDir, "00000.m2ts", "old")

			oldLocal := filepath.Join(libRoot, fmt.Sprintf("Movies/RaceMovie%d (2024)/old_ver.mkv", idx))
			_ = os.WriteFile(oldLocal, []byte("old-ver"), 0o644)

			out, err := tc.Execute(ctx, TransferTask{
				SrcPath:       srcBD,
				SrcStorage:    "local",
				DestStorage:   "local",
				Mode:          TransferModeLocalCopy,
				OverwriteMode: "always",
				MediaRelPath:  rel,
				Media:         &domain.MediaInfo{Title: fmt.Sprintf("RaceMovie%d", idx), Type: domain.MediaTypeMovie},
				ReplaceOldTargets: []ReplacedTargetSnapshot{
					{DestStorage: "local", Dest: oldLocal},
				},
			})
			if err != nil || out == nil || !out.Status {
				t.Errorf("worker %d 整理失败: err=%v out=%+v", idx, err, out)
			}
		}()
	}
	workerWG.Wait()
	close(stopCh)
	writerWG.Wait()
}

// TestBatchH03_Loop5_01_SingleDiscMovieBDMVAnchorsBlurayDirs 验证 LOOP5-01：
// 单碟电影 BDMV 直落影片根目录时，覆盖判定与清理必须严格锚定 BDMV/CERTIFICATE 子目录，
// 既不因同目录已有 .mkv 误判跳过，也绝不误删同目录下的 .mkv、外挂字幕或海报文件。
func TestBatchH03_Loop5_01_SingleDiscMovieBDMVAnchorsBlurayDirs(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	libRoot := filepath.Join(base, "media")
	movieDir := filepath.Join(libRoot, "Movies", "Demo Film (2024)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 同目录预先存在单文件版本（体积大于待入库 BDMV）与伴生字幕、海报
	mkvPath := filepath.Join(movieDir, "Demo Film (2024).mkv")
	subPath := filepath.Join(movieDir, "Demo Film (2024).chs.ass")
	posterPath := filepath.Join(movieDir, "poster.jpg")
	if err := os.WriteFile(mkvPath, []byte(strings.Repeat("M", 4096)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subPath, []byte("[Script Info]\nTitle: demo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(posterPath, []byte("jpeg-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcBD := filepath.Join(base, "downloads", "Demo.Film.2024.BDMV")
	makeH03BlurayDir(t, srcBD, "00002.m2ts", strings.Repeat("N", 512))

	tc := NewTransferChain(TransferChainDeps{
		LocalExec: h03LocalDirCopyExec{},
		Projector: domain.PathProjector{LocalRoot: libRoot},
	})
	rel, err := domain.NewMediaRelPath("Movies/Demo Film (2024)")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 目标目录尚无旧 BDMV：overwrite_mode="never" 和 "size" 均不得因同目录 .mkv 误判跳过
	if skip, reason := shouldSkipByOverwriteMode(srcBD, movieDir, "never"); skip {
		t.Fatalf("目标目录无旧 BDMV 时 overwrite_mode=never 不应跳过，reason=%s", reason)
	}
	if skip, reason := shouldSkipByOverwriteMode(srcBD, movieDir, "size"); skip {
		t.Fatalf("目标目录无旧 BDMV 时 overwrite_mode=size 不应因同目录 mkv 跳过，reason=%s", reason)
	}

	// 2. 在同目录放置一个较小的旧 BDMV (128B)，同时保留 4096B 的 .mkv；
	// 以 overwrite_mode="size" 整理 512B 的新 BDMV，应精确覆盖 BDMV/CERTIFICATE，且绝不删除 .mkv/字幕/海报！
	makeH03BlurayDir(t, movieDir, "00001.m2ts", strings.Repeat("O", 128))
	out, err := tc.Execute(ctx, TransferTask{
		SrcPath:       srcBD,
		SrcStorage:    "local",
		DestStorage:   "local",
		Mode:          TransferModeLocalCopy,
		OverwriteMode: "size",
		MediaRelPath:  rel,
		Media:         &domain.MediaInfo{Title: "Demo Film", Type: domain.MediaTypeMovie},
	})
	if err != nil || out == nil || !out.Status || out.Skipped {
		t.Fatalf("新 BDMV(512B) 覆盖旧 BDMV(128B) 应成功执行而非跳过: err=%v out=%+v", err, out)
	}
	if _, err := os.Stat(filepath.Join(movieDir, "BDMV", "STREAM", "00001.m2ts")); !os.IsNotExist(err) {
		t.Fatalf("旧 BDMV 流文件 00001.m2ts 应已被覆盖清理")
	}
	if _, err := os.Stat(filepath.Join(movieDir, "BDMV", "STREAM", "00002.m2ts")); err != nil {
		t.Fatalf("新 BDMV 流文件 00002.m2ts 应已落盘: %v", err)
	}
	for _, keep := range []string{mkvPath, subPath, posterPath} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("覆盖单碟电影 BDMV 绝不能误删同目录无关文件 %s: %v", filepath.Base(keep), err)
		}
	}

	// 3. 目标目录已有更大旧 BDMV(512B)，待入库小 BDMV(64B)：never 与 size 均应跳过
	smallSrcBD := filepath.Join(base, "downloads", "Demo.Film.2024.Small.BDMV")
	makeH03BlurayDir(t, smallSrcBD, "00003.m2ts", strings.Repeat("S", 64))
	if skip, _ := shouldSkipByOverwriteMode(smallSrcBD, movieDir, "never"); !skip {
		t.Fatalf("目标目录已存在 BDMV 时 overwrite_mode=never 必须跳过")
	}
	if skip, _ := shouldSkipByOverwriteMode(smallSrcBD, movieDir, "size"); !skip {
		t.Fatalf("目标目录已存在更大 BDMV 时 overwrite_mode=size 必须跳过")
	}
}

type h03RecordingCloudExec struct {
	mu            sync.Mutex
	actions       []string
	deletedFIDs   []string
	existingStats map[string]*CloudFileStat
	uploadErrAt   string
	failRename    bool
	uploadResult  *CloudUploadResult
}

func (m *h03RecordingCloudExec) UploadToCloud(_ context.Context, _, _, cloudPath string) (*CloudUploadResult, error) {
	m.mu.Lock()
	m.actions = append(m.actions, "upload:"+cloudPath)
	errMatch := m.uploadErrAt != "" && strings.Contains(cloudPath, m.uploadErrAt)
	res := m.uploadResult
	m.mu.Unlock()
	if errMatch {
		return nil, errors.New("simulated cloud upload outage")
	}
	if res != nil {
		cp := *res
		if cp.CloudPath == "" {
			cp.CloudPath = cloudPath
		}
		return &cp, nil
	}
	return &CloudUploadResult{
		RemoteFileID: "fid-new-upload",
		PickCode:     "pc-new-upload",
		CloudPath:    cloudPath,
		FileSize:     1024,
	}, nil
}

func (m *h03RecordingCloudExec) RenameCloudFile(_ context.Context, _, remoteFileID, newName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.actions = append(m.actions, fmt.Sprintf("rename:%s->%s", remoteFileID, newName))
	if m.failRename {
		return errors.New("simulated rename error")
	}
	return nil
}

func (m *h03RecordingCloudExec) MoveCloudFile(_ context.Context, _, remoteFileID, targetCloudDir string) (*CloudUploadResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.actions = append(m.actions, fmt.Sprintf("move:%s->%s", remoteFileID, targetCloudDir))
	return &CloudUploadResult{
		RemoteFileID: remoteFileID,
		PickCode:     "pc-moved",
		CloudPath:    targetCloudDir + "/Test (2026).mkv",
		FileSize:     2048,
	}, nil
}

func (m *h03RecordingCloudExec) StatCloudPath(_ context.Context, _, cloudPath string) (*CloudFileStat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.existingStats[cloudPath]; ok {
		cp := *st
		return &cp, nil
	}
	return nil, nil
}

func (m *h03RecordingCloudExec) DeleteCloudFile(_ context.Context, _, remoteFileID, cloudPath string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.actions = append(m.actions, fmt.Sprintf("delete:%s:%s", remoteFileID, cloudPath))
	m.deletedFIDs = append(m.deletedFIDs, remoteFileID)
	return nil
}

func (m *h03RecordingCloudExec) EnsureCloudFolder(_ context.Context, _, cloudDir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.actions = append(m.actions, "mkdir:"+cloudDir)
	return nil
}

type h03FaultHistoryStore struct {
	mu         sync.Mutex
	records    []*TransferHistoryRecord
	deletedIDs []int64
	nextID     int64
}

func (s *h03FaultHistoryStore) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	cp := *rec
	cp.ID = s.nextID
	s.records = append(s.records, &cp)
	return cp.ID, nil
}

func (s *h03FaultHistoryStore) DeleteTransferHistoryByID(_ context.Context, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletedIDs = append(s.deletedIDs, id)
	return nil
}

type h03FaultStrmWriter struct {
	err error
}

func (w *h03FaultStrmWriter) WriteAtomicStrm(_ context.Context, strmPath string, _ *domain.StrmRecord) error {
	if w.err != nil {
		return w.err
	}
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(strmPath, []byte("https://example.test/strm\n"), 0o644)
}

type h03FaultStrmStore struct {
	domain.StrmMetaStore
	mu      sync.Mutex
	err     error
	records map[string]*domain.StrmRecord
	byTID   map[int64]*domain.StrmRecord
}

func newH03FaultStrmStore(err error) *h03FaultStrmStore {
	return &h03FaultStrmStore{
		err:     err,
		records: make(map[string]*domain.StrmRecord),
		byTID:   make(map[int64]*domain.StrmRecord),
	}
}

func (s *h03FaultStrmStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	cp := *rec
	s.records[rec.StrmPath] = &cp
	if rec.TransferID != nil {
		s.byTID[*rec.TransferID] = &cp
	}
	return nil
}

func (s *h03FaultStrmStore) GetStrmByTransferID(_ context.Context, tid int64) (*domain.StrmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byTID[tid], nil
}

func (s *h03FaultStrmStore) UpsertStrmMediaInfo(_ context.Context, _ *domain.StrmMediaInfo) error {
	return nil
}

// TestBatchH03_Loop6_04_CloudStrmFailurePreservesOldFileAndHistory 验证 LOOP6-04：
// Cloud115Move 与 finalizeCloud115Upload 必须将本地 .strm 落盘与 strm_record 入库前置，
// 失败时保留旧云端文件、保留旧历史、绝不写假成功历史、且绝不广播 EventTransferFailed。
func TestBatchH03_Loop6_04_CloudStrmFailurePreservesOldFileAndHistory(t *testing.T) {
	ctx := context.Background()
	rel, err := domain.NewMediaRelPath("Test (2026)/Test (2026).mkv")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("Cloud115Move_StrmWriteError", func(t *testing.T) {
		strmRoot := filepath.Join(t.TempDir(), "strm")
		cloud := &h03RecordingCloudExec{
			existingStats: map[string]*CloudFileStat{
				"/movies/Test (2026)/Test (2026).mkv": {RemoteFileID: "fid-old-move", Size: 100},
			},
		}
		hist := &h03FaultHistoryStore{}
		strmStore := newH03FaultStrmStore(nil)
		bus := eventbus.New(4)
		var failEvents atomic.Int32
		bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, _ domain.Event) {
			failEvents.Add(1)
		})

		tc := NewTransferChain(TransferChainDeps{
			CloudExec:    cloud,
			HistoryStore: hist,
			StrmStore:    strmStore,
			StrmWriter:   &h03FaultStrmWriter{err: errors.New("disk full")},
			Events:       bus,
			Projector:    domain.PathProjector{CloudRoot: "/movies", StrmRoot: strmRoot},
		})
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:      "u115",
			SrcPath:         "/BT/Test.2026.mkv",
			SrcRemoteFileID: "fid-src-move",
			DestStorage:     "u115",
			StorageSlug:     "u115",
			Mode:            TransferModeCloud115Move,
			OverwriteMode:   "always",
			MediaRelPath:    rel,
			ReplaceLogIDs:   []int64{99},
			DownloadHash:    "1111111111111111111111111111111111111111",
		})
		if err == nil || out.Status {
			t.Fatalf("STRM 写盘失败时 Execute 应返回失败: out=%+v err=%v", out, err)
		}
		if len(cloud.deletedFIDs) != 0 {
			t.Fatalf("STRM 写盘失败时绝不能删除旧云端备份文件，实际 deleted=%v", cloud.deletedFIDs)
		}
		if len(hist.deletedIDs) != 0 {
			t.Fatalf("STRM 写盘失败时绝不能删除旧历史记录，实际 deletedIDs=%v", hist.deletedIDs)
		}
		if len(hist.records) != 1 || hist.records[0].Status {
			t.Fatalf("应仅写入 1 条 status=false 历史（禁止先 true 后 false 分裂），实际=%+v", hist.records)
		}
		if len(strmStore.records) != 0 {
			t.Fatalf("STRM 写盘失败时不应写入 strm_record，实际 count=%d", len(strmStore.records))
		}
		if failEvents.Load() != 0 {
			t.Fatalf("本地 STRM IO 失败绝不应发布 EventTransferFailed 拉黑种子，实际=%d", failEvents.Load())
		}
	})

	t.Run("CloudUpload_StrmWriteError", func(t *testing.T) {
		base := t.TempDir()
		srcFile := filepath.Join(base, "Test.2026.mkv")
		if err := os.WriteFile(srcFile, []byte("video-content"), 0o644); err != nil {
			t.Fatal(err)
		}
		strmRoot := filepath.Join(base, "strm")
		cloud := &h03RecordingCloudExec{
			existingStats: map[string]*CloudFileStat{
				"/movies/Test (2026)/Test (2026).mkv": {RemoteFileID: "fid-old-up", Size: 100},
			},
			uploadResult: &CloudUploadResult{
				RemoteFileID: "fid-new-up",
				PickCode:     "pc-new-up",
				FileSize:     13,
			},
		}
		hist := &h03FaultHistoryStore{}
		strmStore := newH03FaultStrmStore(nil)
		bus := eventbus.New(4)
		var failEvents atomic.Int32
		bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, _ domain.Event) {
			failEvents.Add(1)
		})

		tc := NewTransferChain(TransferChainDeps{
			CloudExec:    cloud,
			HistoryStore: hist,
			StrmStore:    strmStore,
			StrmWriter:   &h03FaultStrmWriter{err: errors.New("read-only filesystem")},
			Events:       bus,
			Projector:    domain.PathProjector{CloudRoot: "/movies", StrmRoot: strmRoot},
		})
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcFile,
			DestStorage:   "u115",
			StorageSlug:   "u115",
			Mode:          TransferModeLocalUpload115,
			OverwriteMode: "always",
			MediaRelPath:  rel,
			ReplaceLogIDs: []int64{88},
			DownloadHash:  "2222222222222222222222222222222222222222",
		})
		if err == nil || out.Status {
			t.Fatalf("上传后 STRM 写盘失败时 Execute 应返回失败: out=%+v err=%v", out, err)
		}
		if len(cloud.deletedFIDs) != 0 {
			t.Fatalf("STRM 写盘失败时绝不能删除旧云端文件 fid-old-up，实际 deleted=%v", cloud.deletedFIDs)
		}
		if len(hist.deletedIDs) != 0 {
			t.Fatalf("STRM 写盘失败时绝不能删除旧历史 [88]，实际 deletedIDs=%v", hist.deletedIDs)
		}
		if len(hist.records) != 1 || hist.records[0].Status {
			t.Fatalf("应仅写入 1 条 status=false 历史，实际=%+v", hist.records)
		}
		if failEvents.Load() != 0 {
			t.Fatalf("本地 STRM IO 失败绝不应发布 EventTransferFailed，实际=%d", failEvents.Load())
		}
	})

	t.Run("CloudUpload_SuccessAssociatesTransferIDAndDeletesOldLast", func(t *testing.T) {
		base := t.TempDir()
		srcFile := filepath.Join(base, "Test.2026.mkv")
		if err := os.WriteFile(srcFile, []byte("video-content"), 0o644); err != nil {
			t.Fatal(err)
		}
		strmRoot := filepath.Join(base, "strm")
		cloud := &h03RecordingCloudExec{
			existingStats: map[string]*CloudFileStat{
				"/movies/Test (2026)/Test (2026).mkv": {RemoteFileID: "fid-old-ok", Size: 100},
			},
			uploadResult: &CloudUploadResult{
				RemoteFileID: "fid-new-ok",
				PickCode:     "pc-new-ok",
				FileSize:     13,
			},
		}
		hist := &h03FaultHistoryStore{}
		strmStore := newH03FaultStrmStore(nil)
		tc := NewTransferChain(TransferChainDeps{
			CloudExec:    cloud,
			HistoryStore: hist,
			StrmStore:    strmStore,
			StrmWriter:   &h03FaultStrmWriter{},
			Projector:    domain.PathProjector{CloudRoot: "/movies", StrmRoot: strmRoot},
		})
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcFile,
			DestStorage:   "u115",
			StorageSlug:   "u115",
			Mode:          TransferModeLocalUpload115,
			OverwriteMode: "always",
			MediaRelPath:  rel,
			ReplaceLogIDs: []int64{77},
		})
		if err != nil || !out.Status || out.TransferID <= 0 {
			t.Fatalf("正常上传整理应成功: err=%v out=%+v", err, out)
		}
		sr, _ := strmStore.GetStrmByTransferID(ctx, out.TransferID)
		if sr == nil || sr.TransferID == nil || *sr.TransferID != out.TransferID {
			t.Fatalf("strm_record 应回填关联 TransferID=%d，实际=%+v", out.TransferID, sr)
		}
		if len(cloud.deletedFIDs) != 1 || cloud.deletedFIDs[0] != "fid-old-ok" {
			t.Fatalf("成功后应清理旧云端文件 fid-old-ok，实际=%v", cloud.deletedFIDs)
		}
		if len(hist.deletedIDs) != 1 || hist.deletedIDs[0] != 77 {
			t.Fatalf("成功后应清理旧历史 [77]，实际=%v", hist.deletedIDs)
		}
	})
}

// TestBatchH03_Loop6_05_CloudBDMVBackupBeforeUploadAndRollbackOnFailure 验证 LOOP6-05：
// 云端 BDMV 覆盖上传（同步与异步路径）均必须先改名备份（.mp_bak_*）再上传；
// 上传失败时绝不删除旧原盘且自动回滚恢复原目录名，全部成功后再删除备份。
func TestBatchH03_Loop6_05_CloudBDMVBackupBeforeUploadAndRollbackOnFailure(t *testing.T) {
	ctx := context.Background()
	rel, err := domain.NewMediaRelPath("MovieBD (2024)")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("SyncFailureRollbacksBackup", func(t *testing.T) {
		srcBD := filepath.Join(t.TempDir(), "MovieBD")
		makeH03BlurayDir(t, srcBD, "00001.m2ts", "stream-data")
		cloud := &h03RecordingCloudExec{
			existingStats: map[string]*CloudFileStat{
				"/movies/MovieBD (2024)": {RemoteFileID: "fid-old-bdmv-sync", IsDir: true, Size: 100},
			},
			uploadErrAt: "00001.m2ts",
		}
		tc := NewTransferChain(TransferChainDeps{
			CloudExec: cloud,
			Projector: domain.PathProjector{CloudRoot: "/movies"},
		})
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcBD,
			DestStorage:   "u115",
			StorageSlug:   "u115",
			Mode:          TransferModeLocalUpload115,
			OverwriteMode: "always",
			MediaRelPath:  rel,
		})
		if err == nil || out.Status {
			t.Fatalf("上传中途失败时应返回错误: out=%+v err=%v", out, err)
		}
		for _, fid := range cloud.deletedFIDs {
			if fid == "fid-old-bdmv-sync" {
				t.Fatalf("同步上传失败时绝不能删除旧原盘 fid-old-bdmv-sync，actions=%v", cloud.actions)
			}
		}
		hasBackupRename := false
		hasRestoreRename := false
		for _, act := range cloud.actions {
			if strings.HasPrefix(act, "rename:fid-old-bdmv-sync->.mp_bak_") {
				hasBackupRename = true
			}
			if act == "rename:fid-old-bdmv-sync->MovieBD (2024)" {
				hasRestoreRename = true
			}
		}
		if !hasBackupRename || !hasRestoreRename {
			t.Fatalf("同步路径必须先改名备份再在失败时回滚恢复原名，实际 actions=%v", cloud.actions)
		}
	})

	t.Run("AsyncFailureRollbacksBackup", func(t *testing.T) {
		srcBD := filepath.Join(t.TempDir(), "MovieBDAsync")
		makeH03BlurayDir(t, srcBD, "00001.m2ts", "stream-data")
		cloud := &h03RecordingCloudExec{
			existingStats: map[string]*CloudFileStat{
				"/movies/MovieBD (2024)": {RemoteFileID: "fid-old-bdmv-async", IsDir: true, Size: 100},
			},
			uploadErrAt: "00001.m2ts",
		}
		tc := NewTransferChain(TransferChainDeps{
			CloudExec: cloud,
			Projector: domain.PathProjector{CloudRoot: "/movies"},
		})
		doneCh := make(chan error, 1)
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcBD,
			DestStorage:   "u115",
			StorageSlug:   "u115",
			Mode:          TransferModeLocalUpload115,
			OverwriteMode: "always",
			AsyncUpload:   true,
			MediaRelPath:  rel,
			OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, aerr error) {
				doneCh <- aerr
			},
		})
		if err != nil || !out.Queued {
			t.Fatalf("异步 BDMV 入队失败: err=%v out=%+v", err, out)
		}
		select {
		case aerr := <-doneCh:
			if aerr == nil {
				t.Fatalf("异步上传中途失败应回调错误")
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("等待异步 BDMV 任务完成超时")
		}
		cloud.mu.Lock()
		actions := append([]string(nil), cloud.actions...)
		deleted := append([]string(nil), cloud.deletedFIDs...)
		cloud.mu.Unlock()
		for _, fid := range deleted {
			if fid == "fid-old-bdmv-async" {
				t.Fatalf("异步上传失败时绝不能删除旧原盘 fid-old-bdmv-async，actions=%v", actions)
			}
		}
		hasBackupRename := false
		hasRestoreRename := false
		for _, act := range actions {
			if strings.HasPrefix(act, "rename:fid-old-bdmv-async->.mp_bak_") {
				hasBackupRename = true
			}
			if act == "rename:fid-old-bdmv-async->MovieBD (2024)" {
				hasRestoreRename = true
			}
		}
		if !hasBackupRename || !hasRestoreRename {
			t.Fatalf("异步路径必须先改名备份再在失败时回滚恢复原名，实际 actions=%v", actions)
		}
	})

	t.Run("SyncSuccessDeletesBackupAfterUpload", func(t *testing.T) {
		srcBD := filepath.Join(t.TempDir(), "MovieBDOK")
		makeH03BlurayDir(t, srcBD, "00001.m2ts", "stream-data")
		cloud := &h03RecordingCloudExec{
			existingStats: map[string]*CloudFileStat{
				"/movies/MovieBD (2024)": {RemoteFileID: "fid-old-bdmv-ok", IsDir: true, Size: 100},
			},
		}
		tc := NewTransferChain(TransferChainDeps{
			CloudExec: cloud,
			Projector: domain.PathProjector{CloudRoot: "/movies"},
		})
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcBD,
			DestStorage:   "u115",
			StorageSlug:   "u115",
			Mode:          TransferModeLocalUpload115,
			OverwriteMode: "always",
			MediaRelPath:  rel,
		})
		if err != nil || !out.Status {
			t.Fatalf("同步 BDMV 覆盖上传应成功: err=%v out=%+v", err, out)
		}
		renameIdx, lastUploadIdx, deleteIdx := -1, -1, -1
		for i, act := range cloud.actions {
			if strings.HasPrefix(act, "rename:fid-old-bdmv-ok->.mp_bak_") && renameIdx < 0 {
				renameIdx = i
			}
			if strings.HasPrefix(act, "upload:") {
				lastUploadIdx = i
			}
			if strings.HasPrefix(act, "delete:fid-old-bdmv-ok:/movies/.mp_bak_") {
				deleteIdx = i
			}
		}
		if renameIdx < 0 || lastUploadIdx < 0 || deleteIdx < 0 || !(renameIdx < lastUploadIdx && lastUploadIdx < deleteIdx) {
			t.Fatalf("顺序必须为 先改名备份(%d) -> 全盘上传(%d) -> 成功后删备份(%d)，actions=%v", renameIdx, lastUploadIdx, deleteIdx, cloud.actions)
		}
	})
}
