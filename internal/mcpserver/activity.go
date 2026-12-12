package mcpserver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// activityMiddleware broadcasts lightweight SSE "tool_activity" events when
// MCP tools start and finish so the browser extension and floating Gemini-chan
// companion can show live feedback (reading, writing, searching, running, etc.).
func (s *Server) activityMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/call" || s.events == nil || !mcp.HasParams(req) {
				return next(ctx, method, req)
			}
			params, ok := req.GetParams().(*mcp.CallToolParamsRaw)
			if !ok {
				return next(ctx, method, req)
			}
			// Skip high-frequency status polling tools so the UI doesn't flicker.
			if pollTools[params.Name] {
				return next(ctx, method, req)
			}

			name := util.TruncateUTF8(params.Name, 64)
			project, target := extractActivityHint(params.Arguments)
			started := time.Now()

			s.events.Publish("tool_activity", map[string]any{
				"tool":    name,
				"phase":   "start",
				"project": project,
				"target":  target,
			})

			res, err := next(ctx, method, req)

			phase := "done"
			if err != nil {
				phase = "error"
			} else if tr, ok := res.(*mcp.CallToolResult); ok && tr != nil && tr.IsError {
				phase = "error"
			}

			s.events.Publish("tool_activity", map[string]any{
				"tool":        name,
				"phase":       phase,
				"project":     project,
				"target":      target,
				"duration_ms": time.Since(started).Milliseconds(),
			})
			return res, err
		}
	}
}

// extractActivityHint pulls only safe, short display metadata (project name and
// file basename or command preview) from a tool call's raw JSON arguments.
func extractActivityHint(raw json.RawMessage) (project, target string) {
	if len(raw) == 0 {
		return "", ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", ""
	}
	if p, ok := m["project"].(string); ok {
		project = util.TruncateUTF8(strings.TrimSpace(p), 40)
	}
	for _, key := range []string{"path", "command", "task", "pattern", "subcommand"} {
		if v, ok := m[key].(string); ok {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			if key == "path" {
				v = filepath.Base(v)
			}
			target = util.TruncateUTF8(v, 48)
			break
		}
	}
	return project, target
}
