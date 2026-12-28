package main

import (
	"path/filepath"
	"strings"

	"github.com/djhwyy/Releaf/pkg/config"
)

// Explicit [memory] is authoritative, including an empty section. Legacy
// settings are derived from configuration, never from server availability.
func resolveMemory(explicit *config.MemoryConfig, servers []mcpServerEntry) config.MemoryConfig {
	if explicit != nil {
		return *explicit
	}
	for _, s := range servers {
		if s.config.Name != "memory" {
			continue
		}
		for _, env := range s.config.Env {
			if path, ok := strings.CutPrefix(env, "MEMORY_FILE_PATH="); ok && filepath.IsAbs(path) {
				return config.MemoryConfig{PreferencesFile: path + ".preferences.json", Facts: &config.FactConfig{Backend: "official_mcp", Server: "memory"}}
			}
		}
	}
	return config.MemoryConfig{}
}
