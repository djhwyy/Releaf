package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/tool"
)

func newTestRegistry(t *testing.T) (*tool.Registry, string) {
	t.Helper()
	dir := t.TempDir()
	reg := tool.NewRegistry()
	if err := RegisterAll(reg, dir); err != nil {
		t.Fatalf("RegisterAll error: %v", err)
	}
	return reg, dir
}

func call(t *testing.T, reg *tool.Registry, name string, args any) tool.Result {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return reg.Execute(context.Background(), name, data)
}

func TestFileTools(t *testing.T) {
	reg, dir := newTestRegistry(t)

	// write_file 自动创建父目录
	res := call(t, reg, "write_file", map[string]any{
		"path":    "sub/hello.txt",
		"content": "line1\nline2\nline3\nline4\n",
	})
	if res.IsError || !strings.Contains(res.Content, "已写入") {
		t.Fatalf("write_file: %+v", res)
	}
	data, err := os.ReadFile(filepath.Join(dir, "sub/hello.txt"))
	if err != nil || string(data) != "line1\nline2\nline3\nline4\n" {
		t.Fatalf("file content = %q, err=%v", string(data), err)
	}

	// read_file 分页与行号
	res = call(t, reg, "read_file", map[string]any{"path": "sub/hello.txt", "offset": 1, "limit": 2})
	if res.IsError {
		t.Fatalf("read_file: %+v", res)
	}
	if !strings.Contains(res.Content, "2\tline2") || !strings.Contains(res.Content, "3\tline3") || strings.Contains(res.Content, "line1") {
		t.Fatalf("read_file content:\n%s", res.Content)
	}
	if !strings.Contains(res.Content, "文件共 4 行") {
		t.Fatalf("read_file footer missing:\n%s", res.Content)
	}

	// read_file offset 超出范围
	res = call(t, reg, "read_file", map[string]any{"path": "sub/hello.txt", "offset": 99})
	if res.IsError || !strings.Contains(res.Content, "超出范围") {
		t.Fatalf("read_file offset out of range: %+v", res)
	}

	// edit_file：唯一替换
	res = call(t, reg, "edit_file", map[string]any{
		"path":     "sub/hello.txt",
		"old_text": "line2",
		"new_text": "LINE2",
	})
	if res.IsError || !strings.Contains(res.Content, "1 处") {
		t.Fatalf("edit_file: %+v", res)
	}
	// edit_file：找不到 old_text
	res = call(t, reg, "edit_file", map[string]any{
		"path":     "sub/hello.txt",
		"old_text": "not-exist",
		"new_text": "x",
	})
	if !res.IsError || !strings.Contains(res.Content, "未在") {
		t.Fatalf("edit_file not found: %+v", res)
	}

	// 多次匹配 + replace_all
	res = call(t, reg, "write_file", map[string]any{"path": "dup.txt", "content": "a a a"})
	if res.IsError {
		t.Fatalf("write dup: %+v", res)
	}
	res = call(t, reg, "edit_file", map[string]any{"path": "dup.txt", "old_text": "a", "new_text": "b"})
	if !res.IsError || !strings.Contains(res.Content, "3 次") {
		t.Fatalf("edit_file duplicate should fail: %+v", res)
	}
	res = call(t, reg, "edit_file", map[string]any{"path": "dup.txt", "old_text": "a", "new_text": "b", "replace_all": true})
	if res.IsError || !strings.Contains(res.Content, "3 处") {
		t.Fatalf("edit_file replace_all: %+v", res)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "dup.txt"))
	if string(data) != "b b b" {
		t.Fatalf("dup content = %q", string(data))
	}

	// list_files 非递归 & 递归
	res = call(t, reg, "list_files", map[string]any{"path": "."})
	if res.IsError || !strings.Contains(res.Content, "sub/") || !strings.Contains(res.Content, "dup.txt") {
		t.Fatalf("list_files: %+v", res)
	}
	res = call(t, reg, "list_files", map[string]any{"path": ".", "recursive": true})
	if res.IsError || !strings.Contains(res.Content, "sub/hello.txt") {
		t.Fatalf("list_files recursive: %+v", res)
	}

	// 路径越界拒绝
	res = call(t, reg, "read_file", map[string]any{"path": "../escape.txt"})
	if !res.IsError || !strings.Contains(res.Content, "超出工作目录") {
		t.Fatalf("path escape should fail: %+v", res)
	}
	res = call(t, reg, "write_file", map[string]any{"path": "../escape.txt", "content": "x"})
	if !res.IsError || !strings.Contains(res.Content, "超出工作目录") {
		t.Fatalf("path escape write should fail: %+v", res)
	}

	// 缺少参数
	res = call(t, reg, "write_file", map[string]any{"path": "x.txt"})
	if !res.IsError || !strings.Contains(res.Content, "content") {
		t.Fatalf("write_file missing content: %+v", res)
	}
	res = call(t, reg, "edit_file", map[string]any{"path": "dup.txt", "old_text": "b"})
	if !res.IsError || !strings.Contains(res.Content, "new_text") {
		t.Fatalf("edit_file missing new_text: %+v", res)
	}
}

func TestBashTool(t *testing.T) {
	reg, dir := newTestRegistry(t)

	res := call(t, reg, "bash", map[string]any{"command": "echo hello && echo world >&2"})
	if res.IsError {
		t.Fatalf("bash echo: %+v", res)
	}
	if !strings.Contains(res.Content, "hello") || !strings.Contains(res.Content, "world") || !strings.Contains(res.Content, "[exit_code] 0") {
		t.Fatalf("bash output:\n%s", res.Content)
	}

	res = call(t, reg, "bash", map[string]any{"command": "touch made.txt && ls"})
	if res.IsError || !strings.Contains(res.Content, "made.txt") {
		t.Fatalf("bash in workdir: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "made.txt")); err != nil {
		t.Fatalf("bash 未在工作目录执行: %v", err)
	}

	res = call(t, reg, "bash", map[string]any{"command": "echo fail >&2; exit 3"})
	if !res.IsError || !strings.Contains(res.Content, "[exit_code] 3") || !strings.Contains(res.Content, "fail") {
		t.Fatalf("bash exit code: %+v", res)
	}

	res = call(t, reg, "bash", map[string]any{"command": "sleep 2", "timeout_seconds": 1})
	if !res.IsError || !strings.Contains(res.Content, "[timeout]") {
		t.Fatalf("bash timeout: %+v", res)
	}

	res = call(t, reg, "bash", map[string]any{"command": ""})
	if !res.IsError {
		t.Fatalf("bash empty command should fail: %+v", res)
	}
}

func TestBashLimitedBufferHeadTail(t *testing.T) {
	small := newLimitedBuffer(64)
	_, _ = small.Write([]byte("hello world"))
	if small.truncated || small.String("stdout") != "hello world" {
		t.Fatalf("small buffer = truncated:%v content:%q", small.truncated, small.String("stdout"))
	}

	buf := newLimitedBuffer(32)
	_, _ = buf.Write([]byte("首部标记😀"))
	_, _ = buf.Write([]byte(strings.Repeat("中", 40)))
	_, _ = buf.Write([]byte("尾部报错🙂"))
	got := buf.String("stdout")
	if !buf.truncated {
		t.Fatal("expected truncated buffer")
	}
	if !strings.Contains(got, "首部标记") || !strings.Contains(got, "尾部报错🙂") || !strings.Contains(got, "中间省略") {
		t.Fatalf("unexpected head/tail output: %q", got)
	}
}
