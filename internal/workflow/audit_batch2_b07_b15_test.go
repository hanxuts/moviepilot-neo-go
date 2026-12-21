package workflow

import (
	"context"
	"path"
	"strings"
	"testing"
)

type b07TransferOutcomeGW struct {
	destBySrc map[string]string
	skipped   map[string]bool
}

func (g *b07TransferOutcomeGW) Transfer(_ context.Context, _ FileItem) error { return nil }

func (g *b07TransferOutcomeGW) IsTransferred(_ context.Context, p, _ string) (bool, error) {
	return g.skipped[p], nil
}

func (g *b07TransferOutcomeGW) TransferWithOutcomes(_ context.Context, item FileItem) ([]FileItem, error) {
	dest := g.destBySrc[item.Path]
	return []FileItem{{
		Storage: item.Storage,
		Type:    "file",
		Path:    dest,
		Name:    path.Base(dest),
	}}, nil
}

func TestB07_TransferFileActionReplacesFileItemsWithoutLeakingSeedingSource(t *testing.T) {
	ctx := context.Background()
	seedPath := "/downloads/pt/Sample.Movie.2025.2160p/Sample.Movie.2025.mkv"
	libPath := "/media/Movies/Sample Movie (2025)/Sample Movie (2025).mkv"

	// 验证契约声明 Merge == "replace"
	contract := (transferFileAction{}).Contract()
	if len(contract.Outputs) != 1 || contract.Outputs[0].Name != "fileitems" || contract.Outputs[0].Merge != "replace" {
		t.Fatalf("transferFileAction.Contract().Outputs 必须声明 fileitems Merge=replace，实际=%+v", contract.Outputs)
	}

	// 1. 完整 DAG 引擎执行 TransferFileAction -> ScrapeFileAction（硬链模式：做种源文件与目标库文件均存在）
	mediaSpy := &recordingScrapeMediaGW{}
	eng := NewEngine(NewRegistry(), &ActionDeps{
		Transfer: &b07TransferOutcomeGW{
			destBySrc: map[string]string{seedPath: libPath},
		},
		Media:   mediaSpy,
		Storage: &existOnlyPathsStorageGW{existing: map[string]bool{seedPath: true, libPath: true}},
	})

	ac := NewActionContext()
	ac.FileItems = []FileItem{{Storage: "local", Type: "file", Path: seedPath, Name: "Sample.Movie.2025.mkv"}}
	ac.Artifacts["fileitems"] = ac.FileItems

	wf := &Workflow{
		ID:      701,
		Name:    "B07 Transfer Then Scrape",
		Context: ac,
		Actions: []Action{
			{ID: "n_transfer", Type: "TransferFileAction", Name: "整理文件", Data: map[string]any{"source": "fileitems"}},
			{ID: "n_scrape", Type: "ScrapeFileAction", Name: "刮削文件"},
		},
		Flows: []ActionFlow{
			{ID: "f1", Source: "n_transfer", Target: "n_scrape"},
		},
	}

	res := eng.Execute(ctx, wf, false, nil)
	if !res.Success {
		t.Fatalf("工作流执行失败: %s (err=%v)", res.ErrMsg, res.Err)
	}
	if len(mediaSpy.scrapedPaths) != 1 || mediaSpy.scrapedPaths[0] != libPath {
		t.Fatalf("下游 ScrapeFileAction 只能收到整理后的目标库路径 [%s]，严禁追加保留做种源路径 [%s]，实际=%v", libPath, seedPath, mediaSpy.scrapedPaths)
	}

	// 2. 当所有做种源文件已跳过未产出任何新整理目标时，下游同样不得收到原做种源路径
	mediaSpy2 := &recordingScrapeMediaGW{}
	eng2 := NewEngine(NewRegistry(), &ActionDeps{
		Transfer: &b07TransferOutcomeGW{
			skipped: map[string]bool{seedPath: true},
		},
		Media:   mediaSpy2,
		Storage: &existOnlyPathsStorageGW{existing: map[string]bool{seedPath: true}},
	})
	ac2 := NewActionContext()
	ac2.FileItems = []FileItem{{Storage: "local", Type: "file", Path: seedPath, Name: "Sample.Movie.2025.mkv"}}
	ac2.Artifacts["fileitems"] = ac2.FileItems
	wf2 := &Workflow{
		ID:      702,
		Name:    "B07 All Skipped",
		Context: ac2,
		Actions: wf.Actions,
		Flows:   wf.Flows,
	}
	res2 := eng2.Execute(ctx, wf2, false, nil)
	if !res2.Success {
		t.Fatalf("跳过场景工作流执行失败: %s", res2.ErrMsg)
	}
	if len(mediaSpy2.scrapedPaths) != 0 {
		t.Fatalf("全部跳过时下游 ScrapeFileAction 绝不能回退刮削原做种源路径，实际=%v", mediaSpy2.scrapedPaths)
	}
}

type b15MockPluginActionGW struct {
	resp map[string]any
	err  error
}

func (g *b15MockPluginActionGW) ListPluginActions() []PluginActionSpec {
	return []PluginActionSpec{{
		Type:     "plugin.demo.check",
		PluginID: "demo",
		ActionID: "check",
		Name:     "演示动作",
		Running:  true,
		Enabled:  true,
	}}
}

func (g *b15MockPluginActionGW) InvokePluginAction(_ context.Context, _, _ string, _, _ map[string]any) (map[string]any, error) {
	return g.resp, g.err
}

func TestB15_PluginDynamicActionFailsOnHTTP200SuccessFalse(t *testing.T) {
	ctx := context.Background()
	spec := PluginActionSpec{
		Type:     "plugin.demo.check",
		PluginID: "demo",
		ActionID: "check",
		Name:     "演示动作",
		Running:  true,
		Enabled:  true,
	}
	act := pluginDynamicAction{spec: spec}

	// HTTP 200 返回 {"success": false, "message": "upstream quota exceeded"} -> 必须判定失败并透出错误信息
	resFail := act.Execute(ctx, ActionRequest{
		Action:  Action{ID: "p1", Type: spec.Type},
		Context: NewActionContext(),
		Deps: &ActionDeps{
			PluginActions: &b15MockPluginActionGW{
				resp: map[string]any{
					"success": false,
					"message": "upstream quota exceeded",
				},
			},
		},
	})
	if resFail.Success {
		t.Fatalf("HTTP 200 返回 {success: false} 时 pluginDynamicAction 必须返回 Success=false")
	}
	if !strings.Contains(resFail.Message, "upstream quota exceeded") {
		t.Fatalf("失败消息应透出插件错误信息，实际=%q", resFail.Message)
	}

	// HTTP 200 返回 {"success": true, "message": "ok"} -> 正常成功
	resOK := act.Execute(ctx, ActionRequest{
		Action:  Action{ID: "p2", Type: spec.Type},
		Context: NewActionContext(),
		Deps: &ActionDeps{
			PluginActions: &b15MockPluginActionGW{
				resp: map[string]any{
					"success": true,
					"message": "done",
					"outputs": map[string]any{"count": 3},
				},
			},
		},
	})
	if !resOK.Success || resOK.Message != "done" {
		t.Fatalf("HTTP 200 返回 {success: true} 应成功，实际=%+v", resOK)
	}
}
