package db

import (
	"context"
	"path/filepath"
	"testing"
)

// TestBatchH03_Loop6_02_BatchGetTransferHashStatesSucceededEpisodes 验证 LOOP6-02：
// 同 download_hash 下存在部分成功 + 部分致命失败记录时，SucceededEpisodes 仅收录成功行的集号，绝不包含致命失败行。
func TestBatchH03_Loop6_02_BatchGetTransferHashStatesSucceededEpisodes(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "h03_loop6_02.db")})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}

	hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	_, err = d.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, episodes, download_hash, status, errmsg, date)
		VALUES (?, ?, 'link', '电视剧', 'Demo Show', ?, ?, 1, '', '2026-01-01 00:00:00')`,
		"/downloads/Demo.Show/Demo.Show.S01E01.mkv", "/media/Demo Show/Season 01/S01E01.mkv", "E01,E03", hash)
	if err != nil {
		t.Fatalf("插入成功历史失败: %v", err)
	}
	_, err = d.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, episodes, download_hash, status, errmsg, date)
		VALUES (?, ?, 'link', '电视剧', 'Demo Show', ?, ?, 0, 'permission denied', '2026-01-01 00:00:01')`,
		"/downloads/Demo.Show/Demo.Show.S01E02.mkv", "", "E02", hash)
	if err != nil {
		t.Fatalf("插入致命失败历史失败: %v", err)
	}

	states, err := d.BatchGetTransferHashStates(ctx, []string{hash})
	if err != nil {
		t.Fatalf("BatchGetTransferHashStates 失败: %v", err)
	}
	st, ok := states[hash]
	if !ok {
		t.Fatalf("未返回目标 hash 状态")
	}
	if !st.Succeeded || !st.Handled {
		t.Fatalf("期望 Succeeded=true Handled=true，实际=%+v", st)
	}
	if len(st.FatalFailedSrcs) != 1 || !st.FatalFailedSrcs["/downloads/Demo.Show/Demo.Show.S01E02.mkv"] {
		t.Fatalf("期望 FatalFailedSrcs 含 S01E02，实际=%+v", st.FatalFailedSrcs)
	}
	if !st.SucceededEpisodes[1] || !st.SucceededEpisodes[3] || st.SucceededEpisodes[2] {
		t.Fatalf("SucceededEpisodes 应仅包含 {1,3} 不含 2，实际=%+v", st.SucceededEpisodes)
	}
}
