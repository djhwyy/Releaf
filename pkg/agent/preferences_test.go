package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/preference"
)

func TestPreferenceOverlayRefreshAndSnapshot(t *testing.T) {
	store := &preference.Store{Path: filepath.Join(t.TempDir(), "prefs")}
	const rule = "今后周报标题写 QX99"
	_, err := store.Change(context.Background(), "remember_preference", rule, json.RawMessage(`{"quote":"今后周报标题写 QX99","scope":"global","key":"weekly"}`))
	if err != nil {
		t.Fatal(err)
	}
	step := 0
	client := newFakeClient(func(_ context.Context, r *llm.ChatRequest) (*llm.ChatResponse, error) {
		step++
		card := false
		for _, m := range r.Messages {
			if strings.Contains(m.Content, "QX99") {
				if m.Role != llm.RoleUser {
					t.Fatal("unexpected privilege", m.Role)
				}
				card = true
			}
		}
		if card != (step == 1) {
			t.Fatalf("step %d stale or absent card", step)
		}
		if step == 1 {
			return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "f", Type: "function", Function: llm.FunctionCall{Name: "forget_preference", Arguments: `{"quote":"忘记周报标题偏好","scope":"global","key":"weekly"}`}}}}}, nil
		}
		return &llm.ChatResponse{Message: submit("已删除")}, nil
	})
	ag := New(client, nil, nil, Options{Preferences: store})
	if _, err := ag.Run(context.Background(), "忘记周报标题偏好"); err != nil {
		t.Fatal(err)
	}
	b, err := ag.Snapshot()
	if err != nil || strings.Contains(string(b), "QX99") {
		t.Fatal("preference overlay leaked into persisted conversation", err)
	}
}
