// Package lsp implements a minimal Language Server for .icg files: document
// synchronisation with diagnostics and completion.
package lsp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"ic10go/internal/ast"
	"ic10go/internal/builtin"
	"ic10go/internal/diag"
	"ic10go/internal/ic10asm"
	"ic10go/internal/lexer"
	"ic10go/internal/parser"
	"ic10go/internal/sema"
	"ic10go/internal/source"
	"ic10go/internal/version"
	"ic10go/pkg/ic10"
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

// Server is a single-connection LSP server.
type Server struct {
	docs map[string]string
	// langs maps a document URI to the language id the client reported, so a
	// native IC10 document opened without a .ic/.ic10 path (e.g. an untitled
	// buffer) is still classified as native.
	langs map[string]string
	zh    bool   // documentation language
	root  string // workspace root (filesystem path), for workspace symbols
	// libDirs are extra search roots for imports, from initializationOptions.
	libDirs []string
	// opts are the compile options forwarded by the client through
	// initializationOptions / workspace/didChangeConfiguration, so editor
	// diagnostics match compile/upload.
	opts ic10.Options
	// catalog is the embedded game tables plus the mod packs the client named in
	// initializationOptions.modPacks. Base() unless packs were loaded.
	catalog *builtin.Catalog
	// packLog holds what loadPacks wants to tell the user. It is flushed after
	// the initialize response: a server must not send notifications before it.
	packLog []string
	// importDiags maps a document URI to the imported-file URIs it last
	// published diagnostics for, so removed imports can be cleared.
	importDiags map[string]map[string]bool
}

// New returns a Server.
func New() *Server {
	return &Server{docs: map[string]string{}, langs: map[string]string{}, importDiags: map[string]map[string]bool{}, catalog: builtin.Base()}
}

// applyConfig parses initializationOptions / didChangeConfiguration settings
// (either flat or nested under "icg") into the server's compile options.
// Missing keys keep their previous value.
func (s *Server) applyConfig(raw json.RawMessage) {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return
	}
	if inner, ok := m["icg"]; ok {
		var sub map[string]json.RawMessage
		if json.Unmarshal(inner, &sub) == nil {
			m = sub
		}
	}
	getBool := func(key string, dst *bool) {
		if v, ok := m[key]; ok {
			var b bool
			if json.Unmarshal(v, &b) == nil {
				*dst = b
			}
		}
	}
	getInt := func(key string, dst *int) {
		if v, ok := m[key]; ok {
			var n int
			if json.Unmarshal(v, &n) == nil {
				*dst = n
			}
		}
	}
	getStrings := func(key string, dst *[]string) bool {
		if v, ok := m[key]; ok {
			var xs []string
			if json.Unmarshal(v, &xs) == nil {
				*dst = xs
			}
			return true
		}
		return false
	}
	var libDirs []string
	if getStrings("libDirs", &libDirs) {
		s.libDirs = libDirs
	}
	var modPacks []string
	if getStrings("modPacks", &modPacks) {
		s.loadPacks(modPacks)
	}
	if v, ok := m["dataLayout"]; ok {
		var layout string
		if json.Unmarshal(v, &layout) == nil {
			s.opts.DataLayout = layout
		}
	}
	if v, ok := m["dataAccess"]; ok {
		var access string
		if json.Unmarshal(v, &access) == nil {
			s.opts.DataAccessStack = access == "stack"
		}
	}
	getBool("stableIns", &s.opts.StableInsOrder)
	getBool("dynamicStack", &s.opts.DynamicStack)
	getInt("userStack", &s.opts.UserStackLimit)
	getBool("redundantDeviceWrites", &s.opts.RedundantDeviceWrites)
	getBool("mergeRenamedTails", &s.opts.MergeRenamedTails)
	getBool("extractSetup", &s.opts.ExtractSetup)
	getBool("autoTable", &s.opts.AutoTable)
	getBool("jumpTable", &s.opts.JumpTable)
	getBool("relJump", &s.opts.RelJump)
	getBool("legacyById", &s.opts.LegacyByID)
	getBool("fast", &s.opts.Fast)
	getBool("unsafe", &s.opts.Unsafe)
	getInt("maxLines", &s.opts.MaxLines)
	getInt("maxBytes", &s.opts.MaxBytes)
	getInt("maxLine", &s.opts.MaxLineLen)
}

// compileOpts returns the compile options shared by every LSP feature.
func (s *Server) compileOpts() ic10.Options {
	opts := s.opts
	opts.LibDirs = s.libDirs
	return opts
}

// didChangeConfiguration applies changed icg settings and re-publishes the
// diagnostics of every open document so they match the new compiler options.
func (s *Server) didChangeConfiguration(w *bufio.Writer, params json.RawMessage) {
	var p struct {
		Settings json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(params, &p); err != nil || len(p.Settings) == 0 {
		return
	}
	s.applyConfig(p.Settings)
	s.flushPackLog(w)
	uris := make([]string, 0, len(s.docs))
	for uri := range s.docs {
		uris = append(uris, uri)
	}
	sort.Strings(uris)
	for _, uri := range uris {
		s.publish(w, uri)
	}
}

// Run serves the connection until EOF or an exit notification.
func (s *Server) Run(r io.Reader, w io.Writer) error {
	reader := bufio.NewReader(r)
	writer := bufio.NewWriter(w)
	for {
		data, err := readMessage(reader)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		var msg message
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			var init struct {
				Locale     string `json:"locale"`
				RootURI    string `json:"rootUri"`
				RootPath   string `json:"rootPath"`
				Workspaces []struct {
					URI string `json:"uri"`
				} `json:"workspaceFolders"`
				InitializationOptions json.RawMessage `json:"initializationOptions"`
			}
			_ = json.Unmarshal(msg.Params, &init)
			s.zh = strings.HasPrefix(strings.ToLower(init.Locale), "zh")
			if len(init.InitializationOptions) > 0 {
				s.applyConfig(init.InitializationOptions)
			}
			switch {
			case len(init.Workspaces) > 0:
				s.root = fileURIToPath(init.Workspaces[0].URI)
			case init.RootURI != "":
				s.root = fileURIToPath(init.RootURI)
			default:
				s.root = init.RootPath
			}
			reply(writer, msg.ID, map[string]any{
				"capabilities": map[string]any{
					"textDocumentSync": map[string]any{
						"openClose": true,
						"change":    1, // full
					},
					"completionProvider": map[string]any{
						"triggerCharacters": []string{".", "\"", "/"},
						"resolveProvider":   true,
					},
					"documentFormattingProvider": true,
					"hoverProvider":              true,
					"definitionProvider":         true,
					"documentSymbolProvider":     true,
					"documentHighlightProvider":  true,
					"selectionRangeProvider":     true,
					"workspaceSymbolProvider":    true,
					"foldingRangeProvider":       true,
					"referencesProvider":         true,
					"renameProvider":             map[string]any{"prepareProvider": true},
					"codeActionProvider":         true,
					"codeLensProvider":           map[string]any{},
					"documentLinkProvider":       map[string]any{},
					"inlayHintProvider":          true,
					"colorProvider":              true,
					"signatureHelpProvider": map[string]any{
						"triggerCharacters": []string{"(", ","},
					},
					"semanticTokensProvider": map[string]any{
						"legend": map[string]any{
							"tokenTypes":     semanticTokenTypes,
							"tokenModifiers": []string{},
						},
						"full":  true,
						"range": true,
					},
				},
				"serverInfo": map[string]any{"name": "ic10c", "version": version.Short()},
			})
		case "initialized":
			s.flushPackLog(writer)
		case "shutdown":
			reply(writer, msg.ID, nil)
		case "exit":
			return nil
		case "textDocument/didOpen":
			s.didOpen(writer, msg.Params)
		case "textDocument/didChange":
			s.didChange(writer, msg.Params)
		case "textDocument/didClose":
			s.didClose(writer, msg.Params)
		case "textDocument/completion":
			s.completion(writer, msg.ID, msg.Params)
		case "textDocument/formatting":
			s.formatting(writer, msg.ID, msg.Params)
		case "textDocument/hover":
			s.hover(writer, msg.ID, msg.Params)
		case "textDocument/definition":
			s.definition(writer, msg.ID, msg.Params)
		case "textDocument/documentSymbol":
			s.documentSymbol(writer, msg.ID, msg.Params)
		case "textDocument/codeLens":
			s.codeLens(writer, msg.ID, msg.Params)
		case "textDocument/documentLink":
			s.documentLink(writer, msg.ID, msg.Params)
		case "textDocument/documentHighlight":
			s.documentHighlight(writer, msg.ID, msg.Params)
		case "textDocument/selectionRange":
			s.selectionRange(writer, msg.ID, msg.Params)
		case "workspace/symbol":
			s.workspaceSymbol(writer, msg.ID, msg.Params)
		case "textDocument/foldingRange":
			s.foldingRange(writer, msg.ID, msg.Params)
		case "textDocument/references":
			s.references(writer, msg.ID, msg.Params)
		case "textDocument/rename":
			s.rename(writer, msg.ID, msg.Params)
		case "textDocument/signatureHelp":
			s.signatureHelp(writer, msg.ID, msg.Params)
		case "textDocument/codeAction":
			s.codeAction(writer, msg.ID, msg.Params)
		case "textDocument/semanticTokens/full":
			s.semanticTokens(writer, msg.ID, msg.Params)
		case "textDocument/semanticTokens/range":
			s.semanticTokensRange(writer, msg.ID, msg.Params)
		case "textDocument/inlayHint":
			s.inlayHint(writer, msg.ID, msg.Params)
		case "textDocument/prepareRename":
			s.prepareRename(writer, msg.ID, msg.Params)
		case "completionItem/resolve":
			s.resolveCompletion(writer, msg.ID, msg.Params)
		case "textDocument/documentColor":
			s.documentColor(writer, msg.ID, msg.Params)
		case "textDocument/colorPresentation":
			s.colorPresentation(writer, msg.ID, msg.Params)
		case "ic10/prefabs":
			s.prefabTable(writer, msg.ID)
		case "workspace/didChangeConfiguration":
			s.didChangeConfiguration(writer, msg.Params)
		default:
			if len(msg.ID) > 0 && string(msg.ID) != "null" {
				replyError(writer, msg.ID, -32601, "method not found: "+msg.Method)
			}
		}
	}
}

type didOpenParams struct {
	TextDocument struct {
		URI        string `json:"uri"`
		LanguageID string `json:"languageId"`
		Text       string `json:"text"`
	} `json:"textDocument"`
}

type didChangeParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	ContentChanges []contentChange `json:"contentChanges"`
}

type contentChange struct {
	Range *lspRange `json:"range"`
	Text  string    `json:"text"`
}

type textDocumentOnlyParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
}

func (s *Server) didOpen(w *bufio.Writer, params json.RawMessage) {
	var p didOpenParams
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	s.docs[p.TextDocument.URI] = p.TextDocument.Text
	if p.TextDocument.LanguageID != "" {
		s.langs[p.TextDocument.URI] = p.TextDocument.LanguageID
	}
	s.publish(w, p.TextDocument.URI)
}

func (s *Server) didChange(w *bufio.Writer, params json.RawMessage) {
	var p didChangeParams
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	uri := p.TextDocument.URI
	text := s.docs[uri]
	for _, c := range p.ContentChanges {
		if c.Range == nil {
			text = c.Text
			continue
		}
		text = applyChange(text, *c.Range, c.Text)
	}
	s.docs[uri] = text
	s.publish(w, uri)
}

func (s *Server) didClose(w *bufio.Writer, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	delete(s.docs, p.TextDocument.URI)
	delete(s.langs, p.TextDocument.URI)
	notify(w, "textDocument/publishDiagnostics", map[string]any{
		"uri":         p.TextDocument.URI,
		"diagnostics": []any{},
	})
	// Also drop diagnostics this document published for its imports, unless the
	// imported file is open and maintains its own.
	for u := range s.importDiags[p.TextDocument.URI] {
		if _, open := s.docs[u]; open {
			continue
		}
		notify(w, "textDocument/publishDiagnostics", map[string]any{
			"uri":         u,
			"diagnostics": []lspDiagnostic{},
		})
	}
	delete(s.importDiags, p.TextDocument.URI)
}

// applyChange applies one LSP content change (incremental or full).
func applyChange(text string, r lspRange, replacement string) string {
	start := posToOffset(text, r.Start)
	end := posToOffset(text, r.End)
	if start < 0 || end > len(text) || start > end {
		return text
	}
	return text[:start] + replacement + text[end:]
}

// posToOffset converts an LSP position (0-based line, UTF-16 code unit column)
// to a byte offset in text.
func posToOffset(text string, pos lspPosition) int {
	offset := 0
	for line := 0; line < pos.Line; line++ {
		i := strings.IndexByte(text[offset:], '\n')
		if i < 0 {
			return len(text)
		}
		offset += i + 1
	}
	col := 0
	for offset < len(text) && text[offset] != '\n' && col < pos.Character {
		r, size := utf8.DecodeRuneInString(text[offset:])
		if r > 0xFFFF {
			col += 2
		} else {
			col++
		}
		offset += size
	}
	return offset
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

type lspDiagnostic struct {
	Range              lspRange      `json:"range"`
	Severity           int           `json:"severity"`
	Source             string        `json:"source"`
	Code               string        `json:"code,omitempty"`
	CodeDescription    *codeDesc     `json:"codeDescription,omitempty"`
	Tags               []int         `json:"tags,omitempty"`
	RelatedInformation []relatedInfo `json:"relatedInformation,omitempty"`
	Message            string        `json:"message"`
}

type codeDesc struct {
	Href string `json:"href"`
}

type relatedInfo struct {
	Location map[string]any `json:"location"`
	Message  string         `json:"message"`
}

// codeDocURL returns a documentation link for a stable diagnostic code.
func codeDocURL(code string) string {
	if code == "" {
		return ""
	}
	return "https://github.com/peterxm/ic10go/blob/main/docs/spec.md#" + code
}

// isIC10URI reports whether a document URI is a native IC10 file (.ic/.ic10).
func isIC10URI(uri string) bool {
	return strings.HasSuffix(uri, ".ic") || strings.HasSuffix(uri, ".ic10")
}

// native reports whether a document is native IC10. The client's language id is
// authoritative (an untitled buffer has no .ic/.ic10 suffix); the URI suffix is
// the fallback for clients that do not report one.
func (s *Server) native(uri string) bool {
	if lang, ok := s.langs[uri]; ok {
		return lang == "ic10"
	}
	return isIC10URI(uri)
}

func (s *Server) publish(w *bufio.Writer, uri string) {
	text, ok := s.docs[uri]
	if !ok {
		return
	}
	if s.native(uri) {
		// Native IC10 text: the tick/loop analysis runs on the text directly
		// (line N maps to itself).
		units := []tickUnit{{code: text, lineMap: identityLineMap(text)}}
		items := ic10Diagnostics(text)
		items = append(items, tickLoopList(units, uri, s.zh)...)
		items = append(items, tickDiagnostics(units, uri, s.zh)...)
		if items == nil {
			items = []lspDiagnostic{}
		}
		notify(w, "textDocument/publishDiagnostics", map[string]any{
			"uri":         uri,
			"diagnostics": items,
		})
		s.publishNativeStats(w, uri, text)
		return
	}
	// Follow imports relative to the document's directory so names from an
	// imported file resolve in the editor. A non-file URI (tests, buffers)
	// keeps the single-buffer behaviour.
	name := uri
	opts := s.compileOpts()
	if p := fileURIToPath(uri); p != "" {
		name = p
		opts.Imports = true
	}
	compiled, diags, err := ic10.CompileResult(name, []byte(text), opts)
	items := []lspDiagnostic{}
	// Diagnostics from an imported file carry their own Pos.File; publish each
	// group against its own URI, so an error in lib.icg is not drawn on main.icg.
	byFile := map[string][]lspDiagnostic{}
	for _, d := range diags.Diags {
		item := diagToLSP(d)
		if d.Pos.File != "" && d.Pos.File != name {
			u := fileURI(d.Pos.File)
			byFile[u] = append(byFile[u], item)
			continue
		}
		items = append(items, item)
	}
	if err != nil {
		items = append(items, lspDiagnostic{
			Range:    lspRange{},
			Severity: 1,
			Source:   "ic10c",
			Message:  err.Error(),
		})
	}
	// A worst-case tick overrun is informational, not an error: it only matters
	// when a loop is meant to finish within one tick.
	if err == nil && (diags == nil || !diags.HasErrors()) {
		units := compiledUnits(compiled)
		items = append(items, tickLoopList(units, uri, s.zh)...)
		items = append(items, tickDiagnostics(units, uri, s.zh)...)
	}
	notify(w, "textDocument/publishDiagnostics", map[string]any{
		"uri":         uri,
		"diagnostics": items,
	})
	for _, u := range sortedDiagKeys(byFile) {
		notify(w, "textDocument/publishDiagnostics", map[string]any{
			"uri":         u,
			"diagnostics": byFile[u],
		})
	}
	// Clear diagnostics for imports that were present before but are gone now.
	// An imported file that is itself open owns its diagnostics, so leave it be.
	current := make(map[string]bool, len(byFile))
	for u := range byFile {
		current[u] = true
	}
	for u := range s.importDiags[uri] {
		if current[u] {
			continue
		}
		if _, open := s.docs[u]; open {
			continue
		}
		notify(w, "textDocument/publishDiagnostics", map[string]any{
			"uri":         u,
			"diagnostics": []lspDiagnostic{},
		})
	}
	s.importDiags[uri] = current
	s.publishStats(w, uri, text, compiled, err, diags)
}

func severity(s int) int {
	switch s {
	case 0:
		return 1 // Error
	case 1:
		return 2 // Warning
	default:
		return 3 // Information
	}
}

type completionItem struct {
	Label         string         `json:"label"`
	Kind          int            `json:"kind"`
	Detail        string         `json:"detail,omitempty"`
	Documentation *markupContent `json:"documentation,omitempty"`
	TextEdit      *textEdit      `json:"textEdit,omitempty"`
	Data          any            `json:"data,omitempty"`
}

// textEdit replaces a range with newText (used for completions inside strings,
// where the default word range would not cover the typed prefix).
type textEdit struct {
	Range   lspRange `json:"range"`
	NewText string   `json:"newText"`
}

// ci builds a completion item (positional literals no longer compile with the
// documentation field).
func ci(label string, kind int, detail string) completionItem {
	return completionItem{Label: label, Kind: kind, Detail: detail}
}

type markupContent struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// attachDetail adds the builtin signature (detail) and a resolve payload to
// completion items. The full markdown documentation is filled in lazily by
// completionItem/resolve, keeping the initial list small.
func attachDetail(items []completionItem) []completionItem {
	for i := range items {
		data, _ := items[i].Data.(map[string]any)
		if data == nil {
			data = map[string]any{}
		}
		if _, ok := data["label"]; !ok {
			data["label"] = items[i].Label
		}
		items[i].Data = data
		// Native IC10 items keep their own signature (see resolveCompletion).
		if k, _ := data["kind"].(string); k == "ic10" {
			continue
		}
		if items[i].Detail == "batch IO" {
			if d, ok := builtin.BatchDocs[items[i].Label]; ok {
				items[i].Detail = d.Signature
			}
			continue
		}
		if items[i].Detail == "sorter stack" {
			if d, ok := builtin.SorterDocs[items[i].Label]; ok {
				items[i].Detail = d.Signature
			}
			continue
		}
		if items[i].Detail == "printer stack" {
			if d, ok := builtin.PrinterDocs[items[i].Label]; ok {
				items[i].Detail = d.Signature
			}
			continue
		}
		if d, ok := builtin.Docs[items[i].Label]; ok {
			items[i].Detail = d.Signature
		}
	}
	return items
}

// resolveCompletion fills in the documentation for a completion item.
func (s *Server) resolveCompletion(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var item completionItem
	if err := json.Unmarshal(params, &item); err != nil {
		reply(w, id, nil)
		return
	}
	label := item.Label
	kind := ""
	if m, ok := item.Data.(map[string]any); ok {
		if l, ok := m["label"].(string); ok {
			label = l
		}
		if k, ok := m["kind"].(string); ok {
			kind = k
		}
	}
	if kind == "ic10" {
		if ins, ok := builtin.IC10Instructions[strings.ToLower(label)]; ok {
			sig := strings.ToLower(label)
			if ins.Sig != "" {
				sig += " " + ins.Sig
			}
			item.Detail = sig
			item.Documentation = &markupContent{Kind: "markdown", Value: "```ic10\n" + sig + "\n```\n\n" + ins.Desc}
		}
		reply(w, id, item)
		return
	}
	switch {
	case hasDoc(builtin.Docs, label):
		d, _ := builtin.Docs[label]
		item.Detail = d.Signature
		item.Documentation = &markupContent{Kind: "markdown", Value: docText(d, s.zh)}
	case hasDoc(builtin.BatchDocs, label):
		d, _ := builtin.BatchDocs[label]
		item.Detail = d.Signature
		item.Documentation = &markupContent{Kind: "markdown", Value: docText(d, s.zh)}
	case hasDoc(builtin.SorterDocs, label):
		d, _ := builtin.SorterDocs[label]
		item.Detail = d.Signature
		item.Documentation = &markupContent{Kind: "markdown", Value: docText(d, s.zh)}
	case hasDoc(builtin.PrinterDocs, label):
		d, _ := builtin.PrinterDocs[label]
		item.Detail = d.Signature
		item.Documentation = &markupContent{Kind: "markdown", Value: docText(d, s.zh)}
	case hasDoc(builtin.KeywordDocs, label):
		d, _ := builtin.KeywordDocs[label]
		item.Documentation = &markupContent{Kind: "markdown", Value: docText(d, s.zh)}
	case hasDoc(builtin.LogicTypeDocs, label):
		d, _ := builtin.LogicTypeDocs[label]
		item.Documentation = &markupContent{Kind: "markdown", Value: docText(d, s.zh)}
	case isBareEnum(label):
		v, _ := bareEnumValue(label)
		item.Documentation = &markupContent{Kind: "markdown", Value: fmt.Sprintf("enum member `%s = %v`", label, v)}
	case isRawConst(label):
		item.Documentation = &markupContent{Kind: "markdown", Value: fmt.Sprintf("constant `%s = %v`", label, builtin.RawConstants[label])}
	case isBatchMode(label):
		item.Documentation = &markupContent{Kind: "markdown", Value: fmt.Sprintf("batch mode `%s = %v`", label, builtin.BatchModes[label])}
	case s.isPrefab(label):
		if e, ok := s.catalog.Prefab(label); ok {
			item.Documentation = &markupContent{Kind: "markdown", Value: s.prefabText(label, e)}
		}
	}
	reply(w, id, item)
}

func hasDoc(m map[string]builtin.Doc, key string) bool {
	_, ok := m[key]
	return ok
}

// ---------------------------------------------------------------------------
// Completion
// ---------------------------------------------------------------------------

func (s *Server) completion(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text := s.docs[p.TextDocument.URI]
	if s.native(p.TextDocument.URI) {
		reply(w, id, attachDetail(s.ic10CompletionItems(text, p.Position)))
		return
	}
	off := posToOffset(text, p.Position)
	if start, prefix, ok := importArgContext(text, off); ok {
		dir := s.root
		if path := fileURIToPath(p.TextDocument.URI); path != "" {
			dir = filepath.Dir(path)
		}
		reply(w, id, attachDetail(importPathItems(text, start, off, dir, prefix)))
		return
	}
	reply(w, id, attachDetail(s.completionItemsFor(text, p.Position)))
}

// importArgContext reports whether the cursor is inside the path of an
// `import "..."` declaration, returning the offset just after the opening quote
// and the path typed so far.
func importArgContext(text string, off int) (start int, prefix string, ok bool) {
	if off > len(text) {
		off = len(text)
	}
	lineStart := strings.LastIndexByte(text[:off], '\n') + 1
	line := text[lineStart:off]
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if !strings.HasPrefix(line[i:], "import") {
		return 0, "", false
	}
	i += len("import")
	if i >= len(line) || (line[i] != ' ' && line[i] != '\t') {
		return 0, "", false
	}
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] != '"' {
		return 0, "", false
	}
	prefix = line[i+1:]
	if strings.ContainsRune(prefix, '"') {
		return 0, "", false
	}
	return lineStart + i + 1, prefix, true
}

// importPathItems completes the path of an `import "..."` with the .icg files
// and subdirectories of dir (plus whatever subdirectory the prefix names).
func importPathItems(text string, start, off int, dir, prefix string) []completionItem {
	if dir == "" {
		return nil
	}
	sub := ""
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		sub = prefix[:i+1]
	}
	entries, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(sub)))
	if err != nil {
		return nil
	}
	rng := lspRange{Start: offsetToLSP(text, start), End: offsetToLSP(text, off)}
	var items []completionItem
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if e.IsDir() {
			label := sub + name + "/"
			items = append(items, completionItem{Label: label, Kind: 19, Detail: "directory",
				TextEdit: &textEdit{Range: rng, NewText: label}})
			continue
		}
		if !strings.HasSuffix(name, ".icg") {
			continue
		}
		label := sub + name
		items = append(items, completionItem{Label: label, Kind: 17, Detail: "import",
			TextEdit: &textEdit{Range: rng, NewText: label}})
	}
	sortItems(items)
	return items
}

// completionItemsFor returns context-aware completion items: after a device
// port it offers logic types, after "batch" the batch methods, after an enum
// name its members, and elsewhere keywords plus the document's own symbols.
func (s *Server) completionItemsFor(text string, pos lspPosition) []completionItem {
	off := posToOffset(text, pos)
	// Inside hash("…") / HASH("…") complete prefab names.
	if start, prefix, ok := hashArgContext(text, off); ok {
		return s.prefabItems(text, start, off, prefix)
	}
	i := off
	for i > 0 && isWordByte(text[i-1]) {
		i--
	}
	if i > 0 && text[i-1] == '.' {
		if i >= 2 && text[i-2] == ']' {
			return slotTypeItems()
		}
		if items, ok := s.trailingSelectorItems(text[:i-1]); ok {
			return items
		}
		j := i - 1
		for j > 0 && isWordByte(text[j-1]) {
			j--
		}
		recv := text[j : i-1]
		if items, ok := busSlotItems(text, recv); ok {
			return items
		}
		if items, ok := s.devicePropertyItems(recv); ok {
			return items
		}
		switch {
		case recv == "batch":
			return batchMethodItems()
		case recv == "sorter":
			return sorterMethodItems()
		case recv == "printer":
			return printerMethodItems()
		case isDevicePort(recv):
			return deviceMemberItems()
		case enumReceiver(recv):
			return enumItems(recv)
		default:
			return deviceMemberItems()
		}
	}
	if items, ok := s.argCompletionItems(text, off); ok {
		return items
	}
	items := baseCompletionItems()
	for _, r := range enumReceivers() {
		items = append(items, completionItem{Label: r, Kind: 9, Detail: "enum"})
	}
	items = append(items, batchMethodItems()...)
	items = append(items, documentSymbolsAt(text, off)...)
	return items
}

func baseCompletionItems() []completionItem {
	items := []completionItem{
		ci("const", 14, "declaration"), ci("data", 14, "data table"), ci("var", 14, "declaration"), ci("func", 3, "declaration"),
		ci("if", 14, ""), ci("else", 14, ""), ci("for", 14, ""), ci("switch", 14, ""),
		ci("case", 14, ""), ci("default", 14, ""), ci("break", 14, ""), ci("continue", 14, ""),
		ci("range", 14, "for range loop"),
		ci("return", 14, ""), ci("label", 14, ""), ci("goto", 14, ""), ci("call", 14, ""), ci("ret", 14, ""),
		ci("table", 14, "switch modifier"),
		ci("true", 12, ""), ci("false", 12, ""), ci("nan", 12, ""), ci("pinf", 12, ""), ci("ninf", 12, ""),
		ci("d0", 6, "device"), ci("d1", 6, "device"), ci("d2", 6, "device"),
		ci("d3", 6, "device"), ci("d4", 6, "device"), ci("d5", 6, "device"), ci("db", 6, "device"),
		ci("batch", 9, "batch IO"),
		ci("sorter", 9, "sorter stack"),
		ci("printer", 9, "printer stack"),
		ci("read", 3, "runtime logic type"),
		ci("write", 3, "runtime logic type"),
		ci("readDev", 3, "runtime device + logic type"),
		ci("writeDev", 3, "runtime device + logic type"),
		ci("readById", 3, "device by ReferenceId"),
		ci("writeById", 3, "device by ReferenceId"),
		ci("readDevSlot", 3, "runtime device port slot"),
		ci("writeDevSlot", 3, "runtime device port slot"),
		ci("readByIdSlot", 3, "device by ReferenceId slot"),
		ci("writeByIdSlot", 3, "device by ReferenceId slot"),
		ci("isLoadValid", 3, "condition only"),
		ci("isStoreValid", 3, "condition only"),
		ci("hash", 3, "compile-time CRC-32"), ci("str", 3, "display string"), ci("raw", 3, "verbatim operand"),
		ci("jump", 3, "computed jump"), ci("jumpRel", 3, "computed relative jump"), ci("ireg", 3, "indirect register"), ci("setIreg", 3, "indirect register"),
		ci("ra", 6, "special register"), ci("sp", 6, "special register"),
	}
	for name := range builtin.BatchModes {
		items = append(items, completionItem{Label: name, Kind: 21, Detail: "batch mode"})
	}
	for name := range builtin.Funcs {
		items = append(items, completionItem{Label: name, Kind: 3, Detail: "builtin"})
	}
	for name := range builtin.LogicTypes {
		items = append(items, completionItem{Label: name, Kind: 21, Detail: "logic type"})
	}
	for name := range builtin.SlotTypes {
		items = append(items, completionItem{Label: name, Kind: 21, Detail: "slot type"})
	}
	// Bare game enum members (Equals / Greater / Less / NotEquals) and numeric
	// constants (pi / deg2rad / ...) are valid identifiers on their own.
	for name := range builtin.EnumConstants {
		if !strings.Contains(name, ".") {
			items = append(items, completionItem{Label: name, Kind: 21, Detail: "enum"})
		}
	}
	for name := range builtin.RawConstants {
		items = append(items, completionItem{Label: name, Kind: 21, Detail: "constant"})
	}
	return items
}

// deviceMemberItems completes a device selector: its logic types plus the two
// indexed accessors the language has but does not otherwise advertise — a slot
// (`dev.slot[i].Logic`, `ls/ss`) and a network channel
// (`dev.channel[conn][ch]`, `l/s dev:conn ChannelN`). Without these, a device
// only ever suggests `Channel0`..`Channel7` and the `[..][..]` form is invisible.
func deviceMemberItems() []completionItem {
	items := logicTypeItems()
	items = append(items,
		ci("channel", 21, "network channel: dev.channel[conn][ch] (l/s dev:conn ChannelN)"),
		ci("slot", 21, "slot accessor: dev.slot[i].Logic"),
	)
	sortItems(items)
	return items
}

func logicTypeItems() []completionItem {
	var items []completionItem
	for name := range builtin.LogicTypes {
		items = append(items, completionItem{Label: name, Kind: 21, Detail: "logic type"})
	}
	sortItems(items)
	return items
}

// devicePropertyItems completes a logic-capable prefab's own properties when the
// scan knows it, so `all(StructureVolumePump).` offers what that pump accepts
// instead of the whole vocabulary.
func (s *Server) devicePropertyItems(prefab string) ([]completionItem, bool) {
	d, ok := s.catalog.Device(prefab)
	if !ok || len(d.Properties) == 0 {
		return nil, false
	}
	items := make([]completionItem, 0, len(d.Properties))
	for _, p := range d.Properties {
		switch {
		case p.Read && p.Write:
			items = append(items, ci(p.Name, 21, "logic type · rw"))
		case p.Read:
			items = append(items, ci(p.Name, 21, "logic type · r"))
		case p.Write:
			items = append(items, ci(p.Name, 21, "logic type · w"))
		}
	}
	sortItems(items)
	return items, true
}

// trailingSelectorItems completes after a selector written as `all(Name).`. The
// text before the dot is scanned for the call; a bare word receiver is left to
// the ordinary path.
func (s *Server) trailingSelectorItems(before string) ([]completionItem, bool) {
	name, ok := trailingAllSelector(before)
	if !ok {
		return nil, false
	}
	return s.devicePropertyItems(name)
}

// trailingAllSelector reports whether s ends with `all(Name)` and returns Name.
func trailingAllSelector(s string) (string, bool) {
	s = strings.TrimRight(s, " \t")
	if !strings.HasSuffix(s, ")") {
		return "", false
	}
	depth := 0
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case ')':
			depth++
		case '(':
			depth--
			if depth != 0 {
				continue
			}
			head := strings.TrimRight(s[:i], " \t")
			if !strings.HasSuffix(head, "all") {
				return "", false
			}
			// `all` must be a word of its own, not the tail of a longer name.
			if len(head) > 3 && isWordByte(head[len(head)-4]) {
				return "", false
			}
			name := strings.TrimSpace(s[i+1 : len(s)-1])
			if name == "" || strings.ContainsAny(name, "(),\"") {
				return "", false
			}
			return name, true
		}
	}
	return "", false
}

func slotTypeItems() []completionItem {
	var items []completionItem
	for name := range builtin.SlotTypes {
		items = append(items, completionItem{Label: name, Kind: 21, Detail: "slot type"})
	}
	sortItems(items)
	return items
}

// busSlotItems completes `Bus.slot` with the slots declared on that bus.
func busSlotItems(text, recv string) ([]completionItem, bool) {
	tree := parseText(text)
	if tree == nil {
		return nil, false
	}
	for _, d := range flatDecls(tree.Decls) {
		bus, ok := d.(*ast.BusDecl)
		if !ok || bus.Name.Name != recv {
			continue
		}
		items := make([]completionItem, 0, len(bus.Slots))
		for _, s := range bus.Slots {
			items = append(items, completionItem{Label: s.Name.Name, Kind: 21, Detail: "bus slot"})
		}
		sortItems(items)
		return items, true
	}
	return nil, false
}

func batchMethodItems() []completionItem {
	names := []string{"read", "readName", "readSlot", "readNameSlot", "write", "writeName", "writeSlot"}
	items := make([]completionItem, 0, len(names))
	for _, n := range names {
		items = append(items, completionItem{Label: n, Kind: 3, Detail: "batch IO"})
	}
	return items
}

func sorterMethodItems() []completionItem {
	names := []string{"filterPrefabHash", "filterPrefabHashNotEquals", "filterSortingClass",
		"filterSlotType", "filterQuantity", "limitNextExecutionByCount"}
	items := make([]completionItem, 0, len(names))
	for _, n := range names {
		items = append(items, completionItem{Label: n, Kind: 3, Detail: "sorter stack"})
	}
	return items
}

func printerMethodItems() []completionItem {
	names := []string{"none", "stackPointer", "executeRecipe", "waitUntilNextValid",
		"jumpIfNextInvalid", "jumpToAddress", "deviceSetLock", "ejectReagent",
		"ejectAllReagents", "missingRecipeReagent"}
	items := make([]completionItem, 0, len(names))
	for _, n := range names {
		items = append(items, completionItem{Label: n, Kind: 3, Detail: "printer stack"})
	}
	return items
}

func enumReceivers() []string {
	seen := map[string]bool{}
	var out []string
	for k := range builtin.EnumConstants {
		if i := strings.IndexByte(k, '.'); i > 0 {
			r := k[:i]
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	// LogicType members are modelled separately from EnumConstants.
	if !seen["LogicType"] {
		out = append(out, "LogicType")
	}
	sort.Strings(out)
	return out
}

func enumReceiver(s string) bool {
	if s == "LogicType" {
		return true
	}
	for k := range builtin.EnumConstants {
		if strings.HasPrefix(k, s+".") {
			return true
		}
	}
	return false
}

func enumItems(recv string) []completionItem {
	var items []completionItem
	if recv == "LogicType" {
		for name := range builtin.LogicTypeIDs {
			items = append(items, completionItem{Label: name, Kind: 21, Detail: "logic type"})
		}
		sortItems(items)
		return items
	}
	for k := range builtin.EnumConstants {
		if member, ok := strings.CutPrefix(k, recv+"."); ok {
			items = append(items, completionItem{Label: member, Kind: 21, Detail: "enum"})
		}
	}
	sortItems(items)
	return items
}

// bareEnumValue returns the value of a bare (undotted) game enum constant such
// as the sorter CONDOP names (Equals / Greater / Less / NotEquals).
func bareEnumValue(name string) (float64, bool) {
	if strings.Contains(name, ".") {
		return 0, false
	}
	v, ok := builtin.EnumConstants[name]
	return v, ok
}

func isBareEnum(name string) bool {
	_, ok := bareEnumValue(name)
	return ok
}

func isRawConst(name string) bool {
	_, ok := builtin.RawConstants[name]
	return ok
}

func isBatchMode(name string) bool {
	_, ok := builtin.BatchModes[name]
	return ok
}

func (s *Server) isPrefab(name string) bool {
	_, ok := s.catalog.Prefab(name)
	return ok
}

// hashArgContext reports whether off is inside the string argument of a
// hash("…") / HASH("…") call, returning the string content start offset and the
// typed prefix.
func hashArgContext(text string, off int) (int, string, bool) {
	j := off - 1
	for j >= 0 && text[j] != '"' && text[j] != '\n' {
		j--
	}
	if j < 0 || text[j] != '"' {
		return 0, "", false
	}
	start := j + 1
	k := j - 1
	for k >= 0 && (text[k] == ' ' || text[k] == '\t') {
		k--
	}
	if k < 0 || text[k] != '(' {
		return 0, "", false
	}
	k--
	for k >= 0 && (text[k] == ' ' || text[k] == '\t') {
		k--
	}
	end := k + 1
	for k >= 0 && isWordByte(text[k]) {
		k--
	}
	if fn := text[k+1 : end]; fn != "hash" && fn != "HASH" {
		return 0, "", false
	}
	return start, text[start:off], true
}

// prefabItems completes prefab names inside a hash("…") string, replacing the
// typed prefix via a text edit (the default word range is empty in a string).
func (s *Server) prefabItems(text string, contentStart, off int, prefix string) []completionItem {
	rng := lspRange{Start: offsetToLSP(text, contentStart), End: offsetToLSP(text, off)}
	lp := strings.ToLower(prefix)
	items := make([]completionItem, 0, 32)
	s.catalog.EachPrefab(func(name string, e builtin.PrefabEntry) {
		if lp != "" &&
			!strings.Contains(strings.ToLower(name), lp) &&
			!strings.Contains(strings.ToLower(e.Title), lp) {
			return
		}
		items = append(items, completionItem{
			Label:    name,
			Kind:     21,
			Detail:   prefabDetail(e),
			TextEdit: &textEdit{Range: rng, NewText: name},
			Data:     map[string]any{"label": name},
		})
	})
	sortItems(items)
	return items
}

// prefabDetail is a completion item's detail line: the title, plus the pack a
// mod prefab came from.
func prefabDetail(e builtin.PrefabEntry) string {
	if e.Source.IsGame() {
		return e.Title
	}
	return e.Title + " · " + e.Source.Name
}

// callParams maps a call target to the kind of completion offered at each
// argument position. Unknown kinds ("value" / "name" / "index") fall back to
// the generic completion list.
var callParams = map[string][]string{
	"batch.read":         {"prefab", "logic", "mode"},
	"batch.readName":     {"prefab", "name", "logic", "mode"},
	"batch.readSlot":     {"prefab", "index", "logic", "mode"},
	"batch.readNameSlot": {"prefab", "name", "index", "logic", "mode"},
	"batch.write":        {"prefab", "logic", "value"},
	"batch.writeName":    {"prefab", "name", "logic", "value"},
	"batch.writeSlot":    {"prefab", "index", "logic", "value"},

	"sorter.filterPrefabHash":          {"prefab"},
	"sorter.filterPrefabHashNotEquals": {"prefab"},
	"printer.executeRecipe":            {"value", "prefab"},
	"printer.ejectReagent":             {"prefab"},
	"printer.missingRecipeReagent":     {"value", "prefab"},

	"rmap":        {"value", "prefab"},
	"readReagent": {"value", "value", "prefab"},

	"read":      {"value", "logic"},
	"write":     {"value", "logic", "value"},
	"readById":  {"value", "logic"},
	"writeById": {"value", "logic", "value"},
	"readDev":   {"value", "logic"},
	"writeDev":  {"value", "logic", "value"},

	"readDevSlot":  {"value", "value", "slot"},
	"writeDevSlot": {"value", "value", "slot", "value"},

	"readByIdSlot":  {"value", "value", "slot"},
	"writeByIdSlot": {"value", "value", "slot", "value"},
}

// argCompletionItems returns context-specific completions when off sits at a
// known call argument (batch.*, sorter/printer hash builders, hash builtins).
func (s *Server) argCompletionItems(text string, off int) ([]completionItem, bool) {
	callee, argIndex, argStart, ok := callContext(text, off)
	if !ok {
		return nil, false
	}
	kinds, ok := callParams[callee]
	if !ok || argIndex < 0 || argIndex >= len(kinds) {
		return nil, false
	}
	switch kinds[argIndex] {
	case "prefab":
		return s.prefabArgItems(text, argStart, off), true
	case "logic":
		return quotedArgItems(text, argStart, off, logicTypeNames(), "logic type"), true
	case "mode":
		return quotedArgItems(text, argStart, off, batchModeNames(), "batch mode"), true
	case "slot":
		return bareArgItems(text, argStart, off, slotTypeNames(), "slot type"), true
	}
	return nil, false
}

// prefabArgItems completes prefab names at a call argument, inserting
// hash("Name") so the compiler folds it to a CRC-32 constant.
func (s *Server) prefabArgItems(text string, argStart, off int) []completionItem {
	start, end := wordOffsetsAt(text, off)
	if start < argStart {
		start = argStart
	}
	rng := lspRange{Start: offsetToLSP(text, start), End: offsetToLSP(text, end)}
	return s.prefabEditItems(rng, strings.ToLower(text[start:off]), false)
}

// prefabEditItems builds prefab completions replacing rng with hash("…") (or
// HASH("…") for native IC10).
func (s *Server) prefabEditItems(rng lspRange, lp string, upper bool) []completionItem {
	items := make([]completionItem, 0, 64)
	s.catalog.EachPrefab(func(name string, e builtin.PrefabEntry) {
		if lp != "" &&
			!strings.Contains(strings.ToLower(name), lp) &&
			!strings.Contains(strings.ToLower(e.Title), lp) {
			return
		}
		newText := fmt.Sprintf("hash(%q)", name)
		if upper {
			newText = fmt.Sprintf("HASH(%q)", name)
		}
		items = append(items, completionItem{
			Label:    name,
			Kind:     21,
			Detail:   prefabDetail(e),
			TextEdit: &textEdit{Range: rng, NewText: newText},
			Data:     map[string]any{"label": name},
		})
	})
	sortItems(items)
	return items
}

// quotedArgItems completes identifier-valued arguments (logic types, batch
// modes). A bare position inserts a quoted string; an already-open string
// literal is filled in place.
func quotedArgItems(text string, argStart, off int, names []string, detail string) []completionItem {
	inStr, contentStart := argStringState(text, argStart, off)
	start, end := wordOffsetsAt(text, off)
	if inStr {
		start, end = contentStart, off
	} else if start < argStart {
		start = argStart
	}
	return nameEditItems(text, start, end, off, names, detail, !inStr)
}

// bareArgItems completes identifier-valued arguments inserted without quotes
// (slot types, native IC10 operands).
func bareArgItems(text string, argStart, off int, names []string, detail string) []completionItem {
	start, end := wordOffsetsAt(text, off)
	if start < argStart {
		start = argStart
	}
	return nameEditItems(text, start, end, off, names, detail, false)
}

// nameEditItems builds a completion list over names, replacing text[start:end].
func nameEditItems(text string, start, end, off int, names []string, detail string, quoted bool) []completionItem {
	if start > off {
		start = off
	}
	if end < off {
		end = off
	}
	rng := lspRange{Start: offsetToLSP(text, start), End: offsetToLSP(text, end)}
	prefix := strings.ToLower(text[start:off])
	items := make([]completionItem, 0, len(names))
	for _, name := range names {
		if prefix != "" && !strings.Contains(strings.ToLower(name), prefix) {
			continue
		}
		newText := name
		if quoted {
			newText = strconv.Quote(name)
		}
		items = append(items, completionItem{
			Label:    name,
			Kind:     21,
			Detail:   detail,
			TextEdit: &textEdit{Range: rng, NewText: newText},
			Data:     map[string]any{"label": name},
		})
	}
	sortItems(items)
	return items
}

// wordOffsetsAt returns the byte range of the word under off.
func wordOffsetsAt(text string, off int) (int, int) {
	start := off
	for start > 0 && isWordByte(text[start-1]) {
		start--
	}
	end := off
	for end < len(text) && isWordByte(text[end]) {
		end++
	}
	return start, end
}

// argStringState reports whether off sits inside an unterminated string started
// within the current argument, returning the content start offset.
func argStringState(text string, argStart, off int) (bool, int) {
	n := 0
	last := -1
	for i := argStart; i < off && i < len(text); i++ {
		if text[i] == '"' {
			n++
			last = i
		}
	}
	if n%2 == 1 {
		return true, last + 1
	}
	return false, 0
}

func logicTypeNames() []string { return sortedKeys(builtin.LogicTypes) }

func slotTypeNames() []string { return sortedKeys(builtin.SlotTypes) }

func batchModeNames() []string {
	out := make([]string, 0, len(builtin.BatchModes))
	for k := range builtin.BatchModes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// prefabHashAt parses a numeric prefab hash at pos (decimal or $hex, with an
// optional leading '-'), normalised to its unsigned 32-bit form.
func prefabHashAt(text string, pos lspPosition) (uint32, bool) {
	word, start := wordAtOffset(text, pos)
	if word == "" {
		return 0, false
	}
	neg := start > 0 && text[start-1] == '-'
	var v uint64
	var err error
	if start > 0 && text[start-1] == '$' {
		v, err = strconv.ParseUint(word, 16, 64)
	} else {
		v, err = strconv.ParseUint(word, 10, 64)
	}
	if err != nil {
		return 0, false
	}
	if neg {
		v = uint64(-int64(v))
	}
	return uint32(v), true
}

func (s *Server) prefabText(name string, e builtin.PrefabEntry) string {
	h := int32(builtin.Hash(name))
	note := ""
	if !e.Source.IsGame() {
		if s.zh {
			note = fmt.Sprintf("\n\n来自 mod 包 `%s` —— 社区 wiki 没有它的页面", e.Source.Name)
		} else {
			note = fmt.Sprintf("\n\nfrom the mod pack `%s`; the community wiki has no page for it", e.Source.Name)
		}
	}
	if s.zh {
		return fmt.Sprintf("预制体 `%s`（%s）= `%d`\n\n`hash(\"%s\")`%s", name, e.Title, h, name, note)
	}
	return fmt.Sprintf("prefab `%s` (%s) = `%d`\n\n`hash(\"%s\")`%s", name, e.Title, h, name, note)
}

// prefabHoverAt returns hover text for a prefab name or numeric prefab hash.
func (s *Server) prefabHoverAt(text string, pos lspPosition) string {
	if word, _ := wordAtOffset(text, pos); word != "" {
		if e, ok := s.catalog.Prefab(word); ok {
			return s.prefabText(word, e)
		}
	}
	if h, ok := prefabHashAt(text, pos); ok {
		if name, ok := s.catalog.PrefabName(h); ok {
			if e, ok := s.catalog.Prefab(name); ok {
				return s.prefabText(name, e)
			}
		}
	}
	return ""
}

// prefabTable replies with every known prefab hash mapped to its name and
// title. Editors use it to label numeric device logic values (PrefabHash /
// NameHash / OccupantHash) with the prefab they refer to.
func (s *Server) prefabTable(w *bufio.Writer, id json.RawMessage) {
	type entry struct {
		Name  string `json:"name"`
		Title string `json:"title"`
	}
	out := make(map[string]entry, s.catalog.Len())
	s.catalog.EachPrefab(func(name string, e builtin.PrefabEntry) {
		out[strconv.FormatUint(uint64(builtin.Hash(name)), 10)] = entry{Name: name, Title: prefabDetail(e)}
	})
	reply(w, id, map[string]any{"prefabs": out})
}

// loadPacks merges the client's mod packs into the catalog. A broken pack is a
// log line, not a failed startup: the game tables still work, and leaving the
// editor half-initialized would be worse.
func (s *Server) loadPacks(specs []string) {
	base := builtin.Base()
	if len(specs) == 0 {
		s.catalog = base
		return
	}
	packs := make([]*builtin.Pack, 0, len(specs))
	for _, spec := range specs {
		p, err := builtin.LoadPackSpec(spec)
		if err != nil {
			s.packLog = append(s.packLog, "ic10go: "+err.Error())
			continue
		}
		packs = append(packs, p)
	}
	s.catalog = base.WithPacks(packs...)
	if n := s.catalog.ModPrefabs(); n > 0 {
		s.packLog = append(s.packLog, fmt.Sprintf("ic10go: +%d mod prefabs, +%d mod devices from %d pack(s)",
			n, s.catalog.ModDevices(), len(packs)))
	}
	for _, warn := range s.catalog.Warnings() {
		s.packLog = append(s.packLog, "ic10go: "+warn)
	}
}

// flushPackLog reports what loadPacks found. It runs on the "initialized"
// notification, after the client has the initialize response.
func (s *Server) flushPackLog(w *bufio.Writer) {
	for _, line := range s.packLog {
		s.logMessage(w, line)
	}
	s.packLog = nil
}

// logMessage sends a window/logMessage notification (type 3 = info). The client
// shows it in its output channel; nothing here is a diagnostic.
func (s *Server) logMessage(w *bufio.Writer, text string) {
	notify(w, "window/logMessage", map[string]any{"type": 3, "message": text})
}

// busSlotHoverAt describes a bus name or a `Bus.slot` access.
func (s *Server) busSlotHoverAt(text string, pos lspPosition) string {
	word, _ := wordAtOffset(text, pos)
	if word == "" {
		return ""
	}
	tree := parseText(text)
	if tree == nil {
		return ""
	}
	for _, d := range flatDecls(tree.Decls) {
		bus, ok := d.(*ast.BusDecl)
		if !ok || bus.Name.Name != word {
			continue
		}
		var slots []string
		for _, sl := range bus.Slots {
			slots = append(slots, sl.Name.Name)
		}
		if s.zh {
			return fmt.Sprintf("总线 `%s`（%d 槽）：%s", bus.Name.Name, len(bus.Slots), strings.Join(slots, " / "))
		}
		return fmt.Sprintf("bus `%s` (%d slots): %s", bus.Name.Name, len(bus.Slots), strings.Join(slots, " / "))
	}
	if recv, member := enumMemberAt(text, pos); recv != "" {
		for _, d := range flatDecls(tree.Decls) {
			bus, ok := d.(*ast.BusDecl)
			if !ok || bus.Name.Name != recv {
				continue
			}
			for i, sl := range bus.Slots {
				if sl.Name.Name != member {
					continue
				}
				if s.zh {
					return fmt.Sprintf("总线槽位 `%s.%s` = `Channel%d`", recv, member, i)
				}
				return fmt.Sprintf("bus slot `%s.%s` = `Channel%d`", recv, member, i)
			}
		}
	}
	return ""
}

func isDevicePort(s string) bool {
	if s == "db" {
		return true
	}
	return len(s) == 2 && s[0] == 'd' && s[1] >= '0' && s[1] <= '5'
}

func sortItems(items []completionItem) {
	sort.Slice(items, func(i, j int) bool { return items[i].Label < items[j].Label })
}

// documentSymbols collects the user-defined functions, constants, variables and
// labels of a document for completion.
func documentSymbolsAt(text string, off int) []completionItem {
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	tree := parser.Parse(file, toks, diags)
	if tree == nil {
		return nil
	}
	decls := declsAtOffset(tree, off)
	var items []completionItem
	seen := map[string]bool{}
	add := func(n string, kind int, detail string) {
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		items = append(items, completionItem{Label: n, Kind: kind, Detail: detail})
	}
	for _, d := range decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			add(d.Name.Name, 3, "function")
		case *ast.ConstDecl:
			add(d.Name.Name, 21, "constant")
		case *ast.DataDecl:
			add(d.Name.Name, 21, "data table")
		case *ast.VarDecl:
			add(d.Name.Name, 6, "variable")
		}
	}
	for _, d := range decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Body != nil {
			collectStmtSymbols(f.Body.List, add)
		}
	}
	return items
}

func collectStmtSymbols(stmts []ast.Stmt, add func(string, int, string)) {
	for _, s := range stmts {
		switch s := s.(type) {
		case *ast.DeclStmt:
			switch d := s.Decl.(type) {
			case *ast.VarDecl:
				add(d.Name.Name, 6, "variable")
			case *ast.ConstDecl:
				add(d.Name.Name, 21, "constant")
			}
		case *ast.AssignStmt:
			if id, ok := s.Lhs.(*ast.Ident); ok {
				add(id.Name, 6, "variable")
			}
		case *ast.LabelStmt:
			add(s.Name.Name, 2, "label")
		case *ast.IfStmt:
			if s.Init != nil {
				collectStmtSymbols([]ast.Stmt{s.Init}, add)
			}
			if s.Then != nil {
				collectStmtSymbols(s.Then.List, add)
			}
			switch e := s.Else.(type) {
			case *ast.BlockStmt:
				collectStmtSymbols(e.List, add)
			case *ast.IfStmt:
				collectStmtSymbols([]ast.Stmt{e}, add)
			}
		case *ast.ForStmt:
			if s.Body != nil {
				collectStmtSymbols(s.Body.List, add)
			}
		case *ast.RangeStmt:
			if s.Body != nil {
				collectStmtSymbols(s.Body.List, add)
			}
		case *ast.SwitchStmt:
			if s.Init != nil {
				collectStmtSymbols([]ast.Stmt{s.Init}, add)
			}
			for _, c := range s.Cases {
				collectStmtSymbols(c.Body, add)
			}
		case *ast.BlockStmt:
			collectStmtSymbols(s.List, add)
		}
	}
}

// ---------------------------------------------------------------------------
// Formatting / hover / definition
// ---------------------------------------------------------------------------

type textDocumentParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Position lspPosition `json:"position"`
}

func (s *Server) formatting(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text, ok := s.docs[p.TextDocument.URI]
	if !ok {
		reply(w, id, []any{})
		return
	}
	var out string
	if s.native(p.TextDocument.URI) {
		out = ic10asm.FormatAligned(text)
	} else {
		formatted, diags, err := ic10.Format(p.TextDocument.URI, []byte(text))
		if diags.HasErrors() || err != nil {
			reply(w, id, []any{})
			return
		}
		out = formatted
	}
	reply(w, id, []any{map[string]any{
		"range":   lspRange{Start: lspPosition{0, 0}, End: endPosition(text)},
		"newText": out,
	}})
}

func (s *Server) hover(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, nil)
		return
	}
	text := s.docs[p.TextDocument.URI]
	if s.native(p.TextDocument.URI) {
		if content := s.ic10Hover(text, p.Position); content != "" {
			reply(w, id, map[string]any{
				"contents": map[string]any{"kind": "markdown", "value": content},
			})
			return
		}
		reply(w, id, nil)
		return
	}
	if rel, ok := importPathAt(text, p.Position); ok {
		dir := ""
		if name := fileURIToPath(p.TextDocument.URI); name != "" {
			dir = filepath.Dir(name)
		}
		var content string
		if resolved := s.resolveImport(rel, dir); resolved != "" {
			if s.zh {
				content = "导入：`" + filepath.ToSlash(resolved) + "`"
			} else {
				content = "Imports `" + filepath.ToSlash(resolved) + "`"
			}
		} else if s.zh {
			content = "找不到导入文件：`" + rel + "`"
		} else {
			content = "Cannot find import `" + rel + "`"
		}
		reply(w, id, map[string]any{
			"contents": map[string]any{"kind": "markdown", "value": content},
		})
		return
	}
	if recv, member := enumMemberAt(text, p.Position); recv != "" {
		if content := s.enumMemberHover(recv, member); content != "" {
			reply(w, id, map[string]any{
				"contents": map[string]any{"kind": "markdown", "value": content},
			})
			return
		}
	}
	if content := s.busSlotHoverAt(text, p.Position); content != "" {
		reply(w, id, map[string]any{
			"contents": map[string]any{"kind": "markdown", "value": content},
		})
		return
	}
	if content := s.prefabHoverAt(text, p.Position); content != "" {
		reply(w, id, map[string]any{
			"contents": map[string]any{"kind": "markdown", "value": content},
		})
		return
	}
	word, start := wordAtOffset(text, p.Position)
	content := s.hoverFor(text, word)
	if t := exprTypeAt(text, word, start); t != sema.Any {
		if content != "" {
			content += "\n\n"
		}
		if s.zh {
			content += "类型: `" + t.String() + "`"
		} else {
			content += "type: `" + t.String() + "`"
		}
	}
	if content == "" {
		reply(w, id, nil)
		return
	}
	reply(w, id, map[string]any{
		"contents": map[string]any{"kind": "markdown", "value": content},
	})
}

// exprTypeAt returns the static type of the identifier named word starting at
// byte offset start, if the type checker resolved it.
func exprTypeAt(text, word string, start int) sema.Type {
	if word == "" {
		return sema.Any
	}
	tree := parseText(text)
	if tree == nil {
		return sema.Any
	}
	info := sema.Check(tree, &diag.Bag{})
	for id, t := range info.VarTypes {
		if id.Name == word && id.Pos().Offset == start {
			return t
		}
	}
	return sema.Any
}

func (s *Server) definition(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, nil)
		return
	}
	uri := p.TextDocument.URI
	text := s.docs[uri]
	word := wordAt(text, p.Position)
	if word == "" {
		reply(w, id, nil)
		return
	}
	if loc := findDefinition(uri, text, word); loc != nil {
		reply(w, id, loc)
		return
	}
	// Not declared here: look in the files this one imports.
	if name := fileURIToPath(uri); name != "" {
		for _, f := range s.collectImports(name, text, map[string]bool{}) {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			if loc := findDefinition(fileURI(f), string(data), word); loc != nil {
				reply(w, id, loc)
				return
			}
		}
	}
	reply(w, id, nil)
}

// collectImports returns the files a document imports, following chains and
// skipping cycles. Paths are resolved like the compiler's imports: relative to
// the importing file, with an implied .icg, then in the configured library dirs.
func (s *Server) collectImports(name, text string, seen map[string]bool) []string {
	if abs, err := filepath.Abs(name); err == nil {
		seen[abs] = true
	}
	dir := filepath.Dir(name)
	var out []string
	for _, rel := range importPathsIn(text) {
		p := s.resolveImport(rel, dir)
		if p == "" {
			continue
		}
		abs, _ := filepath.Abs(p)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, p)
		if data, err := os.ReadFile(p); err == nil {
			out = append(out, s.collectImports(p, string(data), seen)...)
		}
	}
	return out
}

// importPathsIn returns the paths of the top-level `import "..."` declarations.
func importPathsIn(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "import") {
			continue
		}
		t = strings.TrimSpace(strings.TrimPrefix(t, "import"))
		if len(t) < 2 || t[0] != '"' {
			continue
		}
		if i := strings.IndexByte(t[1:], '"'); i >= 0 {
			out = append(out, t[1:1+i])
		}
	}
	return out
}

// resolveImport finds an import's file: absolute as given, then relative to the
// importing file (with an implied .icg), then in the library dirs.
func (s *Server) resolveImport(name, dir string) string {
	candidates := []string{name}
	if filepath.Ext(name) == "" {
		candidates = append(candidates, name+".icg")
	}
	var roots []string
	switch {
	case filepath.IsAbs(name):
		roots = append(roots, "")
	case dir != "":
		roots = append(roots, dir)
	}
	roots = append(roots, s.libDirs...)

	for _, root := range roots {
		for _, c := range candidates {
			p := c
			if root != "" {
				p = filepath.Join(root, c)
			}
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p
			}
		}
	}
	return ""
}

func endPosition(text string) lspPosition {
	lines := strings.Split(text, "\n")
	return lspPosition{Line: len(lines) - 1, Character: len(lines[len(lines)-1])}
}

func wordAt(text string, pos lspPosition) string {
	w, _ := wordAtOffset(text, pos)
	return w
}

// wordAtOffset returns the word under pos and its starting byte offset.
func wordAtOffset(text string, pos lspPosition) (string, int) {
	off := posToOffset(text, pos)
	start := off
	for start > 0 && isWordByte(text[start-1]) {
		start--
	}
	end := off
	for end < len(text) && isWordByte(text[end]) {
		end++
	}
	return text[start:end], start
}

func isWordByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// docText renders a Doc as markdown in the requested language.
func docText(d builtin.Doc, zh bool) string {
	desc := d.EN
	if zh {
		desc = d.ZH
	}
	if d.Signature != "" {
		return "```icg\n" + d.Signature + "\n```\n\n" + desc
	}
	return desc
}

// enumMemberAt returns the enum receiver and member when pos sits on a member
// access such as `Color.Purple`.
func enumMemberAt(text string, pos lspPosition) (string, string) {
	off := posToOffset(text, pos)
	start := off
	for start > 0 && isWordByte(text[start-1]) {
		start--
	}
	end := off
	for end < len(text) && isWordByte(text[end]) {
		end++
	}
	if start == 0 || text[start-1] != '.' {
		return "", ""
	}
	member := text[start:end]
	j := start - 1
	rEnd := j
	for j > 0 && isWordByte(text[j-1]) {
		j--
	}
	recv := text[j:rEnd]
	if recv == "" || member == "" {
		return "", ""
	}
	return recv, member
}

// enumMemberHover renders `Receiver.Member = value` plus any documented text.
func (s *Server) enumMemberHover(recv, member string) string {
	key := recv + "." + member
	v, ok := builtin.EnumConstants[key]
	if !ok {
		return ""
	}
	var b strings.Builder
	b.WriteString("```icg\n")
	b.WriteString(key)
	b.WriteString(" = ")
	b.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
	b.WriteString("\n```")
	if d, ok := builtin.EnumMemberDocs[key]; ok {
		b.WriteString("\n\n")
		b.WriteString(pickLang(d, s.zh))
	} else if d, ok := builtin.EnumDocs[recv]; ok {
		b.WriteString("\n\n")
		b.WriteString(pickLang(d, s.zh))
	}
	return b.String()
}

func pickLang(d builtin.Doc, zh bool) string {
	if zh {
		return d.ZH
	}
	return d.EN
}

func (s *Server) hoverFor(text, word string) string {
	if dev := deviceAliasOf(text, word); dev != "" {
		if s.zh {
			return "设备别名 `" + word + "` = `" + dev + "`"
		}
		return "device alias `" + word + "` = `" + dev + "`"
	}
	if d, ok := builtin.Docs[word]; ok {
		return docText(d, s.zh)
	}
	if d, ok := builtin.BatchDocs[word]; ok {
		return docText(d, s.zh)
	}
	if d, ok := builtin.SorterDocs[word]; ok {
		return docText(d, s.zh)
	}
	if d, ok := builtin.PrinterDocs[word]; ok {
		return docText(d, s.zh)
	}
	if d, ok := builtin.KeywordDocs[word]; ok {
		return docText(d, s.zh)
	}
	if d, ok := builtin.LogicTypeDocs[word]; ok {
		return docText(d, s.zh)
	}
	if v, ok := bareEnumValue(word); ok {
		if s.zh {
			return fmt.Sprintf("枚举成员 `%s = %v`", word, v)
		}
		return fmt.Sprintf("enum member `%s = %v`", word, v)
	}
	if v, ok := builtin.RawConstants[word]; ok {
		if s.zh {
			return fmt.Sprintf("常量 `%s = %v`", word, v)
		}
		return fmt.Sprintf("constant `%s = %v`", word, v)
	}
	if v, ok := builtin.BatchModes[word]; ok {
		if s.zh {
			return fmt.Sprintf("批量模式 `%s = %v`", word, v)
		}
		return fmt.Sprintf("batch mode `%s = %v`", word, v)
	}
	switch word {
	case "true", "false", "nan", "pinf", "ninf":
		return "literal `" + word + "`"
	}
	if word == "db" || isDevicePort(word) {
		if s.zh {
			return "设备端口 `" + word + "`"
		}
		return "device port `" + word + "`"
	}
	if builtin.LogicTypes[word] {
		if s.zh {
			return "logic type `" + word + "`（设备逻辑属性）"
		}
		return "logic type `" + word + "` (device property)"
	}
	if builtin.SlotTypes[word] {
		if s.zh {
			return "slot type `" + word + "`（槽位属性）"
		}
		return "slot type `" + word + "` (slot property)"
	}
	return ""
}

func findDefinition(uri, text, word string) any {
	if word == "" {
		return nil
	}
	for i, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if hasDecl(trimmed, "func ", word) || hasDecl(trimmed, "const ", word) ||
			hasDecl(trimmed, "var ", word) {
			return location(uri, i, line, word)
		}
		if strings.HasPrefix(trimmed, "label "+word+":") {
			return location(uri, i, line, word)
		}
		if strings.Contains(line, word+" :=") {
			return location(uri, i, line, word)
		}
	}
	return nil
}

func hasDecl(line, prefix, word string) bool {
	rest, ok := strings.CutPrefix(line, prefix)
	if !ok || !strings.HasPrefix(rest, word) {
		return false
	}
	return len(rest) == len(word) || !isWordByte(rest[len(word)])
}

func location(uri string, lineIdx int, line, word string) any {
	col := strings.Index(line, word)
	if col < 0 {
		col = 0
	}
	start := utf16Len(line[:col])
	return map[string]any{
		"uri": uri,
		"range": lspRange{
			Start: lspPosition{lineIdx, start},
			End:   lspPosition{lineIdx, start + utf16Len(word)},
		},
	}
}

// ---------------------------------------------------------------------------
// JSON-RPC framing
// ---------------------------------------------------------------------------

// fileURIToPath converts a file:// URI to a filesystem path.
func fileURIToPath(uri string) string {
	if uri == "" {
		return ""
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p := u.Path
	if p == "" {
		p = u.Opaque
	}
	if decoded, err := url.PathUnescape(p); err == nil {
		p = decoded
	}
	return p
}

// fileURI is the inverse of fileURIToPath: a filesystem path as a file:// URI.
func fileURI(path string) string {
	if path == "" {
		return ""
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}

// diagToLSP converts a compiler diagnostic to its LSP form.
func diagToLSP(d diag.Diagnostic) lspDiagnostic {
	line := d.Pos.Line - 1
	if line < 0 {
		line = 0
	}
	ch := d.Pos.Col - 1
	if ch < 0 {
		ch = 0
	}
	end := lspPosition{line, ch}
	if d.End.IsValid() {
		el := d.End.Line - 1
		if el < 0 {
			el = 0
		}
		ec := d.End.Col - 1
		if ec < 0 {
			ec = 0
		}
		end = lspPosition{el, ec}
	}
	item := lspDiagnostic{
		Range:    lspRange{Start: lspPosition{line, ch}, End: end},
		Severity: severity(int(d.Severity)),
		Source:   "ic10c",
		Code:     d.Code,
		Message:  d.Msg,
	}
	if u := codeDocURL(d.Code); u != "" {
		item.CodeDescription = &codeDesc{Href: u}
	}
	return item
}

// sortedDiagKeys returns a map's keys in sorted order, for deterministic output.
func sortedDiagKeys(m map[string][]lspDiagnostic) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func readMessage(r *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if strings.HasPrefix(strings.ToLower(line), "content-length:") {
			v := strings.TrimSpace(line[len("content-length:"):])
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("lsp: bad content-length %q", v)
			}
			length = n
		}
	}
	if length < 0 {
		return nil, fmt.Errorf("lsp: missing content-length")
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func send(w *bufio.Writer, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(data))
	w.Write(data)
	w.Flush()
}

func reply(w *bufio.Writer, id json.RawMessage, result any) {
	// Always include "result" (even when null): clients match responses by id
	// and some rely on the field being present.
	send(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func replyError(w *bufio.Writer, id json.RawMessage, code int, msg string) {
	send(w, response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}})
}

func notify(w *bufio.Writer, method string, params any) {
	send(w, notification{JSONRPC: "2.0", Method: method, Params: params})
}
