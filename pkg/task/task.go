// Package task 用本地可观察的验收条件判定交付状态。
package task

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	Active   = "active"
	Repair   = "needs_repair"
	Complete = "complete"
	Blocked  = "blocked"
)

type Policy struct {
	Review         string   `toml:"review"`
	Command        []string `toml:"command"`
	TimeoutSeconds int      `toml:"timeout_seconds"`
}

func (p Policy) Validate() error {
	if p.Review != "" && p.Review != "independent" {
		return errors.New(`task.review 只支持 "independent"`)
	}
	if p.Review == "" && len(p.Command) == 0 {
		return errors.New("task 需要 review 或 command")
	}
	if len(p.Command) > 0 && strings.TrimSpace(p.Command[0]) == "" {
		return errors.New("task.command 的程序名为空")
	}
	if p.TimeoutSeconds < 0 || p.TimeoutSeconds > 600 {
		return errors.New("task.timeout_seconds 必须在 0 到 600 之间")
	}
	return nil
}

type Check struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// 只保留少量诊断文本，但一直消费 stdout/stderr，避免大输出阻塞进程。
type diagnostic struct{ data []byte }

func (d *diagnostic) Write(b []byte) (int, error) {
	n := min(len(b), 2048-len(d.data))
	d.data = append(d.data, b[:n]...)
	return len(b), nil
}

func (p Policy) Check(ctx context.Context, dir string) Check {
	res := Check{Status: Complete}
	if err := p.Validate(); err != nil {
		return Check{Status: Blocked, Reason: err.Error()}
	}
	if len(p.Command) == 0 {
		return res
	}
	sec := p.TimeoutSeconds
	if sec == 0 {
		sec = 30
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(sec)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Command[0], p.Command[1:]...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	var out diagnostic
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil {
		return res
	}
	res.Status = Blocked
	if ctx.Err() != nil {
		res.Reason = "验收器中止：" + ctx.Err().Error()
		return res
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		res.Status = Repair
	}
	res.Reason = fmt.Sprintf("验收器：%v；%s", err, strings.TrimSpace(strings.ToValidUTF8(string(out.data), "�")))
	return res
}
