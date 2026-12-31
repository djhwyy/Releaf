package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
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

func TestGlobGrepAndSymlinkContainment(t *testing.T) {
	reg, dir := newTestRegistry(t)

	// 准备嵌套目录、噪声目录、二进制文件和目录外软链接
	for rel, content := range map[string]string{
		"pkg/a.go":            "package pkg\nfunc Hello() string { return \"world\" }\n",
		"pkg/sub/b.go":        "package sub\n// TODO: check price\nfunc ExportCSV() {}\n",
		"README.md":           "# Hello\nexport csv guide\n",
		".git/config":         "Hello secret git\n",
		"node_modules/x/a.go": "Hello vendor noise\n",
	} {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg/bin.dat"), []byte("Hello\x00binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.go")
	if err := os.WriteFile(secret, []byte("Hello OUTSIDE_SECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "pkg/escape.go")); err != nil {
		t.Fatal(err)
	}

	// 1. glob 递归匹配，自动跳过 .git、node_modules 与逃逸软链接
	res := call(t, reg, "glob", map[string]any{"pattern": "**/*.go"})
	if res.IsError {
		t.Fatalf("glob error: %+v", res)
	}
	if !strings.Contains(res.Content, "pkg/a.go") || !strings.Contains(res.Content, "pkg/sub/b.go") {
		t.Fatalf("glob missing matches:\n%s", res.Content)
	}
	for _, skip := range []string{"node_modules", ".git", "escape.go"} {
		if strings.Contains(res.Content, skip) {
			t.Fatalf("glob should skip %s:\n%s", skip, res.Content)
		}
	}

	// 2. grep 支持正则、files_only、ignore_case、context_lines、glob 过滤，并跳过二进制和逃逸软链接
	res = call(t, reg, "grep", map[string]any{"pattern": "Hello", "files_only": true})
	if res.IsError {
		t.Fatalf("grep files_only error: %+v", res)
	}
	if !strings.Contains(res.Content, "pkg/a.go") || !strings.Contains(res.Content, "README.md") {
		t.Fatalf("grep files_only output:\n%s", res.Content)
	}
	for _, skip := range []string{"bin.dat", "node_modules", ".git", "escape.go", "OUTSIDE_SECRET"} {
		if strings.Contains(res.Content, skip) {
			t.Fatalf("grep should skip %s:\n%s", skip, res.Content)
		}
	}

	res = call(t, reg, "grep", map[string]any{
		"pattern":       "exportcsv",
		"ignore_case":   true,
		"glob":          "*.go",
		"context_lines": 1,
	})
	if res.IsError {
		t.Fatalf("grep context error: %+v", res)
	}
	if !strings.Contains(res.Content, "pkg/sub/b.go:3: func ExportCSV()") || !strings.Contains(res.Content, "pkg/sub/b.go-2- // TODO: check price") {
		t.Fatalf("grep context output:\n%s", res.Content)
	}

	// 3. 符号链接逃逸校验：read_file 与 grep 均拒绝指向 workdir 之外的软链接
	if r := call(t, reg, "read_file", map[string]any{"path": "pkg/escape.go"}); !r.IsError {
		t.Fatalf("read_file should reject symlink outside workdir: %+v", r)
	}
	if r := call(t, reg, "write_file", map[string]any{"path": "pkg/escape.go", "content": "pwn"}); !r.IsError {
		t.Fatalf("write_file should reject symlink outside workdir: %+v", r)
	}
	if r := call(t, reg, "edit_file", map[string]any{"path": "pkg/escape.go", "old_text": "Hello", "new_text": "Bye"}); !r.IsError {
		t.Fatalf("edit_file should reject symlink outside workdir: %+v", r)
	}
	if r := call(t, reg, "grep", map[string]any{"pattern": "OUTSIDE_SECRET", "path": "pkg/escape.go"}); !r.IsError {
		t.Fatalf("grep should reject symlink outside workdir: %+v", r)
	}
}

func TestGrepLargeFileAndOversizedSkippedNotice(t *testing.T) {
	reg, dir := newTestRegistry(t)
	// 1. 超过 4 MiB（4,194,318 字节）的文件现在可直接流式搜到首行目标词
	large := "TARGET_ON_FIRST_LINE\n" + strings.Repeat("a", 4*1024*1024)
	if err := os.WriteFile(filepath.Join(dir, "four_mb.log"), []byte(large), 0o644); err != nil {
		t.Fatal(err)
	}
	res := call(t, reg, "grep", map[string]any{"pattern": "TARGET_ON_FIRST_LINE", "path": "four_mb.log"})
	if res.IsError || !strings.Contains(res.Content, "four_mb.log:1: TARGET_ON_FIRST_LINE") {
		t.Fatalf("4 MiB+ file should match line 1: %+v", res)
	}

	// 2. 当文件真的超过 maxGrepFileSize 上限时：单文件应报错，目录搜索应明确提示未搜索的大文件，绝不静默报“未找到”
	prev := maxGrepFileSize
	maxGrepFileSize = 1024
	t.Cleanup(func() { maxGrepFileSize = prev })

	huge := "NEEDLE_HERE\n" + strings.Repeat("x", 2048)
	if err := os.WriteFile(filepath.Join(dir, "huge.log"), []byte(huge), 0o644); err != nil {
		t.Fatal(err)
	}
	res = call(t, reg, "grep", map[string]any{"pattern": "NEEDLE_HERE", "path": "huge.log"})
	if !res.IsError || !strings.Contains(res.Content, "未执行搜索") {
		t.Fatalf("single oversized file should return error: %+v", res)
	}
	res = call(t, reg, "grep", map[string]any{"pattern": "NEEDLE_HERE", "path": "."})
	if res.IsError || !strings.Contains(res.Content, "跳过了") || !strings.Contains(res.Content, "huge.log") || !strings.Contains(res.Content, "未搜索") {
		t.Fatalf("directory grep must explicitly disclose skipped oversized files: %+v", res)
	}
}

func TestViewImageToolResizeAndSymlinkContainment(t *testing.T) {
	reg, dir := newTestRegistry(t)
	// 生成一张 2400x1200 的测试 PNG，验证默认 auto 会等比缩放到长边 1600px
	img := image.NewRGBA(image.Rect(0, 0, 2400, 1200))
	for y := 0; y < 1200; y += 20 {
		for x := 0; x < 2400; x += 20 {
			img.SetRGBA(x, y, color.RGBA{R: 80, G: 140, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "arch.png"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	outsideImg := filepath.Join(outside, "ext.png")
	if err := os.WriteFile(outsideImg, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideImg, filepath.Join(dir, "escape.png")); err != nil {
		t.Fatal(err)
	}

	res := call(t, reg, "view_image", map[string]any{"path": "arch.png"})
	if res.IsError || len(res.Images) != 1 {
		t.Fatalf("view_image failed: %+v", res)
	}
	got := res.Images[0]
	if got.Width != 1600 || got.Height != 800 || !strings.HasPrefix(got.DataURL, "data:image/") {
		t.Fatalf("unexpected resized image: %+v", got)
	}
	if r := call(t, reg, "view_image", map[string]any{"path": "note.txt"}); !r.IsError {
		t.Fatalf("non-image file should fail: %+v", r)
	}
	if r := call(t, reg, "view_image", map[string]any{"path": "escape.png"}); !r.IsError {
		t.Fatalf("symlink outside workdir should fail: %+v", r)
	}
}

func TestEditFileMultiAtomicAndValidation(t *testing.T) {
	dir := t.TempDir()
	reg := tool.NewRegistry()
	if err := RegisterAll(reg, dir); err != nil {
		t.Fatal(err)
	}
	orig := "alpha = 1\nbeta = 2\nfoo = x\nfoo = x\nremove_me\n"
	target := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(target, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 任一项失败时整文件原子不修改，并精确指出出错项
	res := call(t, reg, "edit_file", map[string]any{
		"path": "doc.txt",
		"edits": []map[string]any{
			{"old_text": "alpha = 1", "new_text": "alpha = 10"},
			{"old_text": "does_not_exist", "new_text": "nope"},
		},
	})
	if !res.IsError || !strings.Contains(res.Content, "edits[1]") || !strings.Contains(res.Content, "整文件未修改") {
		t.Fatalf("期望第 2 项失败并保持整文件未修改: %+v", res)
	}
	afterFail, err := os.ReadFile(target)
	if err != nil || string(afterFail) != orig {
		t.Fatalf("失败后文件不应被部分写入: got=%q err=%v", string(afterFail), err)
	}

	// 2. 禁止同时传入 edits 与顶层 old_text/new_text
	res = call(t, reg, "edit_file", map[string]any{
		"path":     "doc.txt",
		"old_text": "alpha = 1",
		"new_text": "alpha = 2",
		"edits":    []map[string]any{{"old_text": "beta = 2", "new_text": "beta = 3"}},
	})
	if !res.IsError || !strings.Contains(res.Content, "不能同时传入") {
		t.Fatalf("混用 edits 与顶层 old_text 应报错: %+v", res)
	}

	// 3. 缺参校验
	if r := call(t, reg, "edit_file", map[string]any{"path": "doc.txt"}); !r.IsError {
		t.Fatalf("既无 old_text 也无 edits 时应报错: %+v", r)
	}

	// 4. 多处按顺序原子应用（含普通替换、replace_all 与空串删除）
	res = call(t, reg, "edit_file", map[string]any{
		"path": "doc.txt",
		"edits": []map[string]any{
			{"old_text": "alpha = 1", "new_text": "alpha = 10"},
			{"old_text": "foo = x", "new_text": "foo = y", "replace_all": true},
			{"old_text": "remove_me\n", "new_text": ""},
		},
	})
	if res.IsError || !strings.Contains(res.Content, "3 项编辑") || !strings.Contains(res.Content, "4 处内容") {
		t.Fatalf("多处原子编辑应成功: %+v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	want := "alpha = 10\nbeta = 2\nfoo = y\nfoo = y\n"
	if string(got) != want {
		t.Fatalf("多处编辑结果不符:\ngot:\n%s\nwant:\n%s", string(got), want)
	}
}
