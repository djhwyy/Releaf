package main

import (
	"github.com/djhwyy/Releaf/pkg/config"
	"github.com/djhwyy/Releaf/pkg/tool/mcp"
	"testing"
)

func TestIndependentMemoryConfig(t *testing.T) {
	entries := []mcpServerEntry{{config: mcp.ServerConfig{Name: "memory", Env: []string{"MEMORY_FILE_PATH=/data/old.jsonl"}}}}
	legacy := resolveMemory(nil, entries)
	if legacy.PreferencesFile != "/data/old.jsonl.preferences.json" || legacy.Facts == nil || legacy.Facts.Server != "memory" {
		t.Fatal(legacy)
	}
	for _, cfg := range []config.MemoryConfig{{}, {PreferencesFile: "/data/prefs"}, {Facts: &config.FactConfig{Backend: "official_mcp", Server: "custom"}}} {
		if got := resolveMemory(&cfg, entries); got != cfg {
			t.Fatalf("explicit settings overwritten: %+v", got)
		}
	}
}
