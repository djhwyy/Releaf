package agent

import (
	"encoding/json"
	"strings"

	"github.com/djhwyy/Releaf/pkg/llm"
)

const finishGuidance = `每轮必须调用工具。还有工作就执行相应工具；可以直接回答的问题无需其他工具。完成时单独调用 finish({"answer":"面向用户的完整答复"})，不能重复或与其他工具混发。finish 仅提交候选答复；收到验收反馈后继续工作并重新提交。`

var finishSpec = llm.ToolSpec{
	Name:        "finish",
	Description: "提交最终候选答复前，先处理完后台任务。finish 必须是本轮唯一的工具调用：不可与其他工具一起调用，也不可重复调用，否则整批不执行。",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string","minLength":1,"description":"面向用户的完整自然语言答复，交付时按原文展示。直接回答用户的问题，按需包含依据、结果、路径或未解决事项。"}},"required":["answer"],"additionalProperties":false}`),
}

// 普通调用返回两个空串；拒绝原因非空时整批未执行。
func finishSubmission(calls []llm.ToolCall) (answer, rejection string) {
	if len(calls) == 0 {
		return "", "上一轮只有文本，未执行任何工具。请调用工具继续工作，或单独调用 finish 提交答复。"
	}
	for _, c := range calls {
		if c.Function.Name != "finish" {
			continue
		}
		if len(calls) != 1 {
			return "", "finish 必须是本轮唯一调用；上一批工具均未执行。"
		}
		var args map[string]json.RawMessage
		if json.Unmarshal([]byte(c.Function.Arguments), &args) != nil || len(args) != 1 || json.Unmarshal(args["answer"], &answer) != nil || strings.TrimSpace(answer) == "" {
			return "", "finish 参数无效，只能提交一个非空字符串字段 answer；未提交候选答复。"
		}
		return answer, ""
	}
	return "", ""
}
