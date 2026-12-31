package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/djhwyy/Releaf/pkg/tool"
)

const (
	defaultBashTimeout = 30
	maxBashTimeout     = 600
	maxBashOutput      = 512 << 10
)

type bashArgs struct {
	Command        string `json:"command"`
	TimeoutSeconds *int   `json:"timeout_seconds"`
}

func newBashTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "bash",
		Description: fmt.Sprintf("在工作目录下执行 shell 命令（sh -c）。返回 stdout、stderr 与退出码；单次输出上限 %d 字节（超限时保留首尾并省略中间），默认超时 %d 秒（最大 %d 秒）。常规文本文件的读取、新建与局部修改优先使用 read_file / write_file / edit_file（单文件多处替换可用 edits），避免默认用 bash 拼 sed、cat <<EOF 或 python3 替换脚本；需要运行命令、测试构建、程序化处理结构化数据，或专用文件工具受限/不适用（如超大文件分段读取、跨多文件批量正则变换或编辑工具无法处理）时再使用 bash。", maxBashOutput, defaultBashTimeout, maxBashTimeout),
		Parameters: tool.ObjectSchema(map[string]any{
			"command":         tool.StringProp("要执行的 shell 命令"),
			"timeout_seconds": tool.IntProp(fmt.Sprintf("超时时间（秒），默认 %d，最大 %d", defaultBashTimeout, maxBashTimeout)),
		}, "command"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args bashArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		command := strings.TrimSpace(args.Command)
		if command == "" {
			return tool.Result{}, fmt.Errorf("command 不能为空")
		}
		timeout := defaultBashTimeout
		if args.TimeoutSeconds != nil && *args.TimeoutSeconds > 0 {
			timeout = *args.TimeoutSeconds
		}
		if timeout > maxBashTimeout {
			timeout = maxBashTimeout
		}

		runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		defer cancel()

		cmd := exec.CommandContext(runCtx, "sh", "-c", command)
		cmd.Dir = w.root
		configureShellCancel(cmd)
		// 即使有脱离进程组的后代继承了输出管道，也只等待有限时间。
		cmd.WaitDelay = time.Second
		stdout := newLimitedBuffer(maxBashOutput)
		stderr := newLimitedBuffer(maxBashOutput)
		cmd.Stdout = stdout
		cmd.Stderr = stderr

		runErr := cmd.Run()
		if ctx.Err() != nil {
			return tool.Result{}, fmt.Errorf("命令执行被取消: %w", ctx.Err())
		}

		timedOut := runCtx.Err() == context.DeadlineExceeded
		pipeTimeout := errors.Is(runErr, exec.ErrWaitDelay)
		exitCode := 0
		if runErr != nil {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else if !timedOut && !pipeTimeout {
				return tool.Result{}, fmt.Errorf("执行命令失败: %w", runErr)
			} else {
				exitCode = -1
			}
		}

		var b strings.Builder
		if timedOut {
			fmt.Fprintf(&b, "[timeout] 命令执行超过 %d 秒被终止\n", timeout)
		} else if pipeTimeout {
			b.WriteString("[timeout] shell 已退出，输出管道仍被占用，已停止等待；输出可能不完整\n")
		}
		appendSection(&b, "stdout", stdout)
		appendSection(&b, "stderr", stderr)
		if b.Len() == 0 {
			fmt.Fprintf(&b, "命令执行完成，无输出\n")
		}
		fmt.Fprintf(&b, "[exit_code] %d", exitCode)

		res := tool.Result{Content: b.String(), IsError: exitCode != 0 || timedOut}
		return res, nil
	})
}

func appendSection(b *strings.Builder, name string, buf *limitedBuffer) {
	if buf.total == 0 {
		return
	}
	fmt.Fprintf(b, "[%s]\n", name)
	content := buf.String(name)
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}
	if buf.truncated {
		fmt.Fprintf(b, "（%s 共 %d 字节，已保留首尾共 %d 字节）\n", name, buf.total, buf.limit)
	}
}

// limitedBuffer 未超限时完整保存；超限时保留前一半和后一半字节并省略中间，避免丢失尾部报错。
type limitedBuffer struct {
	limit     int
	headLimit int
	tailLimit int
	head      bytes.Buffer
	tail      []byte
	total     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	headLimit := limit / 2
	return &limitedBuffer{
		limit:     limit,
		headLimit: headLimit,
		tailLimit: limit - headLimit,
	}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.total += n
	if !b.truncated {
		if b.head.Len()+n <= b.limit {
			b.head.Write(p)
			return n, nil
		}
		// 首次超出上限：把已有数据拆成 head + tail 窗口。
		b.truncated = true
		combined := append(append([]byte(nil), b.head.Bytes()...), p...)
		b.head.Reset()
		b.head.Write(combined[:b.headLimit])
		tailStart := len(combined) - b.tailLimit
		if tailStart < b.headLimit {
			tailStart = b.headLimit
		}
		b.tail = append(b.tail[:0], combined[tailStart:]...)
		return n, nil
	}
	if n >= b.tailLimit {
		b.tail = append(b.tail[:0], p[n-b.tailLimit:]...)
		return n, nil
	}
	overflow := len(b.tail) + n - b.tailLimit
	if overflow > 0 {
		b.tail = append(b.tail[overflow:], p...)
	} else {
		b.tail = append(b.tail, p...)
	}
	return n, nil
}

func (b *limitedBuffer) String(name string) string {
	if !b.truncated {
		return b.head.String()
	}
	head := trimTrailingIncompleteUTF8(b.head.Bytes())
	tail := trimLeadingIncompleteUTF8(b.tail)
	omitted := b.total - len(head) - len(tail)
	return fmt.Sprintf("%s\n……（%s 中间省略 %d 字节）……\n%s", string(head), name, omitted, string(tail))
}

func trimTrailingIncompleteUTF8(p []byte) []byte {
	for len(p) > 0 {
		r, size := utf8.DecodeLastRune(p)
		if r != utf8.RuneError || size != 1 {
			break
		}
		p = p[:len(p)-1]
	}
	return p
}

func trimLeadingIncompleteUTF8(p []byte) []byte {
	for len(p) > 0 && !utf8.RuneStart(p[0]) {
		p = p[1:]
	}
	return p
}
