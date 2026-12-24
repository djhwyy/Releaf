//go:build !unix

package builtin

import "os/exec"

// 非 Unix 平台保留 CommandContext 的直接进程取消，管道等待仍有上限。
func configureShellCancel(cmd *exec.Cmd) {}
