package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/task"
	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestReviewReservesVerdictRound(t *testing.T) {
	for _, tc := range []struct {
		name        string
		illegalCall bool
	}{
		{"证据不足仍能交付判定", false}, {"判定轮禁止执行工具", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round := 0
			events := []Event{}
			client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
				if len(req.Messages) > 0 && req.Messages[0].Content == SummarizeSystemPrompt {
					return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "已汇总前序审查读取记录。"}}, nil
				}
				round++
				if (len(req.Tools) == 0) != (round == reviewMaxTurns) {
					t.Fatalf("第 %d 轮工具配置不符", round)
				}
				call := llm.ToolCall{Type: "function", Function: llm.FunctionCall{Name: "review_read", Arguments: `{"ref":"r1"}`}}
				msg := llm.Message{ToolCalls: []llm.ToolCall{call}}
				if round == reviewMaxTurns {
					if !strings.Contains(req.Messages[len(req.Messages)-1].Content, fmt.Sprintf("第 %d/%d 轮", reviewMaxTurns, reviewMaxTurns)) {
						t.Fatal("未提供最后一轮提示")
					}
					if !tc.illegalCall {
						msg = llm.Message{Content: `{"status":"blocked","reason":"缺少仓库读取权限，无法验证"}`}
					}
				}
				return &llm.ChatResponse{Message: msg}, nil
			})
			a := New(client, nil, nil, Options{OnEvent: func(e Event) { events = append(events, e) }})
			a.state = &TaskState{FirstRef: 1, Objective: "读取仓库"}
			a.ctxmgr.AppendUser(strings.Repeat("证据", 500))
			got := a.reviewDelivery(context.Background(), 24, "尝试读取", &llm.Usage{})
			if got.Status != task.Blocked || round != reviewMaxTurns {
				t.Fatal(got, round)
			}
			if tc.illegalCall != strings.Contains(got.Reason, "未执行") {
				t.Fatal(got.Reason)
			}
			var starts, ends int
			for _, e := range events {
				if e.AgentID == "" || e.AgentID != events[0].AgentID || e.AgentType != independentReviewType || e.ParentTurn != 24 {
					t.Fatal("审查事件来源错误")
				}
				switch e.Type {
				case EventToolStart:
					starts++
				case EventToolEnd:
					ends++
					if e.IsError || e.Arguments == "" || len([]rune(e.Result)) > 513 {
						t.Fatal("回执失败或未截断")
					}
				}
			}
			last := events[len(events)-1]
			if starts != reviewMaxTurns-1 || ends != reviewMaxTurns-1 || last.Type != EventReviewEnd || last.Action != task.Blocked || last.Turns != reviewMaxTurns {
				t.Fatal(starts, ends, last)
			}
		})
	}
}

func TestIndependentReviewWithoutMandatoryChecklist(t *testing.T) {
	n, reviews := 0, 0
	c := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		m := llm.Message{}
		if strings.HasPrefix(req.Messages[0].Content, reviewPrompt) {
			reviews++
			if len(req.Messages) != 3 || len(req.Tools) != 2 || !strings.Contains(req.Messages[1].Content, "给出两种颜色") {
				t.Fatal("审查输入未隔离或丢失任务要求")
			}
			m.Content = `{"status":"needs_repair","reason":"只有一种颜色"}`
			if reviews == 3 {
				m.Content = `{"status":"complete","reason":"答复包含红色和蓝色"}`
			}
		} else {
			n++
			switch n {
			case 1:
				m = submit("已完成")
			case 2, 3:
				args := `{"items":["有颜色示例"],"reason":"初始目标"}`
				if n == 3 {
					args = `{"items":["答复给出两种颜色"],"reason":"核对用户数量要求"}`
				}
				m.ToolCalls = []llm.ToolCall{{Type: "function", Function: llm.FunctionCall{Name: checklistTool, Arguments: args}}}
			case 4:
				m = submit("红色")
			case 5:
				if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "只有一种颜色") {
					t.Fatal("缺少审查反馈")
				}
				m = submit("红色、蓝色")
			default:
				t.Fatal("无预期的模型调用")
			}
		}
		return &llm.ChatResponse{Message: m}, nil
	})
	opts := Options{MaxTurns: 5, Task: &TaskOptions{}}
	a := New(c, nil, nil, opts)
	r, err := a.Run(context.Background(), "给出两种颜色")
	if err != nil || r.Task.Status != task.Complete || r.Task.Checks != 3 || reviews != 3 || len(r.Task.Revisions) != 2 {
		t.Fatalf("验收错误：%+v %v", r, err)
	}
	b, err := a.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	next := New(c, nil, nil, opts)
	if err = next.Restore(b); err != nil || next.state.latestChecklist().Version != 2 {
		t.Fatal("清单未恢复", err)
	}
}

func TestSocialTurnLeavesTaskUnchanged(t *testing.T) {
	reviews := 0
	c := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		m := submit("你好！")
		if strings.HasPrefix(req.Messages[0].Content, reviewPrompt) {
			reviews++
			m = llm.Message{Content: `{"status":"complete","reason":"已回应问候"}`}
		}
		return &llm.ChatResponse{Message: m}, nil
	})
	a := New(c, nil, nil, Options{Task: &TaskOptions{}})
	if r, e := a.Run(context.Background(), "你好！"); e != nil || r.FinalText == "" || a.state.Status != task.Complete || reviews != 1 {
		t.Fatal(r, e)
	}
	a.state = &TaskState{Objective: "写报告", Checks: 2, Check: task.Check{Status: task.Blocked, Reason: "缺授权"}}
	if _, e := a.Run(context.Background(), "谢谢"); e != nil || a.state.Status != task.Blocked || a.state.Checks != 2 || len(a.state.Followups) != 0 {
		t.Fatal(a.state, e)
	}
	if reviews != 2 || len(c.Requests()) != 4 || isSocialTurn("你好，请写报告") {
		t.Fatal("不应吞掉实际请求")
	}
}

func TestIndependentReviewSeesLargeCandidateInFull(t *testing.T) {
	const midMarker = "候选答复中间关键交付内容_MUST_BE_VISIBLE"
	largeCandidate := "开头说明\n" + strings.Repeat("正文行。", 5000) + midMarker + strings.Repeat("后续行。", 5000) + "\n结尾说明"
	if len(largeCandidate) <= 32*1024 {
		t.Fatalf("candidate should exceed 32 KiB, got %d", len(largeCandidate))
	}
	var reviewerSawMarker bool
	c := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if strings.HasPrefix(req.Messages[0].Content, reviewPrompt) {
			if strings.Contains(req.Messages[1].Content, midMarker) && !strings.Contains(req.Messages[1].Content, "超长用户原话已归档") {
				reviewerSawMarker = true
			}
			return &llm.ChatResponse{Message: llm.Message{Content: `{"status":"complete","reason":"已完整核对候选答复"}`}}, nil
		}
		return &llm.ChatResponse{Message: submit(largeCandidate)}, nil
	})
	a := New(c, nil, nil, Options{Task: &TaskOptions{}})
	res, err := a.Run(context.Background(), "生成完整报告")
	if err != nil || res.FinalText != largeCandidate {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if !reviewerSawMarker {
		t.Fatal("独立审查者未能看到超过 32 KiB 的候选答复中间正文")
	}
}

func TestIndependentReviewAllowsReadOnlySearchToolsOnly(t *testing.T) {
	reg := tool.NewRegistry()
	for _, name := range []string{"read_file", "list_files", "glob", "grep", "view_image", "write_file", "edit_file", "bash"} {
		if err := reg.Register(echoTool(name, nil)); err != nil {
			t.Fatal(err)
		}
	}
	var reviewerTools []string
	c := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if strings.HasPrefix(req.Messages[0].Content, reviewPrompt) {
			for _, s := range req.Tools {
				reviewerTools = append(reviewerTools, s.Name)
			}
			return &llm.ChatResponse{Message: llm.Message{Content: `{"status":"complete","reason":"ok"}`}}, nil
		}
		return &llm.ChatResponse{Message: submit("完成")}, nil
	})
	a := New(c, reg, nil, Options{Task: &TaskOptions{}})
	if _, err := a.Run(context.Background(), "核对代码"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(reviewerTools, ",")
	for _, want := range []string{"read_file", "list_files", "glob", "grep", "view_image", "review_inspect", "review_read"} {
		if !strings.Contains(got, want) {
			t.Fatalf("独立审查缺少只读工具 %s: %v", want, reviewerTools)
		}
	}
	for _, forbid := range []string{"write_file", "edit_file", "bash"} {
		if strings.Contains(got, forbid) {
			t.Fatalf("独立审查不应获得写/执行工具 %s: %v", forbid, reviewerTools)
		}
	}
}

func TestIndependentReviewAutoCompactsOnLongInspection(t *testing.T) {
	reg := tool.NewRegistry()
	bigDoc := strings.Repeat("审查核对证据正文行。", 300)
	if err := reg.Register(tool.NewFuncTool(tool.Spec{
		Name:        "read_file",
		Description: "read file",
		Parameters:  tool.ObjectSchema(map[string]any{"path": tool.StringProp("path")}),
	}, func(_ context.Context, _ json.RawMessage) (tool.Result, error) {
		return tool.TextResult(bigDoc), nil
	})); err != nil {
		t.Fatal(err)
	}

	reviewTurns := 0
	summarizeCalls := 0
	var compactEvents []Event
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		sys := req.Messages[0].Content
		if sys == SummarizeSystemPrompt {
			summarizeCalls++
			return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "已核对前序文档，结论一致。"}}, nil
		}
		if strings.HasPrefix(sys, reviewPrompt) {
			reviewTurns++
			switch reviewTurns {
			case 1, 2:
				return &llm.ChatResponse{Message: llm.Message{
					Role: llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{{
						ID:       "r" + string(rune('0'+reviewTurns)),
						Type:     "function",
						Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"doc.md"}`},
					}},
				}}, nil
			default:
				if !strings.Contains(req.Messages[1].Content, "核对长文档交付") {
					t.Fatal("自动压缩后独立审查者应仍能看到原始 objective 与 candidate")
				}
				return &llm.ChatResponse{Message: llm.Message{Content: `{"status":"complete","reason":"已核对全部文件"}`}}, nil
			}
		}
		return &llm.ChatResponse{Message: submit("已完成交付")}, nil
	})
	ag := New(client, reg, nil, Options{
		Task:                  &TaskOptions{},
		AutoCompactTokens:     2500,
		AutoCompactKeepRecent: 1,
		OnEvent: func(ev Event) {
			if ev.AgentType == independentReviewType && ev.Type == EventContextChanged {
				compactEvents = append(compactEvents, ev)
			}
		},
	})
	res, err := ag.Run(context.Background(), "核对长文档交付")
	if err != nil || res.Task.Status != task.Complete {
		t.Fatalf("独立审查运行失败: res=%+v err=%v", res, err)
	}
	if summarizeCalls == 0 || len(compactEvents) == 0 {
		t.Fatalf("长审查超出阈值时应触发自动压缩: summarizeCalls=%d compactEvents=%+v", summarizeCalls, compactEvents)
	}
}
