package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func TestAuditBatch3_A05_PruneStatOutsideLockDoesNotBlockConcurrentCallbacks(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	dlDir := filepath.Join(base, "downloads")
	libDir := filepath.Join(base, "library")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "batch3_a05_monitor",
			"priority":        0,
			"download_path":   dlDir,
			"library_storage": "local",
			"library_path":    libDir,
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
			"media_type":      "电影",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 预置 1 个存活文件 + 2 个待裁剪缺失路径（其中 1 个将在无锁 stat 期间被并发回调覆写刷新，验证 CAS 不误删）
	alivePath := filepath.Join(dlDir, "Alive.Movie.2024.1080p.mkv")
	if err := os.WriteFile(alivePath, []byte("alive-video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	if err := os.Chtimes(alivePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	aliveInfo, err := os.Stat(alivePath)
	if err != nil {
		t.Fatal(err)
	}

	stalePath := filepath.Join(dlDir, "Deleted.Old.2023.1080p.mkv")
	racedPath := filepath.Join(dlDir, "Raced.Refresh.2024.1080p.mkv")
	aliveKey := db.NormalizeTransferSrcKey(alivePath)
	staleKey := db.NormalizeTransferSrcKey(stalePath)
	racedKey := db.NormalizeTransferSrcKey(racedPath)

	seedState := map[string]directoryMonitorFileFingerprint{
		aliveKey: {
			Path:          alivePath,
			Size:          aliveInfo.Size(),
			MtimeUnixNano: aliveInfo.ModTime().UnixNano(),
			ProcessedAt:   1700000001,
		},
		staleKey: {
			Path:          stalePath,
			Size:          2048,
			MtimeUnixNano: 1700000002000000000,
			ProcessedAt:   1700000002,
		},
		racedKey: {
			Path:          racedPath,
			Size:          4096,
			MtimeUnixNano: 1700000003000000000,
			ProcessedAt:   1700000003,
		},
	}
	if err := app.DB.SetConfig(ctx, directoryMonitorStateConfigKey, seedState); err != nil {
		t.Fatal(err)
	}

	statEntered := make(chan struct{})
	releaseStat := make(chan struct{})
	var statOnce sync.Once
	var statCalls atomic.Int32

	slowStat := func(p string) (os.FileInfo, error) {
		statCalls.Add(1)
		if filepath.Clean(p) == filepath.Clean(stalePath) {
			statOnce.Do(func() { close(statEntered) })
			<-releaseStat
		}
		return os.Stat(p)
	}

	tfDeps := transferJobDeps{
		DB:               app.DB,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: libDir,
	}

	monitorDone := make(chan error, 1)
	go func() {
		monitorDone <- runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			StableWindow: time.Second,
			StatFn:       slowStat,
		})
	}()

	select {
	case <-statEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("超时：目录监控未进入 prune os.Stat 阶段")
	}

	// 在 prune os.Stat 阻塞期间并发触发异步上传完成回调（写新指纹 + 覆写 racedKey 指纹）
	const cbWorkers = 8
	cbStart := time.Now()
	var cbWG sync.WaitGroup
	cbWG.Add(cbWorkers + 1)
	for i := 0; i < cbWorkers; i++ {
		idx := i
		go func() {
			defer cbWG.Done()
			k := db.NormalizeTransferSrcKey(filepath.Join(dlDir, fmt.Sprintf("AsyncUploaded_%02d.mkv", idx)))
			if err := mutateDirectoryMonitorState(ctx, app.DB, func(state map[string]directoryMonitorFileFingerprint) bool {
				state[k] = directoryMonitorFileFingerprint{
					Path:          k,
					Size:          int64(8192 + idx),
					MtimeUnixNano: int64(1700000100000000000 + idx),
					ProcessedAt:   1700000100 + int64(idx),
				}
				return true
			}); err != nil {
				t.Errorf("异步回调写入状态失败: %v", err)
			}
		}()
	}
	go func() {
		defer cbWG.Done()
		if err := mutateDirectoryMonitorState(ctx, app.DB, func(state map[string]directoryMonitorFileFingerprint) bool {
			state[racedKey] = directoryMonitorFileFingerprint{
				Path:          racedPath,
				Size:          99999,
				MtimeUnixNano: 1700000999000000000,
				ProcessedAt:   1700000999,
			}
			return true
		}); err != nil {
			t.Errorf("并发刷新 racedKey 失败: %v", err)
		}
	}()

	cbDone := make(chan struct{})
	go func() {
		cbWG.Wait()
		close(cbDone)
	}()

	select {
	case <-cbDone:
	case <-time.After(2 * time.Second):
		close(releaseStat)
		t.Fatal("并发异步回调被 prune os.Stat 阻塞（锁内仍存在磁盘 IO）")
	}
	cbElapsed := time.Since(cbStart)
	if cbElapsed > 1500*time.Millisecond {
		close(releaseStat)
		t.Fatalf("并发异步回调耗时异常（疑似受慢 stat 阻塞）: %v", cbElapsed)
	}

	// 放行慢 stat，等待目录监控完成
	close(releaseStat)
	if err := <-monitorDone; err != nil {
		t.Fatalf("runDirectoryMonitorWithOptions 失败: %v", err)
	}

	// 校验内存与落盘状态一致性：
	// 1. aliveKey 存活且未被多余 os.Stat 误删；
	// 2. staleKey 已被准确裁剪；
	// 3. racedKey 在无锁 stat 期间被并发刷新，CAS 删除绝不得误删新指纹；
	// 4. 全部 8 个异步回调写入的新指纹完整落盘。
	persisted, loadErr := loadDirectoryMonitorState(ctx, app.DB)
	if loadErr != nil {
		t.Fatalf("加载持久化目录监控状态失败: %v", loadErr)
	}
	if _, ok := persisted[aliveKey]; !ok {
		t.Fatalf("存活文件指纹不应被删除")
	}
	if _, ok := persisted[staleKey]; ok {
		t.Fatalf("已删除旧文件指纹应被裁剪，实际仍存在")
	}
	if fp, ok := persisted[racedKey]; !ok || fp.Size != 99999 {
		t.Fatalf("无锁 stat 期间被并发刷新的指纹应由 CAS 保护保留，实际 ok=%v fp=%+v", ok, fp)
	}
	for i := 0; i < cbWorkers; i++ {
		k := db.NormalizeTransferSrcKey(filepath.Join(dlDir, fmt.Sprintf("AsyncUploaded_%02d.mkv", idxOrZero(i))))
		if fp, ok := persisted[k]; !ok || fp.Size != int64(8192+i) {
			t.Fatalf("异步回调指纹丢失 key=%s ok=%v fp=%+v", k, ok, fp)
		}
	}
}

func idxOrZero(i int) int { return i }

func TestAuditBatch3_A05_CandidateLoopReusesSingleSnapshotNoNxMUnmarshal(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	dlDir := filepath.Join(base, "downloads")
	libDir := filepath.Join(base, "library")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                "batch3_a05_nxm",
			"priority":            0,
			"download_path":       dlDir,
			"library_storage":     "local",
			"library_path":        libDir,
			"monitor_type":        "monitor",
			"transfer_type":       "copy",
			"media_type":          "电视剧",
			"library_type_folder": false,
			"library_cat_folder":  false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 预置 500 条历史状态（位于其他根目录，模拟大规模存量 JSON 状态）
	seedState := make(map[string]directoryMonitorFileFingerprint, 500)
	for i := 0; i < 500; i++ {
		p := fmt.Sprintf("/archive/history/Episode.%04d.mkv", i)
		seedState[db.NormalizeTransferSrcKey(p)] = directoryMonitorFileFingerprint{
			Path:          p,
			Size:          102400 + int64(i),
			MtimeUnixNano: 1700000000000000000 + int64(i),
			ProcessedAt:   1700000000 + int64(i),
		}
	}
	if err := app.DB.SetConfig(ctx, directoryMonitorStateConfigKey, seedState); err != nil {
		t.Fatal(err)
	}

	// 创建 25 个新候选视频文件
	const candCount = 25
	oldTime := time.Now().Add(-5 * time.Minute)
	for i := 1; i <= candCount; i++ {
		p := filepath.Join(dlDir, fmt.Sprintf("Batch.Perf.Show.S01E%02d.1080p.mkv", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("video-content-%02d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	tfDeps := transferJobDeps{
		DB:               app.DB,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: libDir,
	}

	beforeDecode := directoryMonitorJSONDecodeCount.Load()
	var out1 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		StableWindow: time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out1 = o },
	}); err != nil {
		t.Fatalf("第 1 轮目录监控失败: %v", err)
	}
	decodeRound1 := directoryMonitorJSONDecodeCount.Load() - beforeDecode
	if decodeRound1 > 1 {
		t.Fatalf("候选循环存在 O(N×M) 重复 JSON 反序列化：处理 %d 个候选文件竟反序列化 %d 次（期望 <= 1）", candCount, decodeRound1)
	}
	if gotCount, _ := out1.Metrics["count"].(int); gotCount != candCount {
		t.Fatalf("期望第 1 轮成功入库 %d 个文件，实际 outcome=%+v", candCount, out1)
	}

	// 第 2 轮热态扫描：0 次 JSON 反序列化且 0 重复整理
	beforeDecode2 := directoryMonitorJSONDecodeCount.Load()
	var out2 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		StableWindow: time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out2 = o },
	}); err != nil {
		t.Fatalf("第 2 轮目录监控失败: %v", err)
	}
	decodeRound2 := directoryMonitorJSONDecodeCount.Load() - beforeDecode2
	if decodeRound2 != 0 {
		t.Fatalf("热态复用内存快照期望 0 次 JSON 反序列化，实际=%d", decodeRound2)
	}
	if gotCount, _ := out2.Metrics["count"].(int); gotCount != 0 {
		t.Fatalf("第 2 轮重复扫描应 0 变更，实际 outcome=%+v", out2)
	}

	// 校验数据库持久化内容（模拟重启后直接读 DB JSON 恢复全部 500 + 25 条记录）
	raw, ok, err := app.DB.GetConfigRaw(ctx, directoryMonitorStateConfigKey)
	if err != nil || !ok {
		t.Fatalf("读取持久化目录监控状态失败: ok=%v err=%v", ok, err)
	}
	var diskMap map[string]directoryMonitorFileFingerprint
	if err := json.Unmarshal([]byte(raw), &diskMap); err != nil {
		t.Fatalf("反序列化持久化状态失败: %v", err)
	}
	if len(diskMap) != 500+candCount {
		t.Fatalf("持久化指纹总数不符：期望 %d，实际 %d", 500+candCount, len(diskMap))
	}
}
