//go:build unix

package builtin

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestShellCancellationStopsPipeline(t *testing.T) {
	for _, parentCancel := range []bool{false, true} {
		t.Run(map[bool]string{false: "timeout", true: "cancel"}[parentCancel], func(t *testing.T) {
			reg, dir := newTestRegistry(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// 记录管道内真正持有 fd 的进程，而不是外层 shell。
			timeout := 1
			if parentCancel {
				timeout = 30
			}
			raw, _ := json.Marshal(bashArgs{Command: `sh -c 'echo $$ > child; exec sleep 10' | cat; :`, TimeoutSeconds: &timeout})
			done := make(chan tool.Result, 1)
			go func() { done <- reg.Execute(ctx, "bash", raw) }()
			var pid int
			for until := time.Now().Add(3 * time.Second); time.Now().Before(until) && pid == 0; {
				data, _ := os.ReadFile(filepath.Join(dir, "child"))
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				if pid == 0 {
					time.Sleep(10 * time.Millisecond)
				}
			}
			if pid <= 0 {
				t.Fatal("管道未启动")
			}
			if parentCancel {
				cancel()
			}
			select {
			case r := <-done:
				if !r.IsError || (!parentCancel && !strings.Contains(r.Content, "[timeout]")) {
					t.Fatalf("意外结果：%+v", r)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("管道阻塞工具返回")
			}
			// 不依赖 init 回收僵尸进程的速度：通过信号 0 或 ps 确认不再运行。
			if err := syscall.Kill(pid, 0); err == nil {
				out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
				state := strings.TrimSpace(string(out))
				if state != "" && !strings.HasPrefix(state, "Z") {
					t.Fatalf("管道进程仍在运行：%s", state)
				}
			}
			if r := call(t, reg, "bash", map[string]any{"command": "echo next"}); r.IsError || !strings.Contains(r.Content, "next") {
				t.Fatal(r)
			}
		})
	}
}

func TestShellClosesInheritedPipesAfterExit(t *testing.T) {
	reg, _ := newTestRegistry(t)
	start := time.Now()
	r := call(t, reg, "bash", map[string]any{"command": "echo partial; sleep 6 & exit 0"})
	if !r.IsError || !strings.Contains(r.Content, "管道") || !strings.Contains(r.Content, "partial") || time.Since(start) > 4*time.Second {
		t.Fatalf("未及时返回部分输出：%+v", r)
	}
}
