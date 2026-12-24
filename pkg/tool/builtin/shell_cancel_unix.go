//go:build unix

package builtin

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureShellCancel(cmd *exec.Cmd) {
	// 每次工具调用独占一个进程组，不向 harness 或其他工具发信号。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
