package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSessionProcessLock(t *testing.T) {
	if root := os.Getenv("RELEAF_LOCK_TEST_ROOT"); root != "" {
		cfg := &runtimeConfig{sessionID: os.Getenv("RELEAF_LOCK_TEST_ID"), sessionDir: filepath.Join(root, "sessions"),
			workdir: filepath.Join(root, "work"), skillsDir: filepath.Join(root, "skills"), baseURL: os.Getenv("RELEAF_LOCK_TEST_URL")}
		if err := run(cfg, "probe"); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	first := make(chan struct{})
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if requests.Add(1) == 1 {
			close(first)
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"f","type":"function","function":{"name":"finish","arguments":"{\"answer\":\"ok\"}"}}]}}]}`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	process := func(id string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSessionProcessLock$")
		cmd.Env = append(os.Environ(), "RELEAF_LOCK_TEST_ROOT="+root, "RELEAF_LOCK_TEST_URL="+srv.URL, "RELEAF_LOCK_TEST_ID="+id)
		return cmd
	}
	holder := process("shared")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if holder.ProcessState == nil {
			_ = holder.Process.Kill()
			_ = holder.Wait()
		}
	}()
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal("first process never reached model")
	}
	logFile := filepath.Join(root, "sessions", "shared.jsonl")
	before, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := process("shared").CombinedOutput(); err == nil || !strings.Contains(string(out), "正在使用中") {
		t.Fatalf("competing process: %s (%v)", out, err)
	}
	after, err := os.ReadFile(logFile)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("rejected process changed session events", err)
	}
	if out, err := process("other").CombinedOutput(); err != nil {
		t.Fatalf("independent session: %s (%v)", out, err)
	}
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	if out, err := process("shared").CombinedOutput(); err != nil || !strings.Contains(string(out), "已恢复 shared") {
		t.Fatalf("resume after kill: %s (%v)", out, err)
	}
}
