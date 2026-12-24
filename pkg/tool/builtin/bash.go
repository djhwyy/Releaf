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

	"github.com/djhwyy/Releaf/pkg/tool"
)

const (
	defaultBashTimeout = 30
	maxBashTimeout     = 600
	maxBashOutput      = 32 << 10
)

type bashArgs struct {
	Command        string `json:"command"`
	TimeoutSeconds *int   `json:"timeout_seconds"`
}

func newBashTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "bash",
		Description: fmt.Sprintf("在工作目录下执行 shell 命令（sh -c）。返回 stdout、stderr 与退出码；单次输出上限 %d 字节，默认超时 %d 秒（最大 %d 秒）。", maxBashOutput, defaultBashTimeout, maxBashTimeout),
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
		stdout := &limitedBuffer{limit: maxBashOutput}
		stderr := &limitedBuffer{limit: maxBashOutput}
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
		appendSection(&b, "stdout", stdout.String(), stdout.truncated)
		appendSection(&b, "stderr", stderr.String(), stderr.truncated)
		if b.Len() == 0 {
			fmt.Fprintf(&b, "命令执行完成，无输出\n")
		}
		fmt.Fprintf(&b, "[exit_code] %d", exitCode)

		res := tool.Result{Content: b.String(), IsError: exitCode != 0 || timedOut}
		return res, nil
	})
}

func appendSection(b *strings.Builder, name, content string, truncated bool) {
	if content == "" && !truncated {
		return
	}
	fmt.Fprintf(b, "[%s]\n", name)
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}
	if truncated {
		fmt.Fprintf(b, "（%s 输出过多，已截断到 %d 字节）\n", name, maxBashOutput)
	}
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() >= b.limit {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	remain := b.limit - b.buf.Len()
	if len(p) > remain {
		b.buf.Write(p[:remain])
		b.truncated = true
	} else {
		b.buf.Write(p)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }
