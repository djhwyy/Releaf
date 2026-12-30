package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/djhwyy/Releaf/pkg/tool"
)

const (
	planTool     = "update_plan"
	planGuidance = `处理多步骤、多模块或长程任务时，可用 update_plan 拆解并维护步骤清单（覆盖用户提出的全部范围与子目标），随进展更新状态；计划独立于工作视图持久化，执行 context_edit 后仍保留。尽量将 update_plan 与本轮工作工具同批发出，不必专程单独花一轮只更新计划；仅在步骤结果已实际核验后再标为 completed，受阻或未完成的项保持 pending。无剩余工作时直接交付最终答复，无需为改最后一项状态额外多跑一轮；若同一会话开启不相关的新任务且旧计划已不适用，直接覆盖或传 {"steps":[]} 清空。简单单步任务无需建立计划。`
)

type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

type PlanState struct {
	Version     int        `json:"version"`
	Explanation string     `json:"explanation,omitempty"`
	Steps       []PlanStep `json:"steps"`
}

func (p *PlanState) formatNotice() string {
	if p == nil || len(p.Steps) == 0 {
		return ""
	}
	var builder strings.Builder
	completed := 0
	for _, item := range p.Steps {
		if item.Status == "completed" {
			completed++
		}
	}
	fmt.Fprintf(&builder, "[当前任务计划 v%d（已完成 %d/%d）]", p.Version, completed, len(p.Steps))
	if p.Explanation != "" {
		fmt.Fprintf(&builder, " %s", p.Explanation)
	}
	for _, item := range p.Steps {
		marker := "[ ]"
		switch item.Status {
		case "completed":
			marker = "[x]"
		case "in_progress":
			marker = "[>]"
		}
		fmt.Fprintf(&builder, "\n- %s %s", marker, item.Step)
	}
	return builder.String()
}

func (p *PlanState) allCompleted() bool {
	if p == nil || len(p.Steps) == 0 {
		return false
	}
	for _, item := range p.Steps {
		if item.Status != "completed" {
			return false
		}
	}
	return true
}

func (a *Agent) planEditor() tool.Tool {
	stepSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"step":   tool.StringProp("步骤说明（简洁、可核验）"),
			"status": tool.StringEnumProp("步骤状态：pending / in_progress / completed", "pending", "in_progress", "completed"),
		},
		"required":             []string{"step", "status"},
		"additionalProperties": false,
	}
	params := tool.ObjectSchema(map[string]any{
		"explanation": tool.StringProp("可选：本次建立或调整计划的简短说明"),
		"steps": map[string]any{
			"type":        "array",
			"description": "1–16 条有序步骤（并行推进多个独立步骤时可同时标记多条 in_progress）；传空数组可清空当前计划",
			"items":       stepSchema,
		},
	}, "steps")
	spec := tool.Spec{
		Name:        planTool,
		Description: "建立或整体更新当前任务的轻量执行计划，用于多步骤/多模块任务防遗漏与跨阶段跟踪；计划在 context_edit 与会话恢复后仍保留。",
		Parameters:  params,
	}
	return tool.NewFuncTool(spec, func(_ context.Context, raw json.RawMessage) (tool.Result, error) {
		var payload struct {
			Explanation string      `json:"explanation"`
			Steps       *[]PlanStep `json:"steps"`
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&payload); err != nil {
			return tool.Result{}, err
		}
		if payload.Steps == nil {
			return tool.ErrorResult("缺少必填字段 steps（传空数组 [] 可清空当前计划）"), nil
		}
		steps := *payload.Steps
		explanation := strings.TrimSpace(payload.Explanation)
		if len([]rune(explanation)) > 512 {
			return tool.ErrorResult("explanation 最多 512 字符"), nil
		}
		if len(steps) == 0 {
			a.plan = nil
			return tool.TextResult("已清空当前任务计划"), nil
		}
		if len(steps) > 16 {
			return tool.ErrorResult("计划最多包含 16 条步骤"), nil
		}
		seen := map[string]bool{}
		inProgressCount := 0
		completedCount := 0
		pendingCount := 0
		cleaned := make([]PlanStep, len(steps))
		for idx, item := range steps {
			stepText := strings.TrimSpace(item.Step)
			if stepText == "" || seen[stepText] || len([]rune(stepText)) > 256 {
				return tool.ErrorResult("步骤文本须非空、不重复，且每条最多 256 字符"), nil
			}
			seen[stepText] = true
			switch item.Status {
			case "pending":
				pendingCount++
			case "in_progress":
				inProgressCount++
			case "completed":
				completedCount++
			default:
				return tool.ErrorResult("步骤 status 仅支持 pending、in_progress、completed"), nil
			}
			cleaned[idx] = PlanStep{Step: stepText, Status: item.Status}
		}
		version := 1
		if a.plan != nil {
			version = a.plan.Version + 1
		}
		a.plan = &PlanState{
			Version:     version,
			Explanation: explanation,
			Steps:       cleaned,
		}
		return tool.TextResult(fmt.Sprintf("已保存任务计划 v%d，共 %d 项（已完成 %d，进行中 %d，待办 %d）", version, len(cleaned), completedCount, inProgressCount, pendingCount)), nil
	})
}
