package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestDefaultModePlanPersistsAcrossContextEditAndSnapshot(t *testing.T) {
	mgr := contextmgr.New()
	reg := tool.NewRegistry()
	for _, tItem := range contextmgr.Tools(mgr) {
		if err := reg.Register(tItem); err != nil {
			t.Fatal(err)
		}
	}
	turnCount := 0
	sawPlanAfterFresh := false
	sawUpdatePlanTool := false
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		turnCount++
		if turnCount == 1 {
			for _, spec := range req.Tools {
				if spec.Name == planTool {
					sawUpdatePlanTool = true
				}
			}
			args := `{"explanation":"拆解四大模块","steps":[{"step":"盘点问答与RAG仓","status":"completed"},{"step":"盘点知识运维与MCP仓","status":"in_progress"},{"step":"汇总文档","status":"pending"}]}`
			return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "p1", Type: "function", Function: llm.FunctionCall{Name: planTool, Arguments: args}}}}}, nil
		}
		tailContent := req.Messages[len(req.Messages)-1].Content
		if turnCount == 2 {
			if !strings.Contains(tailContent, "[当前任务计划 v1（已完成 1/3）]") || !strings.Contains(tailContent, "- [>] 盘点知识运维与MCP仓") {
				t.Fatalf("第二轮尾部上下文应展示当前计划: %s", tailContent)
			}
			return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "e1", Type: "function", Function: llm.FunctionCall{Name: "context_edit", Arguments: `{"base":"fresh","summary":"切换到第二阶段"}`}}}}}, nil
		}
		if turnCount == 3 {
			if strings.Contains(tailContent, "[当前任务计划 v1（已完成 1/3）]") && strings.Contains(tailContent, "盘点知识运维与MCP仓") {
				sawPlanAfterFresh = true
			}
			return &llm.ChatResponse{Message: submit("全部完成")}, nil
		}
		t.Fatalf("意外轮次: %d", turnCount)
		return nil, nil
	})
	ag := New(client, reg, mgr, Options{MaxTurns: 5})
	res, err := ag.Run(context.Background(), "覆盖问答、知识运维和原子能力")
	if err != nil || res.FinalText != "全部完成" {
		t.Fatalf("运行失败: res=%+v err=%v", res, err)
	}
	if !sawUpdatePlanTool {
		t.Fatal("默认模式主 Agent 应暴露 update_plan 工具")
	}
	if !sawPlanAfterFresh {
		t.Fatal("context_edit(base=fresh) 后计划板应继续保留在尾部上下文中")
	}
	snap, err := ag.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored := New(client, reg, nil, Options{MaxTurns: 5})
	if err := restored.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if restored.plan == nil || restored.plan.Version != 1 || len(restored.plan.Steps) != 3 {
		t.Fatalf("快照恢复后计划状态丢失: %+v", restored.plan)
	}
}

func TestUpdatePlanValidationAndWorkerExclusion(t *testing.T) {
	ag := New(newFakeClient(nil), nil, nil, Options{})
	editor := ag.planEditor()

	res, err := editor.Execute(context.Background(), []byte(`{"steps":[{"step":"a","status":"in_progress"},{"step":"b","status":"in_progress"}]}`))
	if err != nil || res.IsError || ag.plan == nil || ag.plan.Version != 1 || !strings.Contains(res.Content, "进行中 2") {
		t.Fatalf("并行场景应允许多条 in_progress: res=%+v err=%v", res, err)
	}
	res, err = editor.Execute(context.Background(), []byte(`{"steps":[{"step":"a","status":"invalid"}]}`))
	if err != nil || !res.IsError {
		t.Fatalf("非法 status 应被拒绝: res=%+v err=%v", res, err)
	}
	res, err = editor.Execute(context.Background(), []byte(`{"steps":[{"step":"第一步","status":"completed"}]}`))
	if err != nil || res.IsError || ag.plan == nil || ag.plan.Version != 2 {
		t.Fatalf("合法计划应保存成功: res=%+v err=%v", res, err)
	}
	// 缺少 steps 或误传未知字段（如 plan）不应静默清空现有计划。
	res, err = editor.Execute(context.Background(), []byte(`{}`))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "缺少必填字段 steps") || ag.plan == nil {
		t.Fatalf("缺少 steps 应报错且保留原计划: res=%+v err=%v plan=%+v", res, err, ag.plan)
	}
	if _, err = editor.Execute(context.Background(), []byte(`{"plan":[{"step":"误用字段","status":"in_progress"}]}`)); err == nil || ag.plan == nil {
		t.Fatalf("传入未知字段 plan 应报错且保留原计划: err=%v plan=%+v", err, ag.plan)
	}
	res, err = editor.Execute(context.Background(), []byte(`{"steps":[]}`))
	if err != nil || res.IsError || ag.plan != nil {
		t.Fatalf("空数组应清空当前计划: res=%+v err=%v plan=%+v", res, err, ag.plan)
	}

	// 默认未开启 EnablePlan 的 Worker、以及 gated 模式不应混入 update_plan；开启 EnablePlan 的 Worker 应暴露。
	worker := New(newFakeClient(nil), nil, nil, Options{Worker: true})
	for _, spec := range worker.turnSpecs(false, false, false, nil) {
		if spec.Name == planTool {
			t.Fatal("未开启 EnablePlan 的 Worker 不应暴露 update_plan")
		}
	}
	planWorker := New(newFakeClient(nil), nil, nil, Options{Worker: true, EnablePlan: true})
	foundWorkerPlan := false
	for _, spec := range planWorker.turnSpecs(false, false, false, nil) {
		if spec.Name == planTool {
			foundWorkerPlan = true
		}
	}
	if !foundWorkerPlan {
		t.Fatal("开启 EnablePlan 的 Worker 应暴露 update_plan")
	}
	gated := New(newFakeClient(nil), nil, nil, Options{Task: &TaskOptions{}})
	for _, spec := range gated.turnSpecs(false, true, true, nil) {
		if spec.Name == planTool {
			t.Fatal("gated 验收模式已有 set_acceptance_checklist，不应重复暴露 update_plan")
		}
	}
}

func TestUpdatePlanSameTurnCallsRunExclusively(t *testing.T) {
	turn := 0
	client := newFakeClient(func(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
		turn++
		if turn == 1 {
			return &llm.ChatResponse{Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{
					{ID: "p1", Type: "function", Function: llm.FunctionCall{Name: planTool, Arguments: `{"steps":[{"step":"步骤一","status":"in_progress"}]}`}},
					{ID: "p2", Type: "function", Function: llm.FunctionCall{Name: planTool, Arguments: `{"steps":[{"step":"步骤一","status":"completed"},{"step":"步骤二","status":"in_progress"}]}`}},
				},
			}}, nil
		}
		return &llm.ChatResponse{Message: submit("ok")}, nil
	})
	ag := New(client, nil, nil, Options{MaxTurns: 4})
	res, err := ag.Run(context.Background(), "测试同轮两次计划更新")
	if err != nil || res.FinalText != "ok" {
		t.Fatalf("运行失败: res=%+v err=%v", res, err)
	}
	if ag.plan == nil || ag.plan.Version != 2 || len(ag.plan.Steps) != 2 || ag.plan.Steps[0].Status != "completed" {
		t.Fatalf("同轮两次 update_plan 应串行按序生效: %+v", ag.plan)
	}
}

func TestCompletedPlanAutoClearsOnFinish(t *testing.T) {
	turn := 0
	client := newFakeClient(func(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
		turn++
		if turn == 1 {
			return &llm.ChatResponse{Message: llm.Message{
				Role:      llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{ID: "p1", Type: "function", Function: llm.FunctionCall{Name: planTool, Arguments: `{"steps":[{"step":"全部完成","status":"completed"}]}`}}},
			}}, nil
		}
		return &llm.ChatResponse{Message: submit("任务交付")}, nil
	})
	ag := New(client, nil, nil, Options{MaxTurns: 4})
	res, err := ag.Run(context.Background(), "做完自动清计划")
	if err != nil || res.FinalText != "任务交付" {
		t.Fatalf("运行失败: res=%+v err=%v", res, err)
	}
	if ag.plan != nil {
		t.Fatalf("全部步骤 completed 且正常 finish 后应自动清理旧计划: %+v", ag.plan)
	}
}
