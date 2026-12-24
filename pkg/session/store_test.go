package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStore(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}
	if err := st.AppendEvent("s1", map[string]any{"type": "turn_start", "turn": 1}); err != nil {
		t.Fatalf("AppendEvent error: %v", err)
	}
	if err := st.AppendEvent("s1", map[string]any{"type": "done"}); err != nil {
		t.Fatalf("AppendEvent error: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "s1.jsonl"))
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "turn_start") {
		t.Fatalf("unexpected events: %q", string(data))
	}

	if _, ok, err := st.LoadState("s1"); err != nil || ok {
		t.Fatalf("state should not exist yet: ok=%v err=%v", ok, err)
	}
	if err := st.SaveState("s1", []byte(`{"messages":[]}`)); err != nil {
		t.Fatalf("SaveState error: %v", err)
	}
	state, ok, err := st.LoadState("s1")
	if err != nil || !ok || string(state) != `{"messages":[]}` {
		t.Fatalf("LoadState = %q ok=%v err=%v", string(state), ok, err)
	}

	if err := st.AppendEvent("../evil", map[string]any{}); err == nil {
		t.Fatal("非法 session id 应报错")
	}
	if err := st.SaveState("a/b", []byte("x")); err == nil {
		t.Fatal("非法 session id 应报错")
	}
}
