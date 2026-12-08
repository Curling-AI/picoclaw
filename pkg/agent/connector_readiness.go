package agent

import (
	"slices"
	"time"

	"github.com/sipeed/picoclaw/pkg/tools"
)

// ConnectorRetryAt reports whether the connector's tools/list was turned away
// by the transport (the upstream quota) and when it is tried next: the end of
// its hold or the retry loop's next round. False means there is no quota to
// wait out: connected, never tried, failing some other way, or still turned
// away after the fast rounds (about ten minutes past the hold) (MST-683).
func (al *AgentLoop) ConnectorRetryAt(name string) (time.Time, bool) {
	manager := al.mcp.getManager()
	if manager == nil {
		return time.Time{}, false
	}
	return manager.ToolsListRetryAt(name, time.Now())
}

// ConnectorReady reports a completed MCP handshake with tools registered in
// the current default agent. Callers serialize this check with config reloads.
func (al *AgentLoop) ConnectorReady(name string) bool {
	cfg := al.GetConfig()
	if cfg == nil || !cfg.Tools.MCP.Enabled || !cfg.Tools.MCP.Servers[name].Enabled {
		return false
	}
	manager := al.mcp.getManager()
	if manager == nil {
		return false
	}
	conn, ok := manager.GetServer(name)
	if !ok || len(conn.Tools) == 0 {
		return false
	}
	registry := al.GetRegistry()
	if registry == nil {
		return false
	}
	a := registry.GetDefaultAgent()
	if a == nil || !a.AllowsMCPServer(name) {
		return false
	}
	for _, tool := range conn.Tools {
		if slices.Contains(a.Tools.List(), tools.NewMCPTool(manager, name, tool).Name()) {
			return true
		}
	}
	return false
}
