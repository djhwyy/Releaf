package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

type jobRecord struct {
	ID      string       `json:"job_id"`
	Tool    string       `json:"tool"`
	CallID  string       `json:"call_id"`
	Status  string       `json:"status"`
	Started time.Time    `json:"started"`
	Updated time.Time    `json:"updated"`
	Handled bool         `json:"handled,omitempty"`
	Result  *tool.Result `json:"result,omitempty"`
}
type job struct {
	jobRecord
	done   chan struct{}
	cancel context.CancelFunc
}
type jobSet struct {
	mu   sync.Mutex
	byID map[string]*job
}
type progressKey struct{}
type progressFunc func() string

// ReportJobProgress associates observable worker events with their job.
func ReportJobProgress(ctx context.Context) string {
	if f, ok := ctx.Value(progressKey{}).(progressFunc); ok {
		return f()
	}
	return ""
}

func (s *jobSet) start(ctx context.Context, name, call string, work tool.Work) tool.Result {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, contextManagerKey{}, (*contextmgr.Manager)(nil)))
	now := time.Now()
	j := &job{jobRecord: jobRecord{ID: "j-" + rand.Text(), Tool: name, CallID: call, Status: "running", Started: now, Updated: now}, done: make(chan struct{}), cancel: cancel}
	s.mu.Lock()
	if s.byID == nil {
		s.byID = make(map[string]*job)
	}
	s.byID[j.ID] = j
	s.mu.Unlock()
	ctx = context.WithValue(ctx, progressKey{}, progressFunc(func() string { s.mu.Lock(); defer s.mu.Unlock(); j.Updated = time.Now(); return j.ID }))
	go func() {
		var res tool.Result
		defer func() {
			if recover() != nil {
				res = tool.ErrorResult("后台工具异常退出")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			switch {
			case ctx.Err() != nil:
				j.Status = "cancelled"
				res = tool.ErrorResult("后台调用已中止，外部副作用需核实")
			case res.IsError:
				j.Status = "failed"
			default:
				j.Status = "succeeded"
			}
			j.Result = &res
			j.Updated = time.Now()
			cancel()
			close(j.done)
		}()
		var err error
		res, err = work(ctx)
		if err != nil {
			res = tool.ErrorResult(err.Error())
		}
	}()
	return tool.TextResult(fmt.Sprintf(`{"job_id":%q,"status":"accepted"}`, j.ID))
}

func (s *jobSet) any() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.byID) > 0 }

func (s *jobSet) snapshot() []jobRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []jobRecord
	for _, j := range s.byID {
		out = append(out, j.jobRecord)
	}
	slices.SortFunc(out, func(a, b jobRecord) int { return strings.Compare(a.ID, b.ID) })
	return out
}
func (s *jobSet) restore(records []jobRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID = make(map[string]*job, len(records))
	for _, r := range records {
		if r.Status == "running" || r.Status == "cancelling" {
			r.Status = "interrupted"
			r.Result = nil
		}
		j := &job{jobRecord: r, done: make(chan struct{})}
		close(j.done)
		s.byID[j.ID] = j
	}
}
func (s *jobSet) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.byID {
		if j.Status == "running" || j.Status == "cancelling" {
			j.Status = "cancelling"
			j.cancel()
		}
	}
}
func (s *jobSet) notice() string {
	var b strings.Builder
	for _, r := range s.snapshot() {
		if r.Handled {
			continue
		}
		fmt.Fprintf(&b, "\n%s call_id=%s %s 已历时 %s，距最后事件 %s", r.ID, r.CallID, r.Status, time.Since(r.Started).Round(time.Second), time.Since(r.Updated).Round(time.Second))
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n[后台任务] 受理回执不是最终结果。可继续独立工作；空闲时 job_wait，完成后 job_result，不再需要则 job_cancel。无新事件不证明卡死；不要盲目重试有副作用的任务。" + b.String()
}
func jobSpecs() []llm.ToolSpec {
	var out []llm.ToolSpec
	for _, v := range []struct{ name, desc string }{
		{"job_wait", "有界等待状态变化，不取回正文。默认 10 秒，最长 60 秒。"},
		{"job_result", "按 ID 读取最终结果；运行中只返回状态，可重复取回。"},
		{"job_cancel", "放弃此任务的结果，并请求取消仍在运行的任务。不能撤销已发生的操作。"},
	} {
		fields := map[string]any{"job_id": tool.StringProp("受理回执中的 job_id")}
		if v.name == "job_wait" {
			fields["timeout_seconds"] = tool.IntProp("1–60 秒")
		}
		out = append(out, llm.ToolSpec{Name: v.name, Description: v.desc, Parameters: tool.ObjectSchema(fields, "job_id")})
	}
	return out
}
func (s *jobSet) control(ctx context.Context, name string, raw string) tool.Result {
	var a struct {
		ID      string `json:"job_id"`
		Timeout *int   `json:"timeout_seconds"`
	}
	if json.Unmarshal([]byte(raw), &a) != nil {
		return tool.ErrorResult("无效任务参数")
	}
	s.mu.Lock()
	j := s.byID[a.ID]
	if j == nil {
		s.mu.Unlock()
		return tool.ErrorResult("未知 job_id")
	}
	done := j.done
	s.mu.Unlock()
	if name == "job_wait" {
		sec := 10
		if a.Timeout != nil {
			sec = *a.Timeout
		}
		if sec < 1 || sec > 60 {
			return tool.ErrorResult("timeout_seconds 必须在 1–60 之间")
		}
		timer := time.NewTimer(time.Duration(sec) * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		case <-ctx.Done():
			return tool.ErrorResult(ctx.Err().Error())
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch name {
	case "job_cancel":
		j.Handled = true
		if j.Status == "running" {
			j.Status = "cancelling"
			j.cancel()
		}
	case "job_result":
		if j.Result != nil {
			j.Handled = true
			return *j.Result
		}
		if j.Status == "interrupted" {
			j.Handled = true
			return tool.ErrorResult("进程已中断，执行结果未知；重试前请核实外部状态")
		}
	}
	return tool.TextResult(fmt.Sprintf(`{"job_id":%q,"status":%q}`, j.ID, j.Status))
}
