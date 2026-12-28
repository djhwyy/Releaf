// Package task 定义独立审查的配置、判定与任务状态。
package task

import "errors"

const (
	Active   = "active"
	Repair   = "needs_repair"
	Complete = "complete"
	Blocked  = "blocked"
)

type Policy struct {
	Review string `toml:"review"`
}

func (p Policy) Validate() error {
	if p.Review != "independent" {
		return errors.New(`启用 [task] 时需设置 review = "independent"；无需审查请省略整个表`)
	}
	return nil
}

type Check struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}
