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
	if !strings.Contains(freshView, `context_export({"ref":"r2","result":1,"path":"_work/out.txt"})`) {
		t.Fatalf("超大结果首展提示应附带精确 ref/result 的 context_export 样例: %s", freshView[max(0, len(freshView)-300):])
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

	// 单工具轮省略 result 时默认导出纯工具正文（可直接 json.load，不带转写头）。
	resSingle, err := exportTool.Execute(context.Background(), json.RawMessage(`{"ref":"r2","path":"_work/tcc/single_default.json"}`))
	if err != nil || resSingle.IsError {
		t.Fatalf("单工具轮省略 result 导出失败: res=%+v err=%v", resSingle, err)
	}
	singleData, err := os.ReadFile(filepath.Join(workdir, "_work", "tcc", "single_default.json"))
	if err != nil || string(singleData) != bigJSON {
		t.Fatalf("单工具轮省略 result 应直接导出纯 JSON 正文: err=%v prefix=%q", err, string(singleData[:min(40, len(singleData))]))
	}

	// 多工具轮省略 result 时导出完整转写，并在回执里提示传 result。
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "m1", Function: llm.FunctionCall{Name: "afs_cat"}},
		{ID: "m2", Function: llm.FunctionCall{Name: "afs_cat"}},
	}})
	_ = mgr.AppendToolResult("m1", "afs_cat", `{"k":1}`)
	_ = mgr.AppendToolResult("m2", "afs_cat", `{"k":2}`)
	resMulti, err := exportTool.Execute(context.Background(), json.RawMessage(`{"ref":"r3","path":"_work/tcc/multi.txt"}`))
	if err != nil || resMulti.IsError || !strings.Contains(resMulti.Content, "导出单条原始正文请传 result") {
		t.Fatalf("多工具轮省略 result 应导出转写并提示传 result: res=%+v err=%v", resMulti, err)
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

func TestSnapshotOffloadsLargeContentToBlobsAndRestores(t *testing.T) {
	blobDir := filepath.Join(t.TempDir(), "demo.blobs")
	mgr := New()
	mgr.SetBlobDir(blobDir)
	mgr.AppendUser("拉取超大 TCC 配置")
	huge := "HEAD_MARKER:" + strings.Repeat("A", blobOffloadMinBytes+100000) + ":TAIL_MARKER"
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "t1", Function: llm.FunctionCall{Name: "afs_cat"}}}})
	if err := mgr.AppendToolResult("t1", "afs_cat", huge); err != nil {
		t.Fatal(err)
	}

	snapData, err := mgr.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapData) > 16*1024 {
		t.Fatalf("外置 blob 后快照 JSON 应保持极小体积，实际 %d 字节", len(snapData))
	}
	if !strings.Contains(string(snapData), `"content_blob"`) || strings.Contains(string(snapData), ":TAIL_MARKER") {
		t.Fatalf("快照 JSON 应写入 content_blob 指针而非内联大正文: %s", string(snapData))
	}
	entries, err := os.ReadDir(blobDir)
	if err != nil || len(entries) != 1 || !isValidBlobName(entries[0].Name()) {
		t.Fatalf("blob 目录应生成 1 个按 SHA-256 命名的只读文件: entries=%v err=%v", entries, err)
	}

	// 第二次 Snapshot 复用缓存的 blobRefs，不新增文件且结果一致。
	snapData2, err := mgr.Snapshot()
	if err != nil || string(snapData2) != string(snapData) {
		t.Fatalf("重复 Snapshot 应保持确定性输出: err=%v", err)
	}

	// Restore 完整恢复正文，且保留 blobDir 供后续快照复用。
	restored := New()
	restored.SetBlobDir(blobDir)
	if err := restored.Restore(snapData); err != nil {
		t.Fatal(err)
	}
	if restored.records[1].Messages[1].Content != huge {
		t.Fatalf("Restore 未还原完整 blob 正文: got len=%d want=%d", len(restored.records[1].Messages[1].Content), len(huge))
	}
	slot := 1
	page, err := restored.read(readArgs{Ref: 2, Result: &slot, Offset: len(huge) - 12, Limit: 20})
	if err != nil || !strings.Contains(page, ":TAIL_MARKER") {
		t.Fatalf("恢复后 context_read 应能读取原文尾部: page=%q err=%v", page, err)
	}

	// 非法 blob 名称应被拒绝。
	badSnap := strings.Replace(string(snapData), entries[0].Name(), "../escape.txt", 1)
	badMgr := New()
	badMgr.SetBlobDir(blobDir)
	if err := badMgr.Restore([]byte(badSnap)); err == nil {
		t.Fatal("应拒绝非法 content_blob 路径")
	}
}
