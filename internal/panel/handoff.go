package panel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
)

// The panel's half of the handoff (docs/HANDOFF.md §4–§5).
//
// Switching assistants is manual — only the owner knows when an editor agent
// has run out of quota — so what the panel provides is the two things that make
// the switch cheap: the prompt to paste into a new session, and the rule that
// tells the other assistant to read and write the note.

// handoffRulesMarker identifies the section this panel installs, so installing
// twice does not append it twice.
const handoffRulesMarker = "<!-- cyrene-bridge:handoff-rules -->"

// handoffRulesFile is where the rule goes. It is a fixed name in the workspace
// root: the whole point is that every assistant finds it without being told
// where to look, and a path the caller supplies would not have that property.
const handoffRulesFile = "AGENTS.md"

// maxRulesFileBytes bounds the existing file this panel will append to. A
// larger file is left alone and the owner is told to add the section by hand,
// because reading and rewriting a multi-megabyte rules file to append six
// lines is not a trade worth making.
const maxRulesFileBytes = 1 << 20 // 1 MiB

// handoffRules is the section appended to a project's AGENTS.md. It is the
// text from docs/HANDOFF.md §4, with the marker on the line above so a second
// install can recognise its own work.
const handoffRules = handoffRulesMarker + `
## 跨工具交接（Antigravity ↔ Gemini 网页端）

本项目可能在两个助手之间切换：Antigravity（额度用尽时）与 Gemini 网页端（经 Cyrene Bridge 的 MCP 工具访问本机）。

- 交接文件是 ` + "`.agents/handoff.md`" + `，格式见该文件现有小节。
- **收尾时更新**：完成一个任务阶段、遇到额度/时间限制、或用户表示要切换时，调用 ` + "`write_handoff`" + `（或直接编辑该文件）更新 Goal / Done / Next / Blockers / Verify / Files / Updated。
- **开工时先读**：用户说"继续"、"接着上次"、"恢复"时，先调用 ` + "`workspace_status`" + ` 和 ` + "`read_handoff`" + `，再决定下一步；不要凭记忆或猜测。
- 交接内容写给"没有上下文的另一个助手"：写清目标、已做、下一步、卡点、验证命令、相关文件。不要写对话过程。
- 保持简短（≤ 150 行）。交接文件不是日志。
`

// maxAppNameBytes bounds the application name in the prompt.
const maxAppNameBytes = 40

// continuationPrompt builds the text the owner pastes into a new session.
//
// It is a pure function so the exact text is testable, and so the two inputs
// can be bounded here rather than at the call site.
//
// The application name comes from the client's own registration, so it is
// reduced to one short line: a newline in it would let a name append
// instructions of its own to a prompt the owner pastes without reading.
func continuationPrompt(appName, workspaceID string) string {
	name := oneLine(appName, maxAppNameBytes)
	if name == "" {
		// Without a name the prompt still works: the owner can type the
		// mention themselves, and an "@" with nothing after it would not.
		name = "Cyrene Bridge"
	}
	project := oneLine(workspaceID, maxFilterValue)
	if project == "" {
		project = "这个项目"
	}
	return "@" + name + `
请接着做 ` + project + ` 上次没做完的任务。

先调用 workspace_status 和 read_handoff 了解当前状态与交接说明，再决定下一步。
写操作、删除与命令执行会在本机面板里逐次审批。
如果交接说明里写了验证命令，先跑一遍确认当前状态，再动手改东西。`
}

// oneLine keeps only the first line of s, cut to at most n bytes.
//
// It truncates at the line break rather than flattening it to a space. A name
// is one line by definition, so anything after a newline is not part of the
// name — and this text is pasted into a new session as its instruction, so
// keeping a second line would let a registered client name or a workspace id
// append instructions of its own. Flattening to a space kept the injected
// text; only the length cut happened to hide it.
func oneLine(s string, n int) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	var b strings.Builder
	for _, r := range s {
		if r == '\t' || r < 0x20 || r == 0x7f {
			// Control characters are dropped; a tab would still be a word
			// separator to a reader, which is harmless, but there is no
			// reason for one in a name.
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len(out) > n {
		out = strings.TrimSpace(out[:n])
	}
	return out
}

// handleHandoffPrompt returns the continuation prompt for one workspace.
//
// The panel shows the text before the owner copies it, so the owner reads what
// they are about to paste rather than trusting a button.
func (p *Server) handleHandoffPrompt(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	wsID := strings.TrimSpace(q.Get("workspace_id"))
	if wsID == "" {
		fail(w, http.StatusBadRequest, "bad_request", "workspace_id is required")
		return
	}
	if len(wsID) > maxFilterValue {
		fail(w, http.StatusBadRequest, "bad_request", "workspace_id is too long")
		return
	}
	if _, err := p.store.GetWorkspace(r.Context(), wsID); err != nil {
		// An unknown workspace is a client error, and saying so reveals nothing:
		// the panel's own list is where workspace names come from.
		fail(w, http.StatusNotFound, "unknown_workspace", "no such workspace")
		return
	}

	appName := p.appNameFor(r.Context(), strings.TrimSpace(q.Get("connection_id")))
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"workspace_id": wsID,
		"app_name":     oneLine(appName, maxAppNameBytes),
		"prompt":       continuationPrompt(appName, wsID),
	})
}

// appNameFor returns the name the client registered under, or an empty string.
//
// A connection the caller names but does not own is not an error: the prompt is
// useful without the mention, and the panel would otherwise have to decide
// whether to reveal that a connection id exists.
func (p *Server) appNameFor(ctx context.Context, connectionID string) string {
	if connectionID == "" {
		return ""
	}
	conns, err := p.store.ListConnections(ctx)
	if err != nil {
		return ""
	}
	for _, c := range conns {
		if c.ID != connectionID {
			continue
		}
		client, err := p.store.GetClient(ctx, c.ClientID)
		if err != nil || client == nil {
			return ""
		}
		return client.RegisteredName
	}
	return ""
}

// handleInstallHandoffRules appends the handoff rule to a workspace's AGENTS.md.
//
// It appends and never replaces: the file belongs to the project, and a panel
// that rewrote it would destroy whatever else the project keeps there. A file
// that already carries the marker is left alone, so running it twice is not a
// second copy.
func (p *Server) handleInstallHandoffRules(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceID string `json:"workspace_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	wsID := strings.TrimSpace(body.WorkspaceID)
	if wsID == "" || len(wsID) > maxFilterValue {
		fail(w, http.StatusBadRequest, "bad_request", "workspace_id is required")
		return
	}
	ws, err := p.store.GetWorkspace(r.Context(), wsID)
	if err != nil {
		fail(w, http.StatusNotFound, "unknown_workspace", "no such workspace")
		return
	}

	dest, err := p.resolveRulesPath(ws.Path)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_path", err.Error())
		return
	}

	existing, exists, err := readRulesFile(dest)
	if err != nil {
		fail(w, http.StatusBadRequest, "unreadable", err.Error())
		return
	}
	if exists && strings.Contains(existing, handoffRulesMarker) {
		util.WriteJSON(w, http.StatusOK, map[string]any{
			"workspace_id": wsID, "path": handoffRulesFile,
			"added": false, "reason": "already_present",
		})
		return
	}

	content := handoffRules
	if exists {
		// A file that does not end in a newline would otherwise get the marker
		// on the same line as its last word, which is not a comment any more.
		content = existing
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		content += "\n" + handoffRules
	}
	if err := writeRulesFile(dest, content); err != nil {
		fail(w, http.StatusInternalServerError, "unwritable", err.Error())
		return
	}
	p.events.Publish("workspace", map[string]string{"id": wsID, "path": ws.Path})
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"workspace_id": wsID, "path": handoffRulesFile,
		"added": true, "created": !exists,
	})
}

// resolveRulesPath returns the absolute path of a workspace's AGENTS.md,
// proven to be inside that workspace.
//
// An existing file goes through the guard, which follows symbolic links and
// junctions: a link named AGENTS.md pointing outside the workspace would
// otherwise turn this endpoint into a way to append to any file the bridge's
// user can write. A file that does not exist yet has nothing to resolve, so
// the resolved root is joined with the fixed name.
func (p *Server) resolveRulesPath(wsPath string) (string, error) {
	g, err := workspace.New(wsPath, p.cfg.DataDir)
	if err != nil {
		return "", fmt.Errorf("the workspace is not usable: %w", err)
	}
	abs, err := g.Resolve(handoffRulesFile)
	if err != nil {
		if !errors.Is(err, workspace.ErrNotFound) {
			return "", err
		}
		abs = filepath.Join(g.Root(), handoffRulesFile)
		if err := g.IsProtected(abs); err != nil {
			return "", err
		}
	}
	return abs, nil
}

// readRulesFile loads an existing rules file, refusing one too large to
// rewrite safely.
func readRulesFile(path string) (content string, exists bool, err error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("the rules file could not be read: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", false, errors.New("the rules file is not a regular file")
	}
	if info.Size() > maxRulesFileBytes {
		return "", false, fmt.Errorf("the rules file is %d bytes; add the section by hand rather than "+
			"having the panel rewrite a file this large", info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("the rules file could not be read: %w", err)
	}
	return string(data), true, nil
}

// writeRulesFile writes the file whole.
//
// Unlike the tool layer's write path it does not go through a temporary file
// and a rename: this endpoint runs in the panel, where the file is the owner's
// own and a partially written rules file is recoverable from version control.
func writeRulesFile(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf("the rules file could not be written: %w", err)
	}
	return nil
}
