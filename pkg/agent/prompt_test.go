package agent

import (
	"strings"
	"testing"
)

func TestDefaultSystemPromptSections(t *testing.T) {
	workdir := "/tmp/example-workdir"
	prompt := DefaultSystemPrompt(workdir)
	if !strings.Contains(prompt, workdir) {
		t.Fatalf("系统提示词缺少工作目录 %q", workdir)
	}
	for _, section := range []string{
		"# 运行环境",
		"# 任务执行原则",
		"# 安全与边界",
		"# 上下文自我管理",
		"# 工具、Skills 与子 Agent",
		"# 沟通与输出",
		"context_inspect",
		"context_edit",
		"context_read",
		"delegate_task",
		"load_skill",
		"glob",
		"grep",
		"view_image",
		"AGENTS.md",
		"GIT_TERMINAL_PROMPT=0",
		"git credential",
		"历史任务产物",
		"默认不会被自动压缩",
		"显式 context_edit(exclude)",
	} {
		if !strings.Contains(prompt, section) {
			t.Fatalf("系统提示词缺少 %q", section)
		}
	}
}
