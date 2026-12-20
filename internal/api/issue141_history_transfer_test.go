package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue141_APIHistoryTransferClearDirtyCollisionAndSafeDelete(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	// 1. 复现 Issue #141 主流程：插入历史 + 关联 strm_record -> DELETE /api/v1/history/empty/transfer -> 重新整理写入新记录
	resA, err := env.db.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, status, date)
		 VALUES (?, 'local', ?, 'u115', 'upload_115', '电影', 'Alpha', '2025', 930001, ?, '2026-12-18 09:00:00')`,
		"/downloads/Alpha.mkv", "/cloud/movies/Alpha (2025)/Alpha (2025).mkv", true,
	)
	if err != nil {
		t.Fatal(err)
	}
	idA, _ := resA.LastInsertId()

	if err := env.db.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/movies/Alpha (2025)/Alpha (2025).strm",
		MediaRelPath:  "movies/Alpha (2025)/Alpha (2025).mkv",
		StorageSlug:   "u115",
		RemoteFileID:  "fid_alpha_e2e",
		CloudPath:     "/cloud/movies/Alpha (2025)/Alpha (2025).mkv",
		TransferID:    &idA,
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	respEmpty, bodyEmpty := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/empty/transfer", env.token, nil)
	if respEmpty.StatusCode != http.StatusOK {
		t.Fatalf("清空整理历史 API 失败: status=%d body=%s", respEmpty.StatusCode, string(bodyEmpty))
	}

	// 验证 strm_record 保留且 transfer_id 解绑
	recA, err := env.db.GetStrmByPath(ctx, "/strm/movies/Alpha (2025)/Alpha (2025).strm")
	if err != nil || recA == nil || recA.TransferID != nil {
		t.Fatalf("清空历史后 Alpha strm_record 应保留且 transfer_id=nil，实际=%+v err=%v", recA, err)
	}

	// 通过 chain.DBTransferHistoryStore 重新整理写入新记录 B，并验证同源覆写同样解绑旧 strm_record
	histStore := chain.NewDBTransferHistoryStore(env.db)
	idB, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/downloads/Beta.mkv",
		SrcStorage:  "local",
		Dest:        "/cloud/movies/Beta (2025)/Beta (2025).mkv",
		DestStorage: "u115",
		Mode:        "upload_115",
		Type:        domain.MediaTypeMovie,
		Title:       "Beta",
		Year:        "2025",
		TMDBID:      930002,
		Status:      true,
		Date:        "2026-12-19 10:00:00",
	})
	if err != nil {
		t.Fatalf("InsertTransferHistory(Beta) 失败: %v", err)
	}
	if idB <= idA {
		t.Fatalf("清空历史后新记录 ID 严禁复用旧 ID: idA=%d idB=%d", idA, idB)
	}

	// 校验 GET /api/v1/history/transfer 仅返回 1 条且绝不挂出 Alpha 的旧 STRM
	respList, bodyList := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/history/transfer?page=1&count=20", env.token, nil)
	if respList.StatusCode != http.StatusOK {
		t.Fatalf("GET /history/transfer 失败: status=%d body=%s", respList.StatusCode, string(bodyList))
	}
	var listOut struct {
		Success bool `json:"success"`
		Data    struct {
			Total int                      `json:"total"`
			List  []db.TransferHistoryView `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bodyList, &listOut); err != nil {
		t.Fatalf("解析列表响应失败: %v", err)
	}
	if !listOut.Success || listOut.Data.Total != 1 || len(listOut.Data.List) != 1 {
		t.Fatalf("期望返回 1 条无重复历史，实际 total=%d len=%d body=%s", listOut.Data.Total, len(listOut.Data.List), string(bodyList))
	}
	if listOut.Data.List[0].Title != "Beta" || listOut.Data.List[0].StrmPath != "" || listOut.Data.List[0].CloudPath != "" {
		t.Fatalf("Beta 不应串号显示 Alpha 的 STRM 路径: %+v", listOut.Data.List[0])
	}

	// 2. 验证同源文件重新整理覆盖旧记录时，旧 strm_record.transfer_id 被事务解绑
	if err := env.db.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/movies/Beta (2025)/Beta-Old.strm",
		MediaRelPath:  "movies/Beta (2025)/Beta-Old.mkv",
		StorageSlug:   "u115",
		CloudPath:     "/cloud/movies/Beta (2025)/Beta-Old.mkv",
		TransferID:    &idB,
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	idB2, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/downloads/Beta.mkv",
		SrcStorage:  "local",
		Dest:        "/cloud/movies/Beta (2025)/Beta (2025).mkv",
		DestStorage: "u115",
		Mode:        "upload_115",
		Type:        domain.MediaTypeMovie,
		Title:       "Beta",
		Year:        "2025",
		TMDBID:      930002,
		Status:      true,
		Date:        "2026-12-19 10:05:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if idB2 <= idB {
		t.Fatalf("同源覆写新 ID 应递增: old=%d new=%d", idB, idB2)
	}
	oldBetaStrm, _ := env.db.GetStrmByPath(ctx, "/strm/movies/Beta (2025)/Beta-Old.strm")
	if oldBetaStrm == nil || oldBetaStrm.TransferID != nil {
		t.Fatalf("同源覆写删除旧历史时应同步解绑旧 strm_record.transfer_id，实际=%+v", oldBetaStrm)
	}

	// 3. 人工注入脏库撞车（1 条新历史同时撞 2 条旧脏 STRM + 1 条自身真实 STRM），验证 API 列表不重复、不串号
	if err := env.db.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/movies/DirtyOne (2021)/DirtyOne.strm",
		MediaRelPath:  "movies/DirtyOne (2021)/DirtyOne.mkv",
		StorageSlug:   "u115",
		CloudPath:     "/cloud/movies/DirtyOne (2021)/DirtyOne.mkv",
		TransferID:    &idB2,
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.db.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/movies/DirtyTwo (2022)/DirtyTwo.strm",
		MediaRelPath:  "movies/DirtyTwo (2022)/DirtyTwo.mkv",
		StorageSlug:   "u115",
		CloudPath:     "/cloud/movies/DirtyTwo (2022)/DirtyTwo.mkv",
		TransferID:    &idB2,
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.db.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/movies/Beta (2025)/Beta (2025).strm",
		MediaRelPath:  "movies/Beta (2025)/Beta (2025).mkv",
		StorageSlug:   "u115",
		CloudPath:     "/cloud/movies/Beta (2025)/Beta (2025).mkv",
		TransferID:    &idB2,
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	respDirty, bodyDirty := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/history/transfer?page=1&count=20", env.token, nil)
	if respDirty.StatusCode != http.StatusOK {
		t.Fatalf("脏库 GET /history/transfer 失败: status=%d body=%s", respDirty.StatusCode, string(bodyDirty))
	}
	var dirtyOut struct {
		Success bool `json:"success"`
		Data    struct {
			Total int                      `json:"total"`
			List  []db.TransferHistoryView `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bodyDirty, &dirtyOut); err != nil {
		t.Fatal(err)
	}
	if dirtyOut.Data.Total != 1 || len(dirtyOut.Data.List) != 1 {
		t.Fatalf("1 条历史撞 3 条 STRM 时绝不能翻倍重复，期望 1 条，实际 total=%d len=%d", dirtyOut.Data.Total, len(dirtyOut.Data.List))
	}
	if dirtyOut.Data.List[0].StrmPath != "/strm/movies/Beta (2025)/Beta (2025).strm" {
		t.Fatalf("期望精准匹配自身 Beta STRM，实际=%+v", dirtyOut.Data.List[0])
	}

	// 4. 撞车安全删除测试：删除本地记录 Gamma (deletedest=true) 时，绝不能误删撞车旧剧的无辜 .strm 文件
	tmpDir := t.TempDir()
	gammaLocalDest := filepath.Join(tmpDir, "media", "movies", "Gamma (2026)", "Gamma (2026).mkv")
	unrelatedStrmFile := filepath.Join(tmpDir, "strm", "movies", "Innocent (2024)", "Innocent (2024).strm")
	if err := os.MkdirAll(filepath.Dir(gammaLocalDest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(unrelatedStrmFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gammaLocalDest, []byte("gamma-local"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedStrmFile, []byte("http://localhost:4500/api/v1/strm/redirect?path=innocent"), 0o644); err != nil {
		t.Fatal(err)
	}

	resG, err := env.db.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, status, date)
		 VALUES (?, 'local', ?, 'local', 'copy', '电影', 'Gamma', '2026', 930003, ?, '2026-12-19 10:20:00')`,
		"/downloads/Gamma.mkv", gammaLocalDest, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	idG, _ := resG.LastInsertId()
	if err := env.db.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      unrelatedStrmFile,
		MediaRelPath:  "movies/Innocent (2024)/Innocent (2024).mkv",
		StorageSlug:   "u115",
		CloudPath:     "/cloud/movies/Innocent (2024)/Innocent (2024).mkv",
		TransferID:    &idG,
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	respDelG, bodyDelG := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idG, 10)+"&deletedest=true", env.token, nil)
	if respDelG.StatusCode != http.StatusOK {
		t.Fatalf("删除 Gamma 历史失败: status=%d body=%s", respDelG.StatusCode, string(bodyDelG))
	}
	if _, err := os.Stat(gammaLocalDest); !os.IsNotExist(err) {
		t.Fatalf("Gamma 自身的本地目标文件应已删除: err=%v", err)
	}
	if _, err := os.Stat(unrelatedStrmFile); err != nil {
		t.Fatalf("撞车旧剧的无辜 STRM 文件绝不能被误删: err=%v", err)
	}
	// 删除 Gamma 历史记录后，旧脏 strm_record.transfer_id 也应顺带解绑置 NULL
	innocentRec, _ := env.db.GetStrmByPath(ctx, unrelatedStrmFile)
	if innocentRec == nil || innocentRec.TransferID != nil {
		t.Fatalf("删除历史 idG 后，关联 transfer_id 应已解绑且 strm_record 保留，实际=%+v", innocentRec)
	}
}
