package panel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/arisvia/cyrene-bridge/internal/store"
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
	// U+0085, U+2028 and U+2029 are line breaks to a renderer and to a model
	// reading the prompt, and none of them is CR or LF.
	if i := strings.IndexAny(s, "\r\n\u0085\u2028\u2029"); i >= 0 {
		s = s[:i]
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t' || r < 0x20 || r == 0x7f:
			// Control characters, including the tab.
		case r == 0x0085 || r == 0x2028 || r == 0x2029:
			// Line separators that are not CR or LF.
		case r >= 0x200B && r <= 0x200F, r == 0xFEFF, r >= 0x202A && r <= 0x202E:
			// Zero-width and bidirectional controls: a name has no use for
			// characters that are not there.
		case r == '@':
			// Dropped so a registered name cannot manufacture a second mention
			// in the prompt the owner pastes.
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > n {
		// On a character boundary: a name cut mid-character is invalid UTF-8,
		// and the panel would render it as a replacement character.
		out = strings.TrimSpace(util.TruncateUTF8(out, n))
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

	connID := strings.TrimSpace(q.Get("connection_id"))
	if len(connID) > maxFilterValue {
		fail(w, http.StatusBadRequest, "bad_request", "connection_id is too long")
		return
	}
	appName := p.appNameFor(r.Context(), connID)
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
	// This is the panel's only endpoint that writes a file in a workspace, so
	// it leaves the same record every other change does. Without it the log
	// cannot answer "what changed this project's rules file".
	_ = p.store.Audit(r.Context(), store.AuditEntry{
		WorkspaceID: wsID,
		Tool:        "panel.handoff.rules",
		ArgsSummary: "path=" + handoffRulesFile,
		Outcome:     "executed",
	})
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
// user can write.
//
// The "does not exist" branch needs the same care, because the guard reports a
// **dangling** link as not found: resolving the path fails, and the fallback
// then joins the root with the fixed name — which is the link itself, not
// whatever it points at. A write through that path follows the link and creates
// the target, outside the workspace. So the fallback looks at the link with
// Lstat and refuses any symbolic link, dangling or not.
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
		// Lstat, not Stat: Stat follows the link and reports the target, which
		// for a dangling one is "does not exist" — exactly the case that has to
		// be refused rather than written through.
		if info, lerr := os.Lstat(abs); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("AGENTS.md is a symbolic link, so writing it could leave the workspace")
		}
		if err := g.IsProtected(abs); err != nil {
			return "", err
		}
	}
	return abs, nil
}

// readRulesFile loads an existing rules file, refusing one too large to
// rewrite safely.
//
// Existence is decided with Lstat, so a dangling link is reported as a link
// rather than as an absent file the caller may create.
//
// rulesStatHook is the stat the size check uses. It exists so a test can put a
// concurrent writer between the ceiling check and the read — the window the
// limit on the open handle exists to cover. Production never replaces it.
var rulesStatHook = os.Lstat

func readRulesFile(path string) (content string, exists bool, err error) {
	info, err := rulesStatHook(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("the rules file could not be read: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", false, errors.New("AGENTS.md is a symbolic link; add the section by hand")
	}
	if !info.Mode().IsRegular() {
		return "", false, errors.New("the rules file is not a regular file")
	}
	if info.Size() > maxRulesFileBytes {
		return "", false, fmt.Errorf("the rules file is %d bytes; add the section by hand rather than "+
			"having the panel rewrite a file this large", info.Size())
	}
	// The size is re-checked on the open handle, so a file that grew between
	// the Lstat and the read cannot pull more than the ceiling into memory.
	f, err := os.Open(path)
	if err != nil {
		return "", false, fmt.Errorf("the rules file could not be read: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRulesFileBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("the rules file could not be read: %w", err)
	}
	if len(data) > maxRulesFileBytes {
		return "", false, fmt.Errorf("the rules file grew past %d bytes while it was being read; "+
			"add the section by hand", maxRulesFileBytes)
	}
	return string(data), true, nil
}

// writeRulesFile writes the file whole, through a temporary file and a rename.
//
// A direct os.WriteFile truncates before it writes, so a failure partway — a
// full disk, a partial write — leaves the project's existing AGENTS.md empty
// while the endpoint reports an error. The rename is atomic, so the file is
// either the old one or the new one.
//
// It also replaces a symbolic link rather than following it, which is the
// second half of why a dangling AGENTS.md cannot be written through.
func writeRulesFile(path, content string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".cyrene-bridge-rules-*")
	if err != nil {
		return fmt.Errorf("the rules file could not be written: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return fmt.Errorf("the rules file could not be written: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("the rules file could not be flushed: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("the rules file could not be closed: %w", err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("the rules file could not be prepared: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("the rules file could not be replaced: %w", err)
	}
	return nil
}
