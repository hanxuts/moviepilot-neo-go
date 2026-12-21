package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

// TestHunt205_DeleteWorkflowStopsInflightDAGAndBlocksOnTimeout 验证 HUNT2-05：
// 1. DELETE /api/v1/workflow/{id} 删库前必须取消并等待在途异步 DAG 退出，上游收到取消信号且下游节点永不执行；
// 2. 若在途节点在等待预算内未能退出，必须返回 409 Conflict 且绝不物理删库。
func TestHunt205_DeleteWorkflowStopsInflightDAGAndBlocksOnTimeout(t *testing.T) {
	t.Run("删除运行中工作流取消上游并阻止下游孤儿执行", func(t *testing.T) {
		node1Started := make(chan struct{}, 1)
		node1Cancelled := make(chan struct{}, 1)
		var node2Executed atomic.Int32

		node1 := group3FakeWFAction{
			typ: "Hunt205BlockingNode1",
			fn: func(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult {
				select {
				case node1Started <- struct{}{}:
				default:
				}
				<-ctx.Done()
				select {
				case node1Cancelled <- struct{}{}:
				default:
				}
				return workflow.ActionResult{Success: false, Done: true, Message: "cancelled", Context: req.Context}
			},
		}
		node2 := group3FakeWFAction{
			typ: "Hunt205DownstreamNode2",
			fn: func(_ context.Context, req workflow.ActionRequest) workflow.ActionResult {
				node2Executed.Add(1)
				return workflow.ActionResult{Success: true, Done: true, Message: "ok", Context: req.Context}
			},
		}

		env := newGroup3Bug058Env(t, node1, node2)
		rrCreate := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "", `{
			"name": "hunt205-cancel-delete",
			"trigger_type": "manual",
			"actions": [
				{"id": "n1", "type": "Hunt205BlockingNode1", "name": "阻塞节点1"},
				{"id": "n2", "type": "Hunt205DownstreamNode2", "name": "下游节点2"}
			],
			"flows": [
				{"id": "f1", "source": "n1", "target": "n2"}
			]
		}`)
		if rrCreate.Code != http.StatusOK {
			t.Fatalf("创建测试工作流失败: %d %s", rrCreate.Code, rrCreate.Body.String())
		}
		var created struct {
			Data struct {
				ID int64 `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil || created.Data.ID <= 0 {
			t.Fatalf("解析工作流 ID 失败: err=%v body=%s", err, rrCreate.Body.String())
		}
		wfIDStr := strconv.FormatInt(created.Data.ID, 10)

		rrRun := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfIDStr+"/run?async=true", env.adminJWT, "", "")
		if rrRun.Code != http.StatusOK {
			t.Fatalf("异步启动工作流失败: %d %s", rrRun.Code, rrRun.Body.String())
		}

		select {
		case <-node1Started:
		case <-time.After(2 * time.Second):
			t.Fatal("节点 1 未按预期启动")
		}

		rrDel := doReqG3(t, env.handler, http.MethodDelete, "/api/v1/workflow/"+wfIDStr, env.adminJWT, "", "")
		if rrDel.Code != http.StatusOK {
			t.Fatalf("HUNT2-05: 删除运行中工作流应取消并等待退出后成功返回 200，实际=%d body=%s", rrDel.Code, rrDel.Body.String())
		}

		select {
		case <-node1Cancelled:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("HUNT2-05: 上游节点 1 未收到取消信号")
		}

		// 短暂等待确认无迟到孤儿执行或状态回写
		time.Sleep(50 * time.Millisecond)
		if got := node2Executed.Load(); got != 0 {
			t.Fatalf("HUNT2-05: 下游节点 2 永不应执行，实际 executed=%d", got)
		}
		row, err := env.db.GetWorkflowByID(context.Background(), created.Data.ID)
		if err != nil {
			t.Fatalf("回查数据库失败: %v", err)
		}
		if row != nil {
			t.Fatalf("HUNT2-05: 删除成功后数据库中不应残留工作流记录: %+v", row)
		}
	})

	t.Run("删除超时仍未退出返回409且不删库", func(t *testing.T) {
		stuckStarted := make(chan struct{}, 1)
		releaseStuck := make(chan struct{})
		stuckDone := make(chan struct{})
		delCtx, delCancel := context.WithCancel(context.Background())
		defer delCancel()

		stuckNode := group3FakeWFAction{
			typ: "Hunt205UninterruptibleNode",
			fn: func(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult {
				select {
				case stuckStarted <- struct{}{}:
				default:
				}
				// 等待 StopAndWait 发出取消信号后，立即触发删除请求等待预算耗尽，并继续阻塞直至测试清理释放，
				// 确定性复现 StopAndWait 超时未退出（wasRunning=true, exited=false）的 409 分支。
				<-ctx.Done()
				delCancel()
				<-releaseStuck
				close(stuckDone)
				return workflow.ActionResult{Success: true, Done: true, Message: "released", Context: req.Context}
			},
		}

		env := newGroup3Bug058Env(t, stuckNode)
		var wfID int64
		defer func() {
			close(releaseStuck)
			select {
			case <-stuckDone:
			case <-time.After(2 * time.Second):
			}
			// 等待后台 goroutine 释放运行锁，避免 t.Cleanup 关闭 DB 时竞态
			if wfID > 0 {
				deadline := time.Now().Add(2 * time.Second)
				for env.wfEngine.Locker.IsRunning(wfID) && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
			}
		}()

		rrCreate := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "", `{
			"name": "hunt205-timeout-delete",
			"trigger_type": "timer",
			"timer": "*/15 * * * *",
			"actions": [
				{"id": "s1", "type": "Hunt205UninterruptibleNode", "name": "顽固阻塞节点"}
			]
		}`)
		if rrCreate.Code != http.StatusOK {
			t.Fatalf("创建测试工作流失败: %d %s", rrCreate.Code, rrCreate.Body.String())
		}
		var created struct {
			Data struct {
				ID int64 `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil || created.Data.ID <= 0 {
			t.Fatalf("解析工作流 ID 失败: err=%v body=%s", err, rrCreate.Body.String())
		}
		wfID = created.Data.ID
		wfIDStr := strconv.FormatInt(wfID, 10)

		rrRun := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfIDStr+"/run?async=true", env.adminJWT, "", "")
		if rrRun.Code != http.StatusOK {
			t.Fatalf("异步启动工作流失败: %d %s", rrRun.Code, rrRun.Body.String())
		}

		select {
		case <-stuckStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("顽固阻塞节点未启动")
		}

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/workflow/"+wfIDStr, nil).WithContext(delCtx)
		req.Header.Set("Authorization", "Bearer "+env.adminJWT)
		rrDel := httptest.NewRecorder()
		env.handler.ServeHTTP(rrDel, req)

		if rrDel.Code != http.StatusConflict {
			t.Fatalf("HUNT2-05: 在途工作流停机超时必须返回 409 Conflict，实际=%d body=%s", rrDel.Code, rrDel.Body.String())
		}

		row, err := env.db.GetWorkflowByID(context.Background(), wfID)
		if err != nil || row == nil {
			t.Fatalf("HUNT2-05: 返回 409 时绝不得物理删库，实际 row=%+v err=%v", row, err)
		}
		// 验证未删库时原定时触发器已被恢复
		foundJob := false
		for _, j := range env.sched.List() {
			if j.ID == "workflow-"+wfIDStr {
				foundJob = true
				break
			}
		}
		if !foundJob {
			t.Fatalf("HUNT2-05: 删除因 409 中止后，原定时触发器应恢复注册")
		}
	})
}
