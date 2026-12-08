// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Maintainer: Sylvain Ribstein <sylvain.ribstein@gmail.com>

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// EmacsMCPServer drives a running Emacs through emacsclient. Each operation is
// one `emacsclient --eval '(sidekick--rpc "<base64 json>")'` invocation; the
// elisp side (emacs/sidekick.el) dispatches on the "op" field and replies
// with base64-encoded JSON. Base64 in both directions sidesteps elisp/shell
// string-escaping entirely — base64's alphabet needs no quoting anywhere.
//
// Buffers are identified by their (unique) buffer name. Line ranges follow the
// nvim API convention: start is 0-based inclusive, end is 0-based exclusive,
// and end == -1 means "through the last line".
type EmacsMCPServer struct {
	socket string
	// root is this session's project directory, reported as the cwd. Emacs has
	// no per-session cwd, and a daemon shared by several emacsclients drives
	// one socket for every project, so the root is pinned here at registration
	// rather than read back from Emacs — that is what keeps each
	// project-scoped session reporting its own working directory.
	root string
}

// emacsRequest is the base64-encoded JSON payload sent to sidekick--rpc. Only
// the fields relevant to a given op are populated; the elisp dispatcher reads
// what it needs per op.
type emacsRequest struct {
	Op     string   `json:"op"`
	Buf    string   `json:"buf"`
	Path   string   `json:"path"`
	Start  int      `json:"start"`
	End    int      `json:"end"`
	Lines  []string `json:"lines"`
	Line   int      `json:"line"`
	Col    int      `json:"col"`
	Symbol string   `json:"symbol"`
	// ask: Prompt is the question put to the user, Choices the selectable
	// answers offered in the minibuffer.
	Prompt  string   `json:"prompt"`
	Choices []string `json:"choices"`
	// rename/code actions: EndLine/EndCol close an optional range starting at
	// Line/Col (0 = none), Kind filters code actions by LSP kind, and Name is
	// the new name (rename) or the title of the action to apply.
	EndLine int    `json:"endLine"`
	EndCol  int    `json:"endCol"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	// compile: Command runs in the directory given by Path.
	Command string `json:"command"`
}

type emacsBuf struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (self *EmacsMCPServer) call(req emacsRequest, out any) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}

	expr := fmt.Sprintf("(sidekick--rpc %q)", base64.StdEncoding.EncodeToString(payload))
	raw, err := exec.Command("emacsclient", "-s", self.socket, "--eval", expr).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("emacsclient %s: %s", req.Op, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return fmt.Errorf("emacsclient %s: %w", req.Op, err)
	}

	// emacsclient prints the evaluated value: an elisp string literal holding
	// the base64 reply, e.g. "eyJvayI6dHJ1ZX0=" (quotes included).
	reply := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	decoded, err := base64.StdEncoding.DecodeString(reply)
	if err != nil {
		return fmt.Errorf("emacsclient %s: unexpected reply %q", req.Op, strings.TrimSpace(string(raw)))
	}

	var fail struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(decoded, &fail); err == nil && fail.Error != "" {
		return fmt.Errorf("emacs %s: %s", req.Op, fail.Error)
	}

	if out == nil {
		return nil
	}
	return json.Unmarshal(decoded, out)
}

func (self *EmacsMCPServer) cwd() (string, error) {
	return self.root, nil
}

func (self *EmacsMCPServer) buffers(op string) ([]emacsBuf, error) {
	var resp struct {
		Buffers []emacsBuf `json:"buffers"`
	}
	if err := self.call(emacsRequest{Op: op}, &resp); err != nil {
		return nil, err
	}
	return resp.Buffers, nil
}

func (self *EmacsMCPServer) readLines(buf string, start, end int) ([]string, error) {
	var resp struct {
		Lines []string `json:"lines"`
	}
	err := self.call(emacsRequest{Op: "read-lines", Buf: buf, Start: start, End: end}, &resp)
	return resp.Lines, err
}

type EmacsReadBufferInput struct {
	Buffer string `json:"buffer" jsonschema:"the emacs buffer name to read"`
	Start  *int   `json:"start,omitempty" jsonschema:"first line to read, 1-based inclusive; omit to start at the top"`
	End    *int   `json:"end,omitempty" jsonschema:"last line to read, 1-based inclusive; omit to read to the end"`
}

type EmacsWriteBufferInput struct {
	Buffer  string `json:"buffer" jsonschema:"the emacs buffer name to write"`
	Content string `json:"content" jsonschema:"the replacement content; lines are separated by \\n"`
	Start   *int   `json:"start,omitempty" jsonschema:"first line to replace, 1-based inclusive; omit (with end) to replace the whole buffer"`
	End     *int   `json:"end,omitempty" jsonschema:"last line to replace, 1-based inclusive; use start-1 to insert before start without removing any line"`
}

type EmacsSaveBufferInput struct {
	Buffer string `json:"buffer" jsonschema:"the emacs buffer name to save to disk"`
}

type EmacsJumpInput struct {
	Buffer string `json:"buffer" jsonschema:"the emacs buffer name to make active in the selected window"`
	Line   int    `json:"line" jsonschema:"1-based line to place the cursor on"`
	Column *int   `json:"column,omitempty" jsonschema:"1-based column to place the cursor on; defaults to 1"`
}

func (self *EmacsMCPServer) readBuffer(_ context.Context, _ *mcp.CallToolRequest, in EmacsReadBufferInput) (*mcp.CallToolResult, any, error) {
	start := 0
	if in.Start != nil {
		start = max(*in.Start-1, 0)
	}
	end := -1
	if in.End != nil {
		end = *in.End
	}

	lines, err := self.readLines(in.Buffer, start, end)
	if err != nil {
		return nil, nil, fmt.Errorf("read buffer %s: %w", in.Buffer, err)
	}

	var b strings.Builder
	for i, l := range lines {
		fmt.Fprintf(&b, "%6d\t%s\n", start+i+1, l)
	}

	return textResult(b.String()), nil, nil
}

func (self *EmacsMCPServer) writeBuffer(_ context.Context, _ *mcp.CallToolRequest, in EmacsWriteBufferInput) (*mcp.CallToolResult, any, error) {
	start, end := 0, -1
	if in.Start != nil || in.End != nil {
		if in.Start == nil || in.End == nil {
			return nil, nil, fmt.Errorf("start and end must be provided together")
		}
		start = max(*in.Start-1, 0)
		end = *in.End
	}

	// Empty content deletes the range (or empties the buffer); otherwise split
	// into lines. An empty replacement is a deletion. A single trailing newline
	// marks the last line's EOL rather than an extra empty line, so strip one
	// before splitting — otherwise "A\nB\n" would yield three lines.
	replacement := []string{}
	if in.Content != "" {
		replacement = strings.Split(strings.TrimSuffix(in.Content, "\n"), "\n")
	}

	if err := self.call(emacsRequest{Op: "set-lines", Buf: in.Buffer, Start: start, End: end, Lines: replacement}, nil); err != nil {
		return nil, nil, fmt.Errorf("write buffer %s: %w", in.Buffer, err)
	}

	return textResult(fmt.Sprintf("wrote %d lines to buffer %s", len(replacement), in.Buffer)), nil, nil
}

// emacsBufRef pairs an opened buffer with its path relative to the session cwd.
type emacsBufRef struct {
	id  string
	rel string
}

// openBuffers returns the loaded, file-backed buffers, each name expressed
// relative to the session cwd. If include is non-nil, only buffers whose
// relative path matches it are returned. glob and grep merge these with
// projectFiles so open buffers' live contents take precedence over what's on
// disk.
func (self *EmacsMCPServer) openBuffers(include *regexp.Regexp) ([]emacsBufRef, error) {
	root, err := self.cwd()
	if err != nil {
		return nil, err
	}

	bufs, err := self.buffers("open-file-buffers")
	if err != nil {
		return nil, err
	}

	var refs []emacsBufRef
	for _, buf := range bufs {
		rel := buf.Name
		if r, err := filepath.Rel(root, buf.Name); err == nil {
			rel = r
		}
		// Scope to the session's project. A shared Emacs (daemon) lists buffers
		// from every project, so drop any whose file lives outside this
		// session's root — a failed Rel (rel unchanged, still absolute) or a
		// ".." prefix both mean "not under root".
		if root != "" && (rel == buf.Name || strings.HasPrefix(rel, "..")) {
			continue
		}
		if include != nil && !include.MatchString(rel) {
			continue
		}

		refs = append(refs, emacsBufRef{id: buf.ID, rel: rel})
	}
	return refs, nil
}

// projectFiles lists every file under the session root, relative to it,
// backed by Emacs's own `project-files' (see the "project-files" op in
// sidekick.el) rather than an external process — for a VC-backed project
// that already honors .gitignore the same way Emacs itself does. If include
// is non-nil, only matching relative paths are returned.
func (self *EmacsMCPServer) projectFiles(include *regexp.Regexp) ([]string, error) {
	var resp struct {
		Files []string `json:"files"`
	}
	if err := self.call(emacsRequest{Op: "project-files"}, &resp); err != nil {
		return nil, err
	}

	if include == nil {
		return resp.Files, nil
	}
	var matched []string
	for _, rel := range resp.Files {
		if include.MatchString(filepath.ToSlash(rel)) {
			matched = append(matched, rel)
		}
	}
	return matched, nil
}

func (self *EmacsMCPServer) glob(_ context.Context, _ *mcp.CallToolRequest, in GlobInput) (*mcp.CallToolResult, any, error) {
	re, err := globToRegexp(in.Pattern)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid pattern %q: %w", in.Pattern, err)
	}

	refs, err := self.openBuffers(re)
	if err != nil {
		return nil, nil, err
	}

	seen := make(map[string]bool, len(refs))
	var matches []string
	for _, ref := range refs {
		seen[ref.rel] = true
		matches = append(matches, ref.rel)
	}

	files, err := self.projectFiles(re)
	if err != nil {
		return nil, nil, fmt.Errorf("list project files: %w", err)
	}
	for _, rel := range files {
		if !seen[rel] {
			seen[rel] = true
			matches = append(matches, rel)
		}
	}

	if len(matches) == 0 {
		return textResult("no matches"), nil, nil
	}
	sort.Strings(matches)
	return textResult(strings.Join(matches, "\n")), nil, nil
}

func (self *EmacsMCPServer) grep(_ context.Context, _ *mcp.CallToolRequest, in GrepInput) (*mcp.CallToolResult, any, error) {
	re, err := regexp.Compile(in.Pattern)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid pattern %q: %w", in.Pattern, err)
	}

	var include *regexp.Regexp
	if in.Include != "" {
		include, err = globToRegexp(in.Include)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid include %q: %w", in.Include, err)
		}
	}

	refs, err := self.openBuffers(include)
	if err != nil {
		return nil, nil, err
	}

	root, err := self.cwd()
	if err != nil {
		return nil, nil, err
	}

	const maxMatches = 500
	var out []string
	// grepLines appends matches for one file's already-split lines and reports
	// whether the cap was hit, so both the buffer and on-disk passes below can
	// share the same accumulation and stop early.
	grepLines := func(rel string, lines []string) (full bool) {
		for n, line := range lines {
			if re.MatchString(line) {
				out = append(out, fmt.Sprintf("%s:%d:%s", rel, n+1, line))
				if len(out) >= maxMatches {
					return true
				}
			}
		}
		return false
	}

	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		seen[ref.rel] = true
		lines, err := self.readLines(ref.id, 0, -1)
		if err != nil {
			return nil, nil, fmt.Errorf("read buffer %s: %w", ref.id, err)
		}
		if grepLines(ref.rel, lines) {
			break
		}
	}

	// Buffers only cover files the user (or a prior tool call) already opened
	// in Emacs; fall through to the rest of the project on disk so grep works
	// without that precondition.
	if len(out) < maxMatches {
		files, err := self.projectFiles(include)
		if err != nil {
			return nil, nil, fmt.Errorf("list project files: %w", err)
		}
		for _, rel := range files {
			if seen[rel] {
				continue
			}
			data, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil || bytes.IndexByte(data, 0) != -1 {
				continue // unreadable (e.g. removed mid-walk) or binary
			}
			if grepLines(rel, strings.Split(string(data), "\n")) {
				break
			}
		}
	}

	if len(out) == 0 {
		return textResult("no matches"), nil, nil
	}
	text := strings.Join(out, "\n")
	if len(out) >= maxMatches {
		text += fmt.Sprintf("\n(truncated at %d matches)", maxMatches)
	}
	return textResult(text), nil, nil
}

func (self *EmacsMCPServer) listBuffers(_ context.Context, _ *mcp.CallToolRequest, _ ListBuffersInput) (*mcp.CallToolResult, any, error) {
	bufs, err := self.buffers("list-buffers")
	if err != nil {
		return nil, nil, err
	}

	var b strings.Builder
	for _, buf := range bufs {
		name := buf.Name
		if name == "" {
			name = "[No Name]"
		}
		fmt.Fprintf(&b, "%s\t%s\n", buf.ID, name)
	}

	if b.Len() == 0 {
		return textResult("no buffers"), nil, nil
	}
	return textResult(b.String()), nil, nil
}

func (self *EmacsMCPServer) openBuffer(_ context.Context, _ *mcp.CallToolRequest, in OpenBufferInput) (*mcp.CallToolResult, any, error) {
	path := in.Path
	if !filepath.IsAbs(path) {
		dir, err := self.cwd()
		if err != nil {
			return nil, nil, err
		}
		path = filepath.Join(dir, path)
	}

	if _, err := os.Stat(path); err != nil {
		return nil, nil, fmt.Errorf("open buffer: %w", err)
	}

	var resp struct {
		ID string `json:"id"`
	}
	if err := self.call(emacsRequest{Op: "open", Path: path}, &resp); err != nil {
		return nil, nil, err
	}

	return textResult(fmt.Sprintf("buffer %s\t%s", resp.ID, path)), nil, nil
}

func (self *EmacsMCPServer) saveBuffer(_ context.Context, _ *mcp.CallToolRequest, in EmacsSaveBufferInput) (*mcp.CallToolResult, any, error) {
	if err := self.call(emacsRequest{Op: "save", Buf: in.Buffer}, nil); err != nil {
		return nil, nil, fmt.Errorf("save buffer %s: %w", in.Buffer, err)
	}

	return textResult(fmt.Sprintf("saved buffer %s", in.Buffer)), nil, nil
}

// columnOr1 resolves an optional 1-based column, defaulting to 1.
func columnOr1(col *int) int {
	if col == nil {
		return 1
	}
	return *col
}

func (self *EmacsMCPServer) jump(_ context.Context, _ *mcp.CallToolRequest, in EmacsJumpInput) (*mcp.CallToolResult, any, error) {
	col := columnOr1(in.Column)

	if err := self.call(emacsRequest{Op: "jump", Buf: in.Buffer, Line: in.Line, Col: col}, nil); err != nil {
		return nil, nil, fmt.Errorf("jump to buffer %s: %w", in.Buffer, err)
	}

	return textResult(fmt.Sprintf("jumped to buffer %s at %d:%d (M-, returns)", in.Buffer, in.Line, col)), nil, nil
}

// EmacsXrefInput locates the identifier an xref query runs on. Emacs's xref
// backends (eglot/lsp-mode, etags, the elisp backend, …) resolve symbols
// semantically, so this is what glob/grep can't do: follow a name to where
// it's defined or used.
type EmacsXrefInput struct {
	Buffer string `json:"buffer" jsonschema:"the emacs buffer name containing the identifier"`
	Line   int    `json:"line" jsonschema:"1-based line the identifier is on"`
	Column *int   `json:"column,omitempty" jsonschema:"1-based column landing on the identifier; defaults to 1. Point must sit on the symbol for the xref backend to resolve it"`
	Symbol string `json:"symbol,omitempty" jsonschema:"identifier to look up; defaults to the symbol at line:column. Position-based backends (eglot/lsp) ignore this and always use line:column"`
}

// emacsLocation is one result of an xref query: a file-backed definition or
// reference site.
type emacsLocation struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Summary string `json:"summary"`
}

// xref runs op ("find-definition" or "find-references") at the requested point
// and renders the resulting locations as "path:line: summary" lines, with the
// path relative to the session cwd (like grep) when it can be.
func (self *EmacsMCPServer) xref(op string, in EmacsXrefInput) (*mcp.CallToolResult, any, error) {
	col := columnOr1(in.Column)

	var resp struct {
		Locations []emacsLocation `json:"locations"`
	}
	if err := self.call(emacsRequest{Op: op, Buf: in.Buffer, Line: in.Line, Col: col, Symbol: in.Symbol}, &resp); err != nil {
		return nil, nil, err
	}

	if len(resp.Locations) == 0 {
		return textResult("no results"), nil, nil
	}

	// Relativize paths against the session cwd for readability; fall back to
	// absolute paths if the cwd lookup fails.
	root, _ := self.cwd()

	const maxLocations = 200
	var out []string
	for i, loc := range resp.Locations {
		if i >= maxLocations {
			break
		}
		path := loc.File
		if root != "" {
			if rel, err := filepath.Rel(root, loc.File); err == nil {
				path = rel
			}
		}
		out = append(out, fmt.Sprintf("%s:%d:\t%s", path, loc.Line, loc.Summary))
	}

	text := strings.Join(out, "\n")
	if len(resp.Locations) > maxLocations {
		text += fmt.Sprintf("\n(truncated at %d results)", maxLocations)
	}
	return textResult(text), nil, nil
}

func (self *EmacsMCPServer) findDefinition(_ context.Context, _ *mcp.CallToolRequest, in EmacsXrefInput) (*mcp.CallToolResult, any, error) {
	return self.xref("find-definition", in)
}

func (self *EmacsMCPServer) findReferences(_ context.Context, _ *mcp.CallToolRequest, in EmacsXrefInput) (*mcp.CallToolResult, any, error) {
	return self.xref("find-references", in)
}

type EmacsDiagnosticsInput struct {
	Buffer string `json:"buffer" jsonschema:"the emacs buffer name to report diagnostics for"`
}

// emacsDiagnostic is one flycheck/flymake report line.
type emacsDiagnostic struct {
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

func (self *EmacsMCPServer) diagnostics(_ context.Context, _ *mcp.CallToolRequest, in EmacsDiagnosticsInput) (*mcp.CallToolResult, any, error) {
	var resp struct {
		Diagnostics []emacsDiagnostic `json:"diagnostics"`
	}
	if err := self.call(emacsRequest{Op: "diagnostics", Buf: in.Buffer}, &resp); err != nil {
		return nil, nil, fmt.Errorf("diagnostics for %s: %w", in.Buffer, err)
	}

	if len(resp.Diagnostics) == 0 {
		return textResult("no diagnostics"), nil, nil
	}

	// The checker reports in no guaranteed order; sort by position so the
	// output reads top-to-bottom like the buffer.
	sort.SliceStable(resp.Diagnostics, func(i, j int) bool {
		a, b := resp.Diagnostics[i], resp.Diagnostics[j]
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Column < b.Column
	})

	var out []string
	for _, d := range resp.Diagnostics {
		out = append(out, fmt.Sprintf("%d:%d: %s: %s", d.Line, d.Column, d.Severity, d.Message))
	}
	return textResult(strings.Join(out, "\n")), nil, nil
}

// EmacsAskInput is a multiple-choice question put to the user. Emacs renders
// the choices in the minibuffer and blocks until one is picked; the pick comes
// back as the tool result. Use this to let the user decide instead of guessing.
type EmacsAskInput struct {
	Question string   `json:"question" jsonschema:"the question to put to the user"`
	Choices  []string `json:"choices" jsonschema:"the selectable answers to offer; the user picks exactly one"`
}

func (self *EmacsMCPServer) ask(_ context.Context, _ *mcp.CallToolRequest, in EmacsAskInput) (*mcp.CallToolResult, any, error) {
	if len(in.Choices) == 0 {
		return nil, nil, fmt.Errorf("ask requires at least one choice")
	}

	var resp struct {
		Answer string `json:"answer"`
	}
	if err := self.call(emacsRequest{Op: "ask", Prompt: in.Question, Choices: in.Choices}, &resp); err != nil {
		return nil, nil, fmt.Errorf("ask user: %w", err)
	}

	return textResult(resp.Answer), nil, nil
}

// EmacsRenameInput locates the symbol to rename and its new name.
type EmacsRenameInput struct {
	Buffer  string `json:"buffer" jsonschema:"the emacs buffer name containing the symbol"`
	Line    int    `json:"line" jsonschema:"1-based line the symbol is on"`
	Column  *int   `json:"column,omitempty" jsonschema:"1-based column landing on the symbol; defaults to 1"`
	NewName string `json:"new_name" jsonschema:"the symbol's new name"`
}

// editedBuffers renders the buffers an LSP edit touched, reminding that the
// changes are unsaved.
func editedBuffers(what string, bufs []string) *mcp.CallToolResult {
	if len(bufs) == 0 {
		return textResult(what + ": no buffer changed (nothing to do, the user declined the edit, or it awaits their review in a diff buffer)")
	}
	return textResult(fmt.Sprintf("%s: modified (unsaved) buffers:\n%s", what, strings.Join(bufs, "\n")))
}

func (self *EmacsMCPServer) rename(_ context.Context, _ *mcp.CallToolRequest, in EmacsRenameInput) (*mcp.CallToolResult, any, error) {
	col := columnOr1(in.Column)

	var resp struct {
		Buffers []string `json:"buffers"`
	}
	if err := self.call(emacsRequest{Op: "rename", Buf: in.Buffer, Line: in.Line, Col: col, Name: in.NewName}, &resp); err != nil {
		return nil, nil, fmt.Errorf("rename in %s: %w", in.Buffer, err)
	}

	return editedBuffers("renamed to "+in.NewName, resp.Buffers), nil, nil
}

// EmacsCodeActionsInput locates where to ask the language server for code
// actions, and optionally which one to apply.
type EmacsCodeActionsInput struct {
	Buffer    string `json:"buffer" jsonschema:"the emacs buffer name"`
	Line      int    `json:"line" jsonschema:"1-based line to ask for actions at (or the start of the range)"`
	Column    *int   `json:"column,omitempty" jsonschema:"1-based column; defaults to 1"`
	EndLine   *int   `json:"end_line,omitempty" jsonschema:"1-based last line of the range to ask about; omit to ask at line:column, covering any diagnostics there"`
	EndColumn *int   `json:"end_column,omitempty" jsonschema:"1-based column ending the range (exclusive); omit to cover end_line through its end. Without end_line, the range ends on line"`
	Kind      string `json:"kind,omitempty" jsonschema:"restrict to an LSP code action kind or any kind below it (refactor covers refactor.extract), e.g. quickfix, refactor.extract, refactor.inline, refactor.rewrite, source.organizeImports"`
	Apply     string `json:"apply,omitempty" jsonschema:"title of the action to apply: the text before the tab on its listed line (the [kind] and (preferred) annotations are not part of it); pass the same line, column, range and kind as when listing, since the actions are looked up again; omit to only list the available actions"`
}

func (self *EmacsMCPServer) codeActions(_ context.Context, _ *mcp.CallToolRequest, in EmacsCodeActionsInput) (*mcp.CallToolResult, any, error) {
	req := emacsRequest{Buf: in.Buffer, Line: in.Line, Col: columnOr1(in.Column), Kind: in.Kind}
	// EndLine 0 means no range; EndCol 0 tells Emacs to run the range to the
	// end of EndLine. An end column alone closes a range on the start line.
	switch {
	case in.EndLine != nil:
		req.EndLine = *in.EndLine
	case in.EndColumn != nil:
		req.EndLine = in.Line
	}
	if req.EndLine != 0 && in.EndColumn != nil {
		req.EndCol = *in.EndColumn
	}

	if in.Apply != "" {
		// Accept a whole listing line: the title is what precedes its tab.
		title, _, _ := strings.Cut(in.Apply, "\t")
		title = strings.TrimSpace(title)
		req.Op, req.Name = "apply-code-action", title
		var resp struct {
			Buffers []string `json:"buffers"`
		}
		if err := self.call(req, &resp); err != nil {
			return nil, nil, fmt.Errorf("apply code action in %s: %w", in.Buffer, err)
		}
		return editedBuffers("applied "+title, resp.Buffers), nil, nil
	}

	req.Op = "code-actions"
	var resp struct {
		Actions []struct {
			Title     string `json:"title"`
			Kind      string `json:"kind"`
			Preferred bool   `json:"preferred"`
		} `json:"actions"`
	}
	if err := self.call(req, &resp); err != nil {
		return nil, nil, fmt.Errorf("code actions in %s: %w", in.Buffer, err)
	}

	if len(resp.Actions) == 0 {
		return textResult("no code actions"), nil, nil
	}
	var out []string
	for _, a := range resp.Actions {
		// The title stands alone before a tab, so it can be passed to apply
		// as is; kind and preference follow as annotations.
		var notes []string
		if a.Kind != "" {
			notes = append(notes, "["+a.Kind+"]")
		}
		if a.Preferred {
			notes = append(notes, "(preferred)")
		}
		line := a.Title
		if len(notes) > 0 {
			line += "\t" + strings.Join(notes, " ")
		}
		out = append(out, line)
	}
	return textResult(strings.Join(out, "\n")), nil, nil
}

type EmacsRunCommandInput struct {
	Command string `json:"command" jsonschema:"the shell command to run, e.g. go test ./... or make"`
	Timeout *int   `json:"timeout_seconds,omitempty" jsonschema:"give up and interrupt the command after this many seconds; defaults to 600"`
}

func (self *EmacsMCPServer) runCommand(ctx context.Context, _ *mcp.CallToolRequest, in EmacsRunCommandInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Command) == "" {
		return nil, nil, fmt.Errorf("run_command requires a command")
	}
	if self.root == "" {
		return nil, nil, fmt.Errorf("run_command: this session has no project directory to run in")
	}
	timeout := 600 * time.Second
	if in.Timeout != nil && *in.Timeout > 0 {
		timeout = time.Duration(*in.Timeout) * time.Second
	}

	var started struct {
		Buffer string `json:"buffer"`
	}
	if err := self.call(emacsRequest{Op: "compile", Path: self.root, Command: in.Command}, &started); err != nil {
		return nil, nil, fmt.Errorf("run %q: %w", in.Command, err)
	}

	// Poll rather than block inside Emacs: a long-running emacsclient eval
	// would freeze the user's editor for the whole build.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()

	var status struct {
		Done   bool   `json:"done"`
		Status string `json:"status"`
		// Lines is the buffer's line count, set once Done.
		Lines int `json:"lines"`
	}
	for !status.Done {
		select {
		case <-ctx.Done():
			_ = self.call(emacsRequest{Op: "compile-kill", Buf: started.Buffer}, nil)
			return nil, nil, fmt.Errorf("run %q: stopped, interrupting it (timeout %s; output in buffer %s): %w", in.Command, timeout, started.Buffer, ctx.Err())
		case <-tick.C:
		}
		if err := self.call(emacsRequest{Op: "compile-status", Buf: started.Buffer}, &status); err != nil {
			return nil, nil, fmt.Errorf("run %q: %w", in.Command, err)
		}
	}

	// Errors and the exit line sit at the end; fetch only the tail and point
	// at the buffer for the rest, so a huge build log never crosses
	// emacsclient in full.
	const maxLines = 300
	skip := max(status.Lines-maxLines, 0)
	lines, err := self.readLines(started.Buffer, skip, -1)
	if err != nil {
		return nil, nil, fmt.Errorf("read buffer %s: %w", started.Buffer, err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s (buffer %s)\n", status.Status, started.Buffer)
	if skip > 0 {
		fmt.Fprintf(&b, "(first %d lines elided; read_buffer %s for them)\n", skip, started.Buffer)
	}
	b.WriteString(strings.Join(lines, "\n"))
	return textResult(b.String()), nil, nil
}

func (self *EmacsMCPServer) Kind() SupportedApp {
	return Emacs
}

func (self *EmacsMCPServer) NewMCPServer() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "sidekick for emacs",
		Version: "0.1.0",
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "read_buffer",
		Description: "Read an emacs buffer, optionally a line range. Output is prefixed with 1-based line numbers (like cat -n). The buffer id is the emacs buffer name reported by the /listen monitor as the \"buf\" field.",
	}, self.readBuffer)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "write_buffer",
		Description: "Write content into an emacs buffer. With no line range, replaces the whole buffer; with start/end (1-based, inclusive), replaces only that range — set them equal to insert-replace a single line, or end = start-1 to insert without removing. The buffer id is the buffer name from /listen.",
	}, self.writeBuffer)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "glob",
		Description: "List project files whose path matches a glob pattern: opened buffers plus every other file on disk under the session's working directory (respecting .gitignore when it's a git repo). Paths are matched relative to that directory: * and ? stay within a path segment, ** spans segments, and a leading \"**/\" matches zero or more directories (so \"**/*.go\" matches both main.go and src/foo.go).",
	}, self.glob)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "grep",
		Description: "Search project file contents with a regular expression: opened buffers (their live, possibly-unsaved contents) plus every other file on disk under the session's working directory (respecting .gitignore when it's a git repo). Optionally restrict to files whose path matches an include glob (relative to the session's working directory). Returns path:line:text.",
	}, self.grep)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_buffers",
		Description: "List the emacs session's buffers as \"name<TAB>path\" lines. Use the buffer name with read_buffer/write_buffer.",
	}, self.listBuffers)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "open_buffer",
		Description: "Open a file as an emacs buffer so it can be read/written, without changing the active buffer or window. Path may be relative to the session's working directory. Returns the new buffer name. Use this instead of the Read/Write tools when a file you need isn't already a buffer.",
	}, self.openBuffer)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "save_buffer",
		Description: "Save (write to disk) an emacs buffer, like save-buffer. Use after write_buffer to persist changes. The buffer id is the buffer name reported by the /listen monitor.",
	}, self.saveBuffer)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "jump",
		Description: "Make a buffer the active buffer in the selected window and move the cursor to a line (and optional column). Pushes the prior location onto the xref marker stack first, so the user can press M-, (xref-go-back) to jump back — use this to take the user to a location you found (e.g. \"the function doing X\"). The buffer id is the buffer name from /listen, or from open_buffer/list_buffers.",
	}, self.jump)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "find_definition",
		Description: "Find where the symbol at a buffer location is defined, using Emacs's xref backend (LSP via eglot/lsp-mode, etags, the elisp backend, …). Put line/column on the identifier. Returns path:line: summary for each definition. Prefer this over grep for \"where is X defined\" — it understands the language, not just the text.",
	}, self.findDefinition)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "find_references",
		Description: "Find where the symbol at a buffer location is referenced, using Emacs's xref backend. Put line/column on the identifier. Returns path:line: summary for each use site. Prefer this over grep for \"who calls X\" — it resolves the symbol semantically rather than matching text.",
	}, self.findReferences)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "buffer_diagnostics",
		Description: "List the diagnostics (errors, warnings, notes) Emacs already knows about for a buffer, from flycheck or flymake — the same problems shown in the buffer. Returns line:column: severity: message. Use it to see what a checker/LSP reports before and after your edits, instead of running an external build.",
	}, self.diagnostics)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "ask",
		Description: "Put a multiple-choice question to the user in Emacs and get their pick back. Emacs shows the choices in the minibuffer (completing-read) and this call blocks until the user selects one; the selected string is returned as the result. Use it whenever you would otherwise guess between concrete alternatives — offer the options and let the user decide.",
	}, self.ask)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "rename_symbol",
		Description: "Rename the symbol at a buffer location everywhere it is used, through the language server via the buffer's LSP client (eglot or lsp-mode). Put line/column on the identifier. The server computes the edit across all files, and the client applies it as for the user's own rename (with eglot, their eglot-confirm-server-edits setting decides whether they review it first). Prefer this over editing each use site by hand. Fails when no LSP client manages the buffer; fall back to find_references and manual edits then. Edits are left unsaved; the result lists the modified buffers — save_buffer them once reviewed.",
	}, self.rename)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "code_actions",
		Description: "List or apply the language server's code actions (quick fixes, organize imports, extract/inline refactorings, …) at a buffer location or over a line range, through the buffer's LSP client (eglot or lsp-mode). Without apply, returns one action per line: its title, then a tab and its [kind] and (preferred) annotations; repeated titles are numbered (\"Title <2>\"). With apply set to one of those titles, executes it as the client's own code-action command would. Applying asks the server for the actions again, so pass the same line, column, range and kind as the listing call: the numbering and the set of titles depend on them. Without a range, the request covers any diagnostics at line:column, so quick fixes for them are offered. Right after an edit, the buffer's diagnostics may still predate it and the quick fixes may be missing for a moment; if an expected fix is absent, list again after a short pause. Fails when no LSP client manages the buffer. Edits are left unsaved; the result lists the modified buffers.",
	}, self.codeActions)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "run_command",
		Description: "Run a shell command (build, tests, linters, …) from the session's working directory as an Emacs compilation, and wait for it to finish. The user watches it live in a *compilation:PROJECT* buffer with clickable errors (next-error), and the command is added to their compile history. Returns the exit status and the tail of the output; the buffer name is included so read_buffer can fetch the rest. Save modified buffers first (save_buffer) so the command sees your changes. Prefer this over a shell for anything the user would want to see.",
	}, self.runCommand)

	return server
}

type EmacsNotifyParams struct {
	Buf  string `json:"buf"`
	File string `json:"file"`
	// Region is the active selection at notify time, formatted as
	// "FILE:beg-end" plus the fenced snippet (see sidekick--region-context),
	// or empty when nothing was selected. Re-broadcast verbatim on /listen.
	Region string `json:"region,omitempty"`
}

func (self *EmacsMCPServer) UnmarshalNotifyJSONParams(data []byte) (any, error) {
	var r EmacsNotifyParams
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}

	return r, nil
}
