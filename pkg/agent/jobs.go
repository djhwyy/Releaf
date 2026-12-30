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
	ID           string       `json:"job_id"`
	Tool         string       `json:"tool"`
	CallID       string       `json:"call_id"`
	Status       string       `json:"status"`
	Started      time.Time    `json:"started"`
	Updated      time.Time    `json:"updated"`
	LastActivity string       `json:"last_activity,omitempty"`
	Handled      bool         `json:"handled,omitempty"`
	Result       *tool.Result `json:"result,omitempty"`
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
type progressFunc func(activity string) string

// ReportJobProgress associates observable worker events with their job.
func ReportJobProgress(ctx context.Context) string {
	return ReportJobActivity(ctx, "")
}

// ReportJobActivity updates the job's last observable timestamp and short progress summary.
func ReportJobActivity(ctx context.Context, activity string) string {
	if f, ok := ctx.Value(progressKey{}).(progressFunc); ok {
		return f(activity)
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
	ctx = context.WithValue(ctx, progressKey{}, progressFunc(func(activity string) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		j.Updated = time.Now()
		if activity != "" {
			j.LastActivity = activity
		}
		return j.ID
	}))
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
		act := ""
		if r.LastActivity != "" {
			act = "，最近：" + r.LastActivity
		}
		fmt.Fprintf(&b, "\n%s call_id=%s %s 已历时 %s，距最后事件 %s%s", r.ID, r.CallID, r.Status, time.Since(r.Started).Round(time.Second), time.Since(r.Updated).Round(time.Second), act)
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n[后台任务] 受理回执不是最终结果。可继续独立工作；空闲时 job_wait，完成后 job_result，不再需要则 job_cancel。无新事件不证明卡死；不要盲目重试有副作用的任务。" + b.String()
}

const (
	defaultJobWaitSeconds = 120
	maxJobWaitSeconds     = 1800
)

func jobSpecs() []llm.ToolSpec {
	var out []llm.ToolSpec
	out = append(out,
		llm.ToolSpec{
			Name:        "job_wait",
			Description: fmt.Sprintf("等待一个或多个后台任务完成（任一完成即立刻返回），不取回正文。默认等待 %d 秒，最长 %d 秒；若仍在运行会附带子任务最近进度。", defaultJobWaitSeconds, maxJobWaitSeconds),
			Parameters: tool.ObjectSchema(map[string]any{
				"job_id":          tool.StringProp("单个后台任务的 job_id（与 job_ids 二选一）"),
				"job_ids":         tool.ArrayProp("同时等待多个 job_id，任一完成即返回", "string"),
				"timeout_seconds": tool.IntProp(fmt.Sprintf("1–%d 秒，默认 %d 秒", maxJobWaitSeconds, defaultJobWaitSeconds)),
			}),
		},
		llm.ToolSpec{
			Name:        "job_result",
			Description: "按 ID 读取最终结果；运行中只返回状态，可重复取回。",
			Parameters:  tool.ObjectSchema(map[string]any{"job_id": tool.StringProp("受理回执中的 job_id")}, "job_id"),
		},
		llm.ToolSpec{
			Name:        "job_cancel",
			Description: "放弃此任务的结果，并请求取消仍在运行的任务。不能撤销已发生的操作。",
			Parameters:  tool.ObjectSchema(map[string]any{"job_id": tool.StringProp("受理回执中的 job_id")}, "job_id"),
		},
	)
	return out
}

func (s *jobSet) control(ctx context.Context, name string, raw string) tool.Result {
	var a struct {
		ID      string   `json:"job_id"`
		IDs     []string `json:"job_ids"`
		Timeout *int     `json:"timeout_seconds"`
	}
	if json.Unmarshal([]byte(raw), &a) != nil {
		return tool.ErrorResult("无效任务参数")
	}
	if name == "job_wait" {
		targetIDs := a.IDs
		if len(targetIDs) == 0 && strings.TrimSpace(a.ID) != "" {
			targetIDs = []string{a.ID}
		}
		if len(targetIDs) == 0 {
			return tool.ErrorResult("job_wait 需要提供 job_id 或 job_ids")
		}
		sec := defaultJobWaitSeconds
		if a.Timeout != nil {
			sec = *a.Timeout
		}
		if sec < 1 || sec > maxJobWaitSeconds {
			return tool.ErrorResult(fmt.Sprintf("timeout_seconds 必须在 1–%d 之间", maxJobWaitSeconds))
		}
		s.mu.Lock()
		targets := make([]*job, 0, len(targetIDs))
		seen := map[string]bool{}
		for _, id := range targetIDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			j := s.byID[id]
			if j == nil {
				s.mu.Unlock()
				return tool.ErrorResult("未知 job_id: " + id)
			}
			targets = append(targets, j)
		}
		s.mu.Unlock()

		if err := waitAnyJob(ctx, targets, time.Duration(sec)*time.Second); err != nil {
			return tool.ErrorResult(err.Error())
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(targets) == 1 && len(a.IDs) == 0 {
			b, _ := json.Marshal(jobStatusPayload(targets[0]))
			return tool.TextResult(string(b))
		}
		items := make([]map[string]any, 0, len(targets))
		for _, j := range targets {
			items = append(items, jobStatusPayload(j))
		}
		b, _ := json.Marshal(map[string]any{"jobs": items})
		return tool.TextResult(string(b))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.byID[a.ID]
	if j == nil {
		return tool.ErrorResult("未知 job_id")
	}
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
	b, _ := json.Marshal(jobStatusPayload(j))
	return tool.TextResult(string(b))
}

func jobStatusPayload(j *job) map[string]any {
	m := map[string]any{
		"job_id": j.ID,
		"status": j.Status,
	}
	if j.Status == "running" || j.Status == "cancelling" {
		m["elapsed_sec"] = int(time.Since(j.Started).Seconds())
		m["idle_sec"] = int(time.Since(j.Updated).Seconds())
		if j.LastActivity != "" {
			m["last_activity"] = j.LastActivity
		}
	}
	return m
}

func waitAnyJob(ctx context.Context, targets []*job, timeout time.Duration) error {
	if len(targets) == 1 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-targets[0].done:
			return nil
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	anyDone := make(chan struct{}, 1)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, j := range targets {
		ch := j.done
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ch:
				select {
				case anyDone <- struct{}{}:
				default:
				}
			case <-stop:
			}
		}()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var err error
	select {
	case <-anyDone:
	case <-timer.C:
	case <-ctx.Done():
		err = ctx.Err()
	}
	close(stop)
	wg.Wait()
	return err
}
