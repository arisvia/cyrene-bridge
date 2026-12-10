package mcpserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// resolveWorkspace is the single gate every read tool passes through: it
// checks the policy, then resolves the workspace root. A handler that skips it
// would be a way around the permission model, so none does.
func (s *Server) resolveWorkspace(ctx context.Context, connID, project, tool string) (*workspace.Guard, store.Workspace, error) {
	if connID == "" {
		return nil, store.Workspace{}, errors.New("no connection identity is attached to this call")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, store.Workspace{}, errors.New("project is required; call workspace_status to see the valid names")
	}

	// The policy check comes first, and against the workspace row rather than
	// the path: a connection must not learn that a workspace exists by
	// guessing its name.
	decision := s.policy.Check(ctx, connID, project, store.PermRead)
	if decision != policy.Allow {
		return nil, store.Workspace{}, errDenied{policy.DenialMessage(connID, project, store.PermRead, tool)}
	}
	ws, err := s.store.GetWorkspace(ctx, project)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Same answer as a denial: the name is not usable either way.
			return nil, store.Workspace{}, errDenied{policy.DenialMessage(connID, project, store.PermRead, tool)}
		}
		return nil, store.Workspace{}, fmt.Errorf("the workspace registry could not be read: %w", err)
	}
	g, err := workspace.New(ws.Path, s.cfg.DataDir)
	if err != nil {
		return nil, store.Workspace{}, fmt.Errorf("workspace %q is not usable: %w", project, err)
	}
	return g, *ws, nil
}

// errDenied carries a policy denial so the handler can report it as a refusal
// rather than as a server error.
type errDenied struct{ msg string }

func (e errDenied) Error() string { return e.msg }

// toolError turns an error into a result the model can act on. The message
// always says what to do next, because a bare failure just makes the model
// retry the same call.
func toolError(tool string, err error) *mcp.CallToolResult {
	msg := err.Error()
	switch {
	case errors.As(err, new(errDenied)):
		return jsonResult(map[string]any{
			"status": "denied", "tool": tool, "message": msg,
			"next_step": "Ask the owner to grant this connection the \"read\" permission " +
				"for this workspace in the Cyrene Bridge panel, then retry.",
		}, true)
	case errors.Is(err, workspace.ErrInvalidPath):
		return jsonResult(map[string]any{
			"status": "invalid_path", "tool": tool, "message": msg,
			"next_step": "Pass a relative path inside the workspace, for example \"src/main.go\". " +
				"URLs, UNC paths and device paths are not files.",
		}, true)
	case errors.Is(err, workspace.ErrOutsideWorkspace):
		return jsonResult(map[string]any{
			"status": "outside_workspace", "tool": tool, "message": msg,
			"next_step": "Only paths inside the workspace are readable. Use a path relative to the " +
				"workspace root; parent references are refused even when the target exists.",
		}, true)
	case errors.Is(err, workspace.ErrProtectedPath):
		return jsonResult(map[string]any{
			"status": "protected_path", "tool": tool, "message": msg,
			// Naming tools that this build does not register would send the
			// model looking for a tool it does not have. workspace_status is
			// the one that does exist and reports the repository's state.
			"next_step": "This location is not readable through a file tool: it is the repository's " +
				"own .git directory or the bridge's state directory. " +
				"Call workspace_status for the branch and the most recent commit instead.",
		}, true)
	case errors.Is(err, workspace.ErrNotFound):
		return jsonResult(map[string]any{
			"status": "not_found", "tool": tool, "message": msg,
			"next_step": "Call list_directory on the parent to see the names that do exist.",
		}, true)
	default:
		// An unexpected error may be a *fs.PathError, which carries the
		// absolute path. The sentinel cases above are already safe; this one
		// is not, so it goes through the same redaction as a batch entry.
		return jsonResult(map[string]any{
			"status": "error", "tool": tool, "message": safeErrorText(err),
			"next_step": "Check the arguments and try once more; if it keeps failing, tell the user what this message says.",
		}, true)
	}
}

// relTo reports a path relative to the workspace root, for display. It falls
// back to the absolute path when the two are unrelated.
func relTo(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	if rel == "." {
		return "."
	}
	return filepath.ToSlash(rel)
}

// safeErrorText renders an error for the model without the absolute paths and
// OS errno strings that a filesystem error carries.
//
// Only the error types that embed a path are redacted: *fs.PathError and
// *os.LinkError both print the absolute path they failed on, so a failing
// entry in a batch would otherwise hand out the machine's layout alongside the
// other files' contents.
//
// Everything else is passed through. The handlers build their own validation
// messages ("not a directory: README.md", "start_line 99 is past the end of
// the file", "pattern is required") with errors.New and fmt.Errorf, and those
// are exactly what the model needs to correct the call — an earlier version
// collapsed them all into one string, which turned every actionable message
// into "the file could not be read".
func safeErrorText(err error) string {
	switch {
	case errors.Is(err, workspace.ErrInvalidPath),
		errors.Is(err, workspace.ErrNotFound),
		errors.Is(err, workspace.ErrOutsideWorkspace),
		errors.Is(err, workspace.ErrProtectedPath):
		return err.Error()
	case errors.Is(err, errBinaryFile):
		return "the file is binary; read_image handles images, and other binaries have no text form"
	}
	var tooLarge *tooLargeError
	if errors.As(err, &tooLarge) {
		// The size and the limit are useful and carry no path.
		return tooLarge.Error()
	}
	// The two error types that print the path they failed on.
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return describeFSError(pathErr.Err)
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return describeFSError(linkErr.Err)
	}
	// Our own message. It was written to be read, so it is passed through
	// rather than replaced.
	return err.Error()
}

// describeFSError renders the inner cause of a filesystem error without the
// path the wrapper adds.
func describeFSError(inner error) string {
	switch {
	case errors.Is(inner, os.ErrNotExist):
		return "the file does not exist"
	case errors.Is(inner, os.ErrPermission):
		return "the file could not be opened: permission denied"
	default:
		return "the file could not be read (" + inner.Error() + ")"
	}
}

// ------------------------------------------------------------------- tools

func (s *Server) registerReadTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "list_directory",
		Title: "List directory",
		Description: "List the entries of a directory inside a registered workspace: name, kind (file, dir, symlink), size and modification time. " +
			"Dependency and build directories such as .git, node_modules and dist are reported as skipped rather than walked. " +
			"Use this to find out what a project contains before reading files. Nothing is modified.",
		Annotations: readOnlyAnnotations("List directory"),
	}, s.handleListDirectory)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "search_files",
		Title: "Search files",
		Description: "Search the text of files in a workspace with a regular expression, and return each match with its path, line number and the matching line. " +
			"Use it to find where something is defined or referenced before reading whole files. " +
			"Set path to search only one directory, and glob to restrict to one kind of file, for example \"*.go\". " +
			"Dependency, build and cache directories such as .cache and node_modules are skipped by default; set include_ignored to true to search them too, which is what you need for logs written there. " +
			"Binary files are skipped, the result says how many files were scanned, and a search that runs out of time says so rather than reporting an absence. Nothing is modified.",
		Annotations: readOnlyAnnotations("Search files"),
	}, s.handleSearchFiles)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "read_file",
		Title: "Read file",
		Description: "Read a text file from a workspace and return it with line numbers. " +
			"Pass start_line and end_line to read part of a file; a range is streamed, so a file far larger than the whole-file limit can still be read a few thousand lines at a time. " +
			"Keep reading from end_line + 1 while the result says has_more. " +
			"Binary files are refused; use read_image for images. Nothing is modified.",
		Annotations: readOnlyAnnotations("Read file"),
	}, s.handleReadFile)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "read_project_files",
		Title: "Read several files",
		Description: "Read up to 20 text files from one workspace in a single call, which is cheaper than calling read_file repeatedly. " +
			"A file that cannot be read is reported with its reason and does not stop the others. Nothing is modified.",
		Annotations: readOnlyAnnotations("Read several files"),
	}, s.handleReadProjectFiles)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "read_image",
		Title: "Read image",
		Description: "Read an image file (PNG, JPEG, WebP or GIF) from a workspace and return it so it can be looked at, together with its size and pixel dimensions. " +
			"The format is decided by the file's own bytes, not by its extension. Nothing is modified.",
		Annotations: readOnlyAnnotations("Read image"),
	}, s.handleReadImage)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "read_handoff",
		Title: "Read handoff",
		Description: "Read the project's handoff note at .agents/handoff.md, which records what was being worked on, what is done and what comes next. " +
			"Call this after workspace_status when the user asks to continue or resume work. " +
			"When the file does not exist, the result explains how to create one. Nothing is modified.",
		Annotations: readOnlyAnnotations("Read handoff"),
	}, s.handleReadHandoff)
}

// readOnlyAnnotations is the annotation set every read tool carries. The
// platform treats a missing annotation as most dangerous, so all five fields
// are written out (docs/TOOLS.md §1).
func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: new(false),
		OpenWorldHint:   new(false),
		IdempotentHint:  true,
	}
}

// ----------------------------------------------------------------- handlers

type listDirInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Path    string `json:"path,omitempty" jsonschema:"directory relative to the workspace root; omit for the root itself"`
	Depth   int    `json:"depth,omitempty" jsonschema:"how many levels below this directory to include; 0 (the default) lists only this directory"`
}

func (s *Server) handleListDirectory(ctx context.Context, req *mcp.CallToolRequest, in listDirInput) (*mcp.CallToolResult, any, error) {
	const tool = "list_directory"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}

	dir := g.Root()
	if p := strings.TrimSpace(in.Path); p != "" {
		resolved, err := g.Resolve(p)
		if err != nil {
			s.audit(ctx, connID, in.Project, tool, "path="+p, "error")
			return toolError(tool, err), nil, nil
		}
		dir = resolved
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, fmt.Errorf("not a directory: %s", relTo(g.Root(), dir))), nil, nil
	}

	depth := in.Depth
	if depth < 0 {
		depth = 0
	}
	if depth > 3 {
		depth = 3
	}
	listing, err := listDir(dir, relTo(g.Root(), dir), depth, newBudget())
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, fmt.Errorf("directory could not be read: %w", err)), nil, nil
	}
	s.audit(ctx, connID, in.Project, tool, fmt.Sprintf("path=%s entries=%d", listing.Path, len(listing.Entries)), "executed")
	return jsonResult(listing, false), nil, nil
}

type searchInput struct {
	Project    string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Pattern    string `json:"pattern" jsonschema:"a Go regular expression to look for in file contents"`
	Path       string `json:"path,omitempty" jsonschema:"restrict the search to this directory, relative to the workspace root; omit to search the whole workspace"`
	Glob       string `json:"glob,omitempty" jsonschema:"restrict to file names matching this pattern, for example *.go; a single segment only"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"maximum matches to return; defaults to 200, which is also the ceiling"`
	// IncludeIgnored is what makes a log directory searchable. Without it the
	// walk prunes .cache, node_modules and friends, which is right for finding
	// code and wrong for reading logs that were written there on purpose.
	IncludeIgnored bool `json:"include_ignored,omitempty" jsonschema:"also search dependency, build and cache directories such as .cache and node_modules, which are skipped by default; use this to search logs written there"`
}

func (s *Server) handleSearchFiles(ctx context.Context, req *mcp.CallToolRequest, in searchInput) (*mcp.CallToolResult, any, error) {
	const tool = "search_files"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	if strings.TrimSpace(in.Pattern) == "" {
		s.audit(ctx, connID, in.Project, tool, "pattern=<empty>", "rejected")
		return toolError(tool, errors.New("pattern is required")), nil, nil
	}
	re, err := regexp.Compile(in.Pattern)
	if err != nil {
		// The model wrote an invalid expression; say so plainly instead of
		// letting it retry the same string.
		s.audit(ctx, connID, in.Project, tool, "pattern=<invalid>", "rejected")
		return toolResultInvalidRegex(tool, in.Pattern, err), nil, nil
	}

	root := g.Root()
	scanned := "."
	if p := strings.TrimSpace(in.Path); p != "" && p != "." {
		resolved, err := g.Resolve(p)
		if err != nil {
			s.audit(ctx, connID, in.Project, tool, "path="+p, "error")
			return toolError(tool, err), nil, nil
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			s.audit(ctx, connID, in.Project, tool, "path="+p, "error")
			return toolError(tool, fmt.Errorf("not a directory: %s", p)), nil, nil
		}
		root = resolved
		scanned = relTo(g.Root(), resolved)
	}

	res, err := searchFiles(root, scanned, re, in.Glob, in.MaxResults, searchOptions{
		includeIgnored: in.IncludeIgnored,
		deadline:       time.Now().Add(searchBudget),
		// The walk opens files on its own, so it needs the same protection
		// check read_file gets: .git and the bridge state directory hold
		// credentials, and include_ignored must not be a way to reach them.
		guard:  g,
		wsRoot: g.Root(),
	})
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, patternForAudit(in.Pattern)+" path="+scanned, "error")
		return toolError(tool, err), nil, nil
	}
	s.audit(ctx, connID, in.Project, tool,
		fmt.Sprintf("%s path=%s hits=%d scanned=%d", patternForAudit(in.Pattern), scanned, len(res.Hits), res.FilesScanned), "executed")
	return jsonResult(res, false), nil, nil
}

// toolResultInvalidRegex explains a bad pattern without echoing it into a
// regex-shaped field the model might copy back verbatim.
func toolResultInvalidRegex(tool, pattern string, err error) *mcp.CallToolResult {
	return jsonResult(map[string]any{
		"status":  "invalid_pattern",
		"tool":    tool,
		"message": "the pattern is not a valid Go regular expression: " + err.Error(),
		"pattern": truncateLine(pattern),
		"next_step": "Go's regexp syntax is RE2: no backreferences and no lookaround. " +
			"Escape the metacharacters . * + ? ( ) [ ] { } ^ $ | \\ with a backslash, or search for a plain substring instead.",
	}, true)
}

type readFileInput struct {
	Project   string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Path      string `json:"path" jsonschema:"file path relative to the workspace root"`
	StartLine int    `json:"start_line,omitempty" jsonschema:"first line to return, 1-based; omit to read from the start"`
	EndLine   int    `json:"end_line,omitempty" jsonschema:"last line to return, inclusive; omit to read to the end"`
}

func (s *Server) handleReadFile(ctx context.Context, req *mcp.CallToolRequest, in readFileInput) (*mcp.CallToolResult, any, error) {
	const tool = "read_file"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return toolError(tool, fmt.Errorf("%w: path is empty", workspace.ErrInvalidPath)), nil, nil
	}
	resolved, err := g.Resolve(in.Path)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, err), nil, nil
	}

	content, err := readTextFile(resolved, relTo(g.Root(), resolved), in.StartLine, in.EndLine)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, err), nil, nil
	}
	s.audit(ctx, connID, in.Project, tool,
		fmt.Sprintf("path=%s lines=%d-%d", content.Path, content.StartLine, content.EndLine), "executed")
	return jsonResult(content, false), nil, nil
}

type readBatchInput struct {
	Project string   `json:"project" jsonschema:"the workspace name from workspace_status"`
	Paths   []string `json:"paths" jsonschema:"file paths relative to the workspace root, at most 20"`
}

type batchFile struct {
	Path    string       `json:"path"`
	OK      bool         `json:"ok"`
	Error   string       `json:"error,omitempty"`
	Content *fileContent `json:"content,omitempty"`
}

type batchResult struct {
	Project string      `json:"project"`
	Files   []batchFile `json:"files"`
	Read    int         `json:"read"`
	Failed  int         `json:"failed"`
}

func (s *Server) handleReadProjectFiles(ctx context.Context, req *mcp.CallToolRequest, in readBatchInput) (*mcp.CallToolResult, any, error) {
	const tool = "read_project_files"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	if len(in.Paths) == 0 {
		return toolError(tool, errors.New("paths is required and must name at least one file")), nil, nil
	}
	if len(in.Paths) > maxBatchFiles {
		return toolError(tool, fmt.Errorf("paths has %d entries; the limit is %d per call", len(in.Paths), maxBatchFiles)), nil, nil
	}

	out := batchResult{Project: in.Project, Files: make([]batchFile, 0, len(in.Paths))}
	for _, p := range in.Paths {
		item := batchFile{Path: p}
		resolved, err := g.Resolve(p)
		if err != nil {
			item.Error = safeErrorText(err)
			out.Failed++
			out.Files = append(out.Files, item)
			continue
		}
		content, err := readTextFile(resolved, relTo(g.Root(), resolved), 0, 0)
		if err != nil {
			item.Error = safeErrorText(err)
			out.Failed++
			out.Files = append(out.Files, item)
			continue
		}
		item.OK = true
		item.Content = &content
		out.Read++
		out.Files = append(out.Files, item)
	}
	s.audit(ctx, connID, in.Project, tool, fmt.Sprintf("files=%d read=%d failed=%d", len(in.Paths), out.Read, out.Failed), "executed")
	return jsonResult(out, false), nil, nil
}

type readImageInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Path    string `json:"path" jsonschema:"image file path relative to the workspace root"`
}

func (s *Server) handleReadImage(ctx context.Context, req *mcp.CallToolRequest, in readImageInput) (*mcp.CallToolResult, any, error) {
	const tool = "read_image"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	resolved, err := g.Resolve(in.Path)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, err), nil, nil
	}

	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "rejected")
		return toolError(tool, errors.New("not a regular file")), nil, nil
	}
	if info.Size() > maxImageBytes {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "rejected")
		return toolError(tool, fmt.Errorf("image is %d bytes; the limit is %d", info.Size(), maxImageBytes)), nil, nil
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, fmt.Errorf("image could not be read: %w", err)), nil, nil
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	mime := sniffImage(head)
	if mime == "" {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "rejected")
		return toolError(tool, errors.New("not a PNG, JPEG, WebP or GIF image; the format is decided by the file's bytes, not its extension")), nil, nil
	}

	rel := relTo(g.Root(), resolved)
	w, h := imageDimensions(mime, data)
	meta := imageInfo{Path: rel, MIME: mime, Size: info.Size(), Width: w, Height: h}
	metaJSON := jsonResult(meta, false)
	// Every call is audited, including the ones that succeed
	// (docs/SECURITY.md §5.3). Reading an image is still reading a file.
	s.audit(ctx, connID, in.Project, tool, fmt.Sprintf("path=%s mime=%s bytes=%d", rel, mime, info.Size()), "executed")
	// The metadata travels as text and the image as ImageContent, so the model
	// sees both the picture and the facts about it.
	return &mcp.CallToolResult{
		Content: []mcp.Content{metaJSON.Content[0], &mcp.ImageContent{Data: data, MIMEType: mime}},
	}, nil, nil
}

type readHandoffInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
}

// handoffPath is where the handoff note lives, relative to the workspace root
// (docs/HANDOFF.md).
const handoffPath = ".agents/handoff.md"

func (s *Server) handleReadHandoff(ctx context.Context, req *mcp.CallToolRequest, in readHandoffInput) (*mcp.CallToolResult, any, error) {
	const tool = "read_handoff"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}

	resolved, err := g.Resolve(handoffPath)
	if err != nil {
		if errors.Is(err, workspace.ErrNotFound) {
			// A missing handoff is a normal state, not a failure: say how to
			// create one rather than returning an error the model must explain.
			s.audit(ctx, connID, in.Project, tool, "absent", "executed")
			return jsonResult(map[string]any{
				"project": in.Project,
				"path":    handoffPath,
				"exists":  false,
				"message": "This project has no handoff note yet.",
				"next_step": "Ask the user what they want to work on. A handoff note is written at " +
					".agents/handoff.md with the goal, what is done, what comes next, blockers, " +
					"how to verify and the files involved, so another session can pick the work up.",
			}, false), nil, nil
		}
		s.audit(ctx, connID, in.Project, tool, "path="+handoffPath, "error")
		return toolError(tool, err), nil, nil
	}

	content, err := readTextFile(resolved, handoffPath, 0, 0)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+handoffPath, "error")
		return toolError(tool, err), nil, nil
	}
	s.audit(ctx, connID, in.Project, tool, "path="+handoffPath, "executed")
	return jsonResult(map[string]any{
		"project": in.Project,
		"path":    handoffPath,
		"exists":  true,
		"lines":   content.Lines,
		"content": content.Content,
	}, false), nil, nil
}

// audit records one tool call. The summary carries paths and counts but never
// file contents (docs/SECURITY.md §5.3).
//
// The summary is bounded here rather than at each call site, so a new tool
// cannot widen it by accident.
func (s *Server) audit(ctx context.Context, connID, workspaceID, tool, argsSummary, outcome string) {
	if connID == "" {
		return
	}
	if len(argsSummary) > maxAuditSummary {
		argsSummary = argsSummary[:maxAuditSummary]
	}
	if len(workspaceID) > maxAuditSummary {
		workspaceID = workspaceID[:maxAuditSummary]
	}
	_ = s.store.Audit(ctx, store.AuditEntry{
		ConnectionID:  connID,
		WorkspaceID:   workspaceID,
		Tool:          tool,
		PermissionKey: store.PermRead,
		ArgsSummary:   argsSummary,
		Outcome:       outcome,
	})
}

// maxAuditSummary bounds one audit field. A workspace id and a path are both
// caller-supplied, so neither is trusted to be short.
const maxAuditSummary = 200

// patternForAudit describes a search pattern without storing it.
//
// The pattern is free-form text the model wrote, and the model writes patterns
// out of what it has read: a search for a token it saw in a config file would
// otherwise land that token in the audit table and on the panel. A digest keeps
// the log able to answer "was this the same search as last time" without
// persisting the text.
func patternForAudit(pattern string) string {
	sum := sha256.Sum256([]byte(pattern))
	return fmt.Sprintf("pattern#%x len=%d", sum[:6], len(pattern))
}
