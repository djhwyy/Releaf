package main

import (
	"encoding/json"
	"os"

	"github.com/djhwyy/Releaf/pkg/skill"
)

// Only return display metadata. In particular, MCP args and env may contain credentials.
func printCapabilities(cfg *runtimeConfig) error {
	type skillRow struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	type serverRow struct {
		Name     string `json:"name"`
		Deferred bool   `json:"deferred"`
	}
	out := struct {
		Skills     []skillRow  `json:"skills"`
		MCP        []serverRow `json:"mcp"`
		SkillError bool        `json:"skillError,omitempty"`
		MCPError   bool        `json:"mcpError,omitempty"`
	}{Skills: []skillRow{}, MCP: []serverRow{}}
	set, err := skill.Discover(cfg.skillsDir)
	if err != nil {
		out.SkillError = true
	} else {
		for _, s := range set.List() {
			out.Skills = append(out.Skills, skillRow{s.Name, s.Description})
		}
	}
	servers, err := loadAllMCPServers(cfg)
	if err != nil {
		out.MCPError = true
	} else {
		for _, s := range servers {
			out.MCP = append(out.MCP, serverRow{s.config.Name, s.deferred})
		}
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}
