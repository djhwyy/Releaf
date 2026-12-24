package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/djhwyy/Releaf/pkg/task"
)

var ErrTaskBlocked = errors.New("任务受阻")

type TaskState struct {
	FirstRef  int                 `json:"first_ref,omitempty"`
	Revisions []ChecklistRevision `json:"checklist_revisions,omitempty"`
	Followups []string            `json:"user_updates,omitempty"`
	Objective string              `json:"objective"`
	Turns     int                 `json:"turns"`
	Checks    int                 `json:"checks"`
	task.Check
}

type TaskOptions struct {
	Independent bool
	Criteria    string
	Verify      func(context.Context) task.Check
	Checkpoint  func() error
}

func (a *Agent) taskEvent(turn int) {
	s := *a.state
	a.emit(Event{Type: EventTaskState, Turn: turn, Task: &s})
}

// 保持已有 v2 上下文快照格式，任务状态作为可选附加字段原子保存。
func (a *Agent) Snapshot() ([]byte, error) {
	data, err := a.ctxmgr.Snapshot()
	jobs := a.jobs.snapshot()
	if err != nil || (a.state == nil && len(jobs) == 0) {
		return data, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	if a.state != nil {
		fields["task_state"], err = json.Marshal(a.state)
		if err != nil {
			return nil, err
		}
	}
	if len(jobs) > 0 {
		fields["jobs"], err = json.Marshal(jobs)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(fields)
}
func (a *Agent) Restore(data []byte) error {
	var extra struct {
		Task *TaskState  `json:"task_state"`
		Jobs []jobRecord `json:"jobs"`
	}
	if err := json.Unmarshal(data, &extra); err != nil {
		return err
	}
	if extra.Task != nil && extra.Task.Status != task.Complete && a.opts.Task == nil {
		return errors.New("恢复未完成任务需要启用 [task] 验收条件")
	}
	if err := a.ctxmgr.Restore(data); err != nil {
		return err
	}
	a.state = extra.Task
	a.jobs.restore(extra.Jobs)
	return nil
}
func (a *Agent) checkpoint() error {
	if t := a.opts.Task; t != nil && t.Checkpoint != nil {
		return t.Checkpoint()
	}
	if a.opts.JobCheckpoint != nil && a.jobs.any() {
		return a.opts.JobCheckpoint()
	}
	return nil
}
func (a *Agent) taskPrompt(remaining int) string {
	s := a.state
	return fmt.Sprintf("[运行时任务状态] 初始目标：%q（后续用户纠正仍有效）\n验收条件：%s\n累计第 %d 轮；本次含当前轮剩余：%d。状态：%s；诊断：%q。", s.Objective, a.opts.Task.Criteria, s.Turns, remaining, s.Status, s.Reason)
}
