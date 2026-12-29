package contextmgr

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
)

func TestContextExportWritesFullArchivedResultInsideWorkdir(t *testing.T) {
	workdir := t.TempDir()
	mgr := New()
	mgr.AppendUser("分析大 JSON 配置")
	bigJSON := `{"biz_item_conf":{"a":1,"b":2},"pad":"` + strings.Repeat("x", 30000) + `"}`
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "afs_cat"}}}})
	if err := mgr.AppendToolResult("c1", "afs_cat", bigJSON); err != nil {
		t.Fatal(err)
	}

	// 验证大结果首展提示包含 context_export 入口。
	freshView := mgr.Messages()[2].Content
	if !strings.Contains(freshView, "context_export") {
		t.Fatalf("超大结果首展提示应说明可用 context_export: %s", freshView[max(0, len(freshView)-300):])
	}

	exportTool := ExportTool(mgr, workdir)
	res, err := exportTool.Execute(context.Background(), json.RawMessage(`{"ref":"r2","result":1,"path":"_work/tcc/conf.json"}`))
	if err != nil || res.IsError || !strings.Contains(res.Content, "_work/tcc/conf.json") {
		t.Fatalf("context_export 失败: res=%+v err=%v", res, err)
	}
	data, err := os.ReadFile(filepath.Join(workdir, "_work", "tcc", "conf.json"))
	if err != nil || string(data) != bigJSON {
		t.Fatalf("导出文件内容与归档原文不一致: err=%v len=%d", err, len(data))
	}

	// 越界路径与软链接逃逸均应被拒绝。
	if _, err := exportTool.Execute(context.Background(), json.RawMessage(`{"ref":"r2","result":1,"path":"../escape.json"}`)); err == nil {
		t.Fatal("应拒绝越出工作目录的相对路径")
	}
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(workdir, "link_out")); err != nil {
		t.Fatal(err)
	}
	if _, err := exportTool.Execute(context.Background(), json.RawMessage(`{"ref":"r2","result":1,"path":"link_out/escape.json"}`)); err == nil {
		t.Fatal("应拒绝穿透软链接写到工作目录外")
	}
}
