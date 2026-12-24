package lsp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"ic10go/internal/ast"
	"ic10go/internal/builtin"
	"ic10go/internal/diag"
	"ic10go/internal/lexer"
	"ic10go/internal/parser"
	"ic10go/internal/sema"
	"ic10go/internal/source"
	"ic10go/internal/tick"
	"ic10go/internal/token"
	"ic10go/pkg/ic10"
)

// offsetToLSP converts a byte offset to a 0-based line / UTF-16 column position.
func offsetToLSP(text string, offset int) lspPosition {
	if offset > len(text) {
		offset = len(text)
	}
	line := strings.Count(text[:offset], "\n")
	lineStart := strings.LastIndexByte(text[:offset], '\n') + 1
	return lspPosition{Line: line, Character: utf16Len(text[lineStart:offset])}
}

func parseText(text string) *ast.File {
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	return parser.Parse(file, toks, diags)
}

// flatDecls expands `chip` blocks so editor features see chip-local functions,
// constants and data tables as well as the shared top-level ones.
func flatDecls(decls []ast.Decl) []ast.Decl {
	var out []ast.Decl
	for _, d := range decls {
		if ch, ok := d.(*ast.ChipDecl); ok {
			out = append(out, flatDecls(ch.Decls)...)
			continue
		}
		out = append(out, d)
	}
	return out
}

// busNamesIn returns the names declared with `bus`, so the editor can classify
// bus accesses (`Display.slot`) as namespaces.
func busNamesIn(text string) map[string]bool {
	tree := parseText(text)
	if tree == nil {
		return nil
	}
	var out map[string]bool
	for _, d := range flatDecls(tree.Decls) {
		if bus, ok := d.(*ast.BusDecl); ok {
			if out == nil {
				out = map[string]bool{}
			}
			out[bus.Name.Name] = true
		}
	}
	return out
}

// declsAtOffset returns the declarations visible at off: the shared top-level
// ones plus, when off is inside a chip, that chip's own declarations (so other
// chips' locals are not offered).
func declsAtOffset(tree *ast.File, off int) []ast.Decl {
	common := make([]ast.Decl, 0, len(tree.Decls))
	for _, d := range tree.Decls {
		if _, ok := d.(*ast.ChipDecl); !ok {
			common = append(common, d)
		}
	}
	for i, d := range tree.Decls {
		ch, ok := d.(*ast.ChipDecl)
		if !ok {
			continue
		}
		end := 1 << 30
		if i+1 < len(tree.Decls) {
			end = tree.Decls[i+1].Pos().Offset
		}
		if off >= ch.Pos().Offset && off < end {
			out := make([]ast.Decl, 0, len(common)+len(ch.Decls))
			out = append(out, common...)
			return append(out, ch.Decls...)
		}
	}
	return common
}

func matchBrace(text string, open int) int {
	depth := 0
	for i := open; i < len(text); i++ {
		switch text[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(text)
}

// ---------------------------------------------------------------------------
// Document symbols
// ---------------------------------------------------------------------------

type documentSymbol struct {
	Name           string           `json:"name"`
	Kind           int              `json:"kind"`
	Range          lspRange         `json:"range"`
	SelectionRange lspRange         `json:"selectionRange"`
	Children       []documentSymbol `json:"children,omitempty"`
}

func (s *Server) documentSymbol(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	reply(w, id, documentSymbolsFor(s.docs[p.TextDocument.URI]))
}

// codeLens offers a "Compile to IC10" action above every function.
func (s *Server) codeLens(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text := s.docs[p.TextDocument.URI]
	var out []any
	for _, sym := range documentSymbolsFor(text) {
		if sym.Kind != 12 { // Function
			continue
		}
		out = append(out, map[string]any{
			"range": sym.SelectionRange,
			"command": map[string]any{
				"title":   "Compile to IC10",
				"command": "icg.compile",
			},
		})
	}
	reply(w, id, out)
}

// documentLink links function calls and data-table references to the line of
// their declaration in the same document.
func (s *Server) documentLink(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	links := documentLinksFor(p.TextDocument.URI, s.docs[p.TextDocument.URI])
	links = append(links, s.prefabLinksFor(s.docs[p.TextDocument.URI])...)
	links = append(links, s.importLinksFor(p.TextDocument.URI, s.docs[p.TextDocument.URI])...)
	reply(w, id, links)
}

// importLinksFor links each `import "path"` to the file it resolves to, so the
// editor can open it.
func (s *Server) importLinksFor(uri, text string) []any {
	dir := "."
	if name := fileURIToPath(uri); name != "" {
		dir = filepath.Dir(name)
	}
	var out []any
	idx := 0
	for {
		i := strings.Index(text[idx:], "import")
		if i < 0 {
			break
		}
		p := idx + i
		idx = p + len("import")
		// Only a top-level `import` (only whitespace before it on the line).
		lineStart := strings.LastIndexByte(text[:p], '\n') + 1
		if strings.TrimSpace(text[lineStart:p]) != "" {
			continue
		}
		q := idx
		for q < len(text) && (text[q] == ' ' || text[q] == '\t') {
			q++
		}
		if q >= len(text) || text[q] != '"' {
			continue
		}
		contentStart := q + 1
		end := strings.IndexByte(text[contentStart:], '"')
		if end < 0 {
			break
		}
		idx = contentStart + end
		rel := text[contentStart : contentStart+end]
		resolved := s.resolveImport(rel, dir)
		if resolved == "" {
			continue
		}
		out = append(out, map[string]any{
			"range":  lspRange{Start: offsetToLSP(text, contentStart), End: offsetToLSP(text, contentStart+end)},
			"target": fileURI(resolved),
		})
	}
	return out
}

// importPathAt returns the import path when pos is inside the quotes of an
// `import "..."` declaration.
func importPathAt(text string, pos lspPosition) (string, bool) {
	off := posToOffset(text, pos)
	lineStart := strings.LastIndexByte(text[:off], '\n') + 1
	lineEnd := len(text)
	if i := strings.IndexByte(text[off:], '\n'); i >= 0 {
		lineEnd = off + i
	}
	line := text[lineStart:lineEnd]
	if !strings.HasPrefix(strings.TrimSpace(line), "import") {
		return "", false
	}
	q := strings.IndexByte(line, '"')
	if q < 0 {
		return "", false
	}
	e := strings.IndexByte(line[q+1:], '"')
	if e < 0 {
		return "", false
	}
	inner, innerEnd := q+1, q+1+e
	col := off - lineStart
	if col < inner || col > innerEnd {
		return "", false
	}
	return line[inner:innerEnd], true
}

// wikiURL links a prefab display title to a community-wiki search.
func wikiURL(title string) string {
	return "https://stationeers-wiki.com/index.php?search=" + url.QueryEscape(title)
}

// prefabLinksFor links prefab names inside hash("…") / HASH("…") and numeric
// prefab hashes to the community wiki. Only names the table carries get a link:
// the tables are the game's (tools/import-devices drops third-party prefabs), so
// a mod's prefab has no entry and therefore no link.
func (s *Server) prefabLinksFor(text string) []any {
	var out []any
	for _, fn := range []string{`hash("`, `HASH("`} {
		idx := 0
		for {
			i := strings.Index(text[idx:], fn)
			if i < 0 {
				break
			}
			contentStart := idx + i + len(fn)
			end := strings.IndexByte(text[contentStart:], '"')
			if end < 0 {
				break
			}
			name := text[contentStart : contentStart+end]
			idx = contentStart + end
			e, ok := s.catalog.Prefab(name)
			if !ok || !e.Source.IsGame() {
				continue
			}
			start := offsetToLSP(text, contentStart)
			stop := offsetToLSP(text, contentStart+end)
			out = append(out, map[string]any{
				"range":  lspRange{Start: start, End: stop},
				"target": wikiURL(e.Title),
			})
		}
	}
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	for _, t := range lexer.Tokenize(file, diags) {
		if t.Kind != token.Number {
			continue
		}
		h, ok := parseNumToken(t.Text)
		if !ok {
			continue
		}
		name, ok := s.catalog.PrefabName(h)
		if !ok {
			continue
		}
		e, ok := s.catalog.Prefab(name)
		if !ok || !e.Source.IsGame() {
			continue
		}
		start := offsetToLSP(text, t.Pos.Offset)
		end := lspPosition{Line: start.Line, Character: start.Character + utf16Len(t.Text)}
		out = append(out, map[string]any{
			"range":  lspRange{Start: start, End: end},
			"target": wikiURL(e.Title),
		})
	}
	return out
}

// parseNumToken parses an IC10 numeric literal (decimal / $hex / %binary) into
// its unsigned 32-bit form.
func parseNumToken(s string) (uint32, bool) {
	var v uint64
	var err error
	switch {
	case strings.HasPrefix(s, "$"):
		v, err = strconv.ParseUint(s[1:], 16, 64)
	case strings.HasPrefix(s, "%"):
		v, err = strconv.ParseUint(strings.ReplaceAll(s[1:], "_", ""), 2, 64)
	default:
		v, err = strconv.ParseUint(s, 10, 64)
	}
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

func documentLinksFor(uri, text string) []any {
	tree := parseText(text)
	if tree == nil {
		return nil
	}
	decls := map[string]int{} // name -> 0-based declaration line
	for _, d := range flatDecls(tree.Decls) {
		switch d := d.(type) {
		case *ast.FuncDecl:
			decls[d.Name.Name] = d.Name.Pos().Line - 1
		case *ast.DataDecl:
			decls[d.Name.Name] = d.Name.Pos().Line - 1
		}
	}
	if len(decls) == 0 {
		return nil
	}
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	var out []any
	for i, t := range toks {
		if t.Kind != token.Ident {
			continue
		}
		if i > 0 && (toks[i-1].Kind == token.Dot || toks[i-1].Kind == token.Func || toks[i-1].Kind == token.Data) {
			continue
		}
		line, ok := decls[t.Text]
		if !ok {
			continue
		}
		isCall := i+1 < len(toks) && toks[i+1].Kind == token.LParen
		isIndex := i+1 < len(toks) && toks[i+1].Kind == token.LBracket
		if !isCall && !isIndex {
			continue
		}
		start := offsetToLSP(text, t.Pos.Offset)
		end := lspPosition{Line: start.Line, Character: start.Character + utf16Len(t.Text)}
		out = append(out, map[string]any{
			"range":  lspRange{Start: start, End: end},
			"target": fmt.Sprintf("%s#L%d", uri, line+1),
		})
	}
	return out
}

func documentSymbolsFor(text string) []documentSymbol {
	tree := parseText(text)
	if tree == nil {
		return nil
	}
	var out []documentSymbol
	for _, d := range flatDecls(tree.Decls) {
		switch d := d.(type) {
		case *ast.FuncDecl:
			sym := documentSymbol{
				Name:           d.Name.Name,
				Kind:           12, // Function
				Range:          funcRange(text, d),
				SelectionRange: nameRange(text, d.Name.Name, d.Name.Pos().Offset),
			}
			if d.Body != nil {
				sym.Children = localSymbols(text, d.Body.List)
			}
			out = append(out, sym)
		case *ast.ConstDecl:
			out = append(out, documentSymbol{Name: d.Name.Name, Kind: 14, Range: lineRange(text, d.Pos().Offset), SelectionRange: nameRange(text, d.Name.Name, d.Name.Pos().Offset)})
		case *ast.VarDecl:
			out = append(out, documentSymbol{Name: d.Name.Name, Kind: 13, Range: lineRange(text, d.Pos().Offset), SelectionRange: nameRange(text, d.Name.Name, d.Name.Pos().Offset)})
		}
	}
	return out
}

func localSymbols(text string, stmts []ast.Stmt) []documentSymbol {
	var out []documentSymbol
	for _, st := range stmts {
		switch st := st.(type) {
		case *ast.DeclStmt:
			switch d := st.Decl.(type) {
			case *ast.VarDecl:
				out = append(out, documentSymbol{Name: d.Name.Name, Kind: 13, Range: lineRange(text, d.Pos().Offset), SelectionRange: nameRange(text, d.Name.Name, d.Name.Pos().Offset)})
			case *ast.ConstDecl:
				out = append(out, documentSymbol{Name: d.Name.Name, Kind: 14, Range: lineRange(text, d.Pos().Offset), SelectionRange: nameRange(text, d.Name.Name, d.Name.Pos().Offset)})
			}
		case *ast.AssignStmt:
			if id, ok := st.Lhs.(*ast.Ident); ok && st.Op == token.Define {
				out = append(out, documentSymbol{Name: id.Name, Kind: 13, Range: lineRange(text, id.Pos().Offset), SelectionRange: nameRange(text, id.Name, id.Pos().Offset)})
			}
		case *ast.LabelStmt:
			out = append(out, documentSymbol{Name: st.Name.Name, Kind: 20, Range: lineRange(text, st.Name.Pos().Offset), SelectionRange: nameRange(text, st.Name.Name, st.Name.Pos().Offset)})
		case *ast.IfStmt:
			if st.Init != nil {
				out = append(out, localSymbols(text, []ast.Stmt{st.Init})...)
			}
			if st.Then != nil {
				out = append(out, localSymbols(text, st.Then.List)...)
			}
			switch e := st.Else.(type) {
			case *ast.BlockStmt:
				out = append(out, localSymbols(text, e.List)...)
			case *ast.IfStmt:
				out = append(out, localSymbols(text, []ast.Stmt{e})...)
			}
		case *ast.ForStmt:
			if st.Body != nil {
				out = append(out, localSymbols(text, st.Body.List)...)
			}
		case *ast.RangeStmt:
			if st.Body != nil {
				out = append(out, localSymbols(text, st.Body.List)...)
			}
		case *ast.SwitchStmt:
			if st.Init != nil {
				out = append(out, localSymbols(text, []ast.Stmt{st.Init})...)
			}
			for _, c := range st.Cases {
				out = append(out, localSymbols(text, c.Body)...)
			}
		case *ast.BlockStmt:
			out = append(out, localSymbols(text, st.List)...)
		}
	}
	return out
}

func funcRange(text string, d *ast.FuncDecl) lspRange {
	start := offsetToLSP(text, d.Pos().Offset)
	end := start
	if d.Body != nil {
		end = offsetToLSP(text, matchBrace(text, d.Body.Pos().Offset))
	}
	return lspRange{Start: start, End: end}
}

func nameRange(text, name string, offset int) lspRange {
	start := offsetToLSP(text, offset)
	return lspRange{Start: start, End: lspPosition{Line: start.Line, Character: start.Character + utf16Len(name)}}
}

func lineRange(text string, offset int) lspRange {
	start := offsetToLSP(text, offset)
	lineStart := strings.LastIndexByte(text[:offset], '\n') + 1
	lineEnd := len(text)
	if i := strings.IndexByte(text[offset:], '\n'); i >= 0 {
		lineEnd = offset + i
	}
	_ = lineStart
	return lspRange{Start: start, End: offsetToLSP(text, lineEnd)}
}

// ---------------------------------------------------------------------------
// Folding ranges
// ---------------------------------------------------------------------------

type foldingRange struct {
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Kind      string `json:"kind,omitempty"`
}

func (s *Server) foldingRange(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	reply(w, id, foldingRangesFor(s.docs[p.TextDocument.URI]))
}

func foldingRangesFor(text string) []foldingRange {
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	var out []foldingRange
	var stack []token.Token
	for i, t := range toks {
		switch t.Kind {
		case token.LBrace:
			stack = append(stack, t)
		case token.LParen:
			// Only fold const (...) blocks, not expression parentheses.
			if i > 0 && toks[i-1].Kind == token.Const {
				stack = append(stack, t)
			}
		case token.RBrace, token.RParen:
			if len(stack) == 0 {
				continue
			}
			open := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if open.Kind == token.LBrace && t.Kind != token.RBrace {
				continue
			}
			if open.Kind == token.LParen && t.Kind != token.RParen {
				continue
			}
			start := open.Pos.Line - 1
			end := t.Pos.Line - 1
			if end > start+1 {
				out = append(out, foldingRange{StartLine: start, EndLine: end, Kind: "region"})
			}
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// References / rename
// ---------------------------------------------------------------------------

func (s *Server) references(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position lspPosition `json:"position"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text := s.docs[p.TextDocument.URI]
	word := wordAt(text, p.Position)
	if word == "" {
		reply(w, id, []any{})
		return
	}
	var locs []any
	for _, r := range identifierRanges(text, word) {
		locs = append(locs, map[string]any{"uri": p.TextDocument.URI, "range": r})
	}
	reply(w, id, locs)
}

// documentHighlight highlights every occurrence of the identifier under the
// cursor in the current document.
func (s *Server) documentHighlight(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position lspPosition `json:"position"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text := s.docs[p.TextDocument.URI]
	word := wordAt(text, p.Position)
	if word == "" {
		reply(w, id, []any{})
		return
	}
	var out []any
	for _, r := range identifierRanges(text, word) {
		out = append(out, map[string]any{"range": r, "kind": 1}) // Text
	}
	reply(w, id, out)
}

// selectionRange expands the selection from the identifier under the cursor out
// to the line, enclosing braces and the whole document.
func (s *Server) selectionRange(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Positions []lspPosition `json:"positions"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text := s.docs[p.TextDocument.URI]
	out := make([]any, 0, len(p.Positions))
	for _, pos := range p.Positions {
		out = append(out, selectionRangeFor(text, pos))
	}
	reply(w, id, out)
}

func selectionRangeFor(text string, pos lspPosition) any {
	off := posToOffset(text, pos)
	if off > len(text) {
		off = len(text)
	}
	var ranges []lspRange

	// Identifier under the cursor.
	start, end := off, off
	for start > 0 && isWordByte(text[start-1]) {
		start--
	}
	for end < len(text) && isWordByte(text[end]) {
		end++
	}
	if end > start {
		ranges = append(ranges, lspRange{offsetToLSP(text, start), offsetToLSP(text, end)})
	}

	// Whole line.
	lineStart := strings.LastIndexByte(text[:off], '\n') + 1
	lineEnd := len(text)
	if i := strings.IndexByte(text[off:], '\n'); i >= 0 {
		lineEnd = off + i
	}
	if lineEnd > lineStart {
		ranges = append(ranges, lspRange{offsetToLSP(text, lineStart), offsetToLSP(text, lineEnd)})
	}

	// Enclosing brace pairs, innermost first.
	ranges = append(ranges, enclosingBraceRanges(text, off)...)

	// Whole document.
	ranges = append(ranges, lspRange{offsetToLSP(text, 0), offsetToLSP(text, len(text))})

	// Build the parent chain: ranges[0] is the innermost, its parent the next.
	var node any
	for i := len(ranges) - 1; i >= 0; i-- {
		n := map[string]any{"range": ranges[i]}
		if node != nil {
			n["parent"] = node
		}
		node = n
	}
	return node
}

// enclosingBraceRanges returns the `{...}` spans containing off, innermost
// first.
func enclosingBraceRanges(text string, off int) []lspRange {
	var stack []int
	var out []lspRange
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '{':
			stack = append(stack, i)
		case '}':
			if len(stack) == 0 {
				continue
			}
			open := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if open <= off && off <= i {
				out = append(out, lspRange{offsetToLSP(text, open), offsetToLSP(text, i+1)})
			}
		}
	}
	return out
}

// workspaceSymbol searches the symbols of every open document.
func (s *Server) workspaceSymbol(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(params, &p)
	query := strings.ToLower(p.Query)
	var out []any
	seen := map[string]bool{}
	collect := func(uri, text string) {
		if seen[uri] {
			return
		}
		seen[uri] = true
		for _, sym := range documentSymbolsFor(text) {
			if query != "" && !strings.Contains(strings.ToLower(sym.Name), query) {
				continue
			}
			out = append(out, map[string]any{
				"name": sym.Name,
				"kind": sym.Kind,
				"location": map[string]any{
					"uri":   uri,
					"range": sym.SelectionRange,
				},
			})
		}
	}
	for uri, text := range s.docs {
		if strings.HasSuffix(uri, ".icg") {
			collect(uri, text)
		}
	}
	if s.root != "" {
		_ = filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".icg") {
				return nil
			}
			if strings.Contains(p, string(filepath.Separator)+".") {
				return nil
			}
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				return nil
			}
			collect("file://"+filepath.ToSlash(p), string(data))
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].(map[string]any)["name"].(string) < out[j].(map[string]any)["name"].(string)
	})
	reply(w, id, out)
}

func identifierRanges(text, word string) []lspRange {
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	var out []lspRange
	for i, t := range toks {
		if t.Kind != token.Ident || t.Text != word {
			continue
		}
		if i > 0 && toks[i-1].Kind == token.Dot {
			continue // member access, not a variable reference
		}
		start := offsetToLSP(text, t.Pos.Offset)
		out = append(out, lspRange{Start: start, End: lspPosition{Line: start.Line, Character: start.Character + utf16Len(word)}})
	}
	return out
}

func (s *Server) rename(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position lspPosition `json:"position"`
		NewName  string      `json:"newName"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, nil)
		return
	}
	if !validIdentifier(p.NewName) {
		replyError(w, id, -32602, "invalid identifier: "+p.NewName)
		return
	}
	text := s.docs[p.TextDocument.URI]
	word := wordAt(text, p.Position)
	if word == "" {
		reply(w, id, nil)
		return
	}
	var edits []any
	for _, r := range identifierRanges(text, word) {
		edits = append(edits, map[string]any{"range": r, "newText": p.NewName})
	}
	if len(edits) == 0 {
		reply(w, id, nil)
		return
	}
	reply(w, id, map[string]any{
		"changes": map[string]any{p.TextDocument.URI: edits},
	})
}

func validIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return token.Lookup(s) == token.Ident
}

// prepareRename validates that the position names a renamable identifier and
// returns its range plus placeholder.
func (s *Server) prepareRename(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, nil)
		return
	}
	text := s.docs[p.TextDocument.URI]
	word := wordAt(text, p.Position)
	if !validIdentifier(word) || len(identifierRanges(text, word)) == 0 {
		reply(w, id, nil)
		return
	}
	reply(w, id, map[string]any{
		"range":       wordRangeAt(text, p.Position),
		"placeholder": word,
	})
}

// wordRangeAt returns the range of the word under pos.
func wordRangeAt(text string, pos lspPosition) lspRange {
	off := posToOffset(text, pos)
	start := off
	for start > 0 && isWordByte(text[start-1]) {
		start--
	}
	end := off
	for end < len(text) && isWordByte(text[end]) {
		end++
	}
	return lspRange{Start: offsetToLSP(text, start), End: offsetToLSP(text, end)}
}

// ---------------------------------------------------------------------------
// Signature help
// ---------------------------------------------------------------------------

func (s *Server) signatureHelp(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, nil)
		return
	}
	text := s.docs[p.TextDocument.URI]
	reply(w, id, signatureHelpFor(text, p.Position))
}

// callContext locates the innermost call enclosing off. It returns the callee
// name (qualified as "batch.writeName" / "sorter.x" / "printer.x" when the call
// is a method), the 0-based argument index and the byte offset where that
// argument starts.
func callContext(text string, off int) (string, int, int, bool) {
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)

	// Find the innermost unmatched '(' before the cursor.
	depth := 0
	open := -1
	for i := len(toks) - 1; i >= 0; i-- {
		if toks[i].Pos.Offset >= off {
			continue
		}
		switch toks[i].Kind {
		case token.RParen:
			depth++
		case token.LParen:
			if depth == 0 {
				open = i
			} else {
				depth--
			}
		}
		if open >= 0 {
			break
		}
	}
	if open <= 0 || toks[open-1].Kind != token.Ident {
		return "", 0, 0, false
	}
	name := toks[open-1].Text
	if open >= 3 && toks[open-2].Kind == token.Dot && toks[open-3].Kind == token.Ident {
		name = toks[open-3].Text + "." + name
	}

	// Count commas between '(' and the cursor at depth 0 to find the argument.
	argIndex := 0
	argStart := toks[open].Pos.Offset + 1
	d := 0
	for i := open + 1; i < len(toks) && toks[i].Pos.Offset < off; i++ {
		switch toks[i].Kind {
		case token.LParen:
			d++
		case token.RParen:
			if d > 0 {
				d--
			}
		case token.Comma:
			if d == 0 {
				argIndex++
				argStart = toks[i].Pos.Offset + 1
			}
		}
	}
	return name, argIndex, argStart, true
}

func signatureHelpFor(text string, pos lspPosition) any {
	off := posToOffset(text, pos)
	name, active, _, ok := callContext(text, off)
	if !ok {
		return nil
	}
	label, params := signatureFor(text, off, name)
	if label == "" {
		return nil
	}
	return map[string]any{
		"signatures": []any{map[string]any{
			"label":      label,
			"parameters": params,
		}},
		"activeSignature": 0,
		"activeParameter": active,
	}
}

// signatureParamRanges derives ParameterInformation labels (ranges inside the
// full signature label) from a docs signature such as
// `batch.write(typeHash, logic, value)`.
func signatureParamRanges(label string) []any {
	open := strings.IndexByte(label, '(')
	close := strings.LastIndexByte(label, ')')
	if open < 0 || close <= open {
		return nil
	}
	inner := label[open+1 : close]
	if strings.TrimSpace(inner) == "" {
		return nil
	}
	var out []any
	start := 0
	flush := func(end int) {
		a, b := start, end
		for a < b && (inner[a] == ' ' || inner[a] == '\t') {
			a++
		}
		for b > a && (inner[b-1] == ' ' || inner[b-1] == '\t') {
			b--
		}
		if b > a {
			out = append(out, map[string]any{
				"label": [2]int{open + 1 + a, open + 1 + b},
			})
		}
	}
	depth := 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				flush(i)
				start = i + 1
			}
		}
	}
	flush(len(inner))
	return out
}

func signatureFor(text string, off int, name string) (string, []any) {
	if i := strings.IndexByte(name, '.'); i > 0 {
		recv, method := name[:i], name[i+1:]
		var d builtin.Doc
		var ok bool
		switch recv {
		case "batch":
			d, ok = builtin.BatchDocs[method]
		case "sorter":
			d, ok = builtin.SorterDocs[method]
		case "printer":
			d, ok = builtin.PrinterDocs[method]
		}
		if !ok || d.Signature == "" {
			return "", nil
		}
		return d.Signature, signatureParamRanges(d.Signature)
	}
	if tree := parseText(text); tree != nil {
		for _, d := range declsAtOffset(tree, off) {
			if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == name {
				var parts []string
				var params []any
				pos := len(name) + 1
				for _, p := range f.Params {
					part := p.Name.Name + " " + p.Type
					parts = append(parts, part)
					params = append(params, map[string]any{
						"label": [2]int{pos, pos + len(part)},
					})
					pos += len(part) + 2
				}
				label := name + "(" + strings.Join(parts, ", ") + ")"
				if f.Result != "" {
					label += " " + f.Result
				}
				return label, params
			}
		}
	}
	if d, ok := builtin.Docs[name]; ok && d.Signature != "" {
		return d.Signature, signatureParamRanges(d.Signature)
	}
	if f, ok := builtin.Funcs[name]; ok {
		var parts []string
		for i := 0; i < f.Args; i++ {
			parts = append(parts, fmt.Sprintf("arg%d", i+1))
		}
		label := name + "(" + strings.Join(parts, ", ") + ")"
		return label, signatureParamRanges(label)
	}
	return "", nil
}

// ---------------------------------------------------------------------------
// Code actions
// ---------------------------------------------------------------------------

func (s *Server) codeAction(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Context struct {
			Diagnostics []lspDiagnostic `json:"diagnostics"`
		} `json:"context"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	uri := p.TextDocument.URI
	text := s.docs[uri]
	var actions []any
	for _, d := range p.Context.Diagnostics {
		switch {
		case strings.Contains(d.Message, "unknown logic type"):
			if name := quoted(d.Message); name != "" {
				if fix := builtin.ClosestIn(name, builtin.LogicTypes); fix != "" {
					actions = append(actions, replaceAction(uri, "Change logic type to "+fix, actionRange(text, d.Range, name), fix))
				}
			}
		case strings.Contains(d.Message, "unknown slot type"):
			if name := quoted(d.Message); name != "" {
				if fix := builtin.ClosestIn(name, builtin.SlotTypes); fix != "" {
					actions = append(actions, replaceAction(uri, "Change slot type to "+fix, actionRange(text, d.Range, name), fix))
				}
			}
		case strings.Contains(d.Message, "unknown enum"):
			if full := quoted(d.Message); full != "" {
				if fix := builtin.ClosestEnumMember(full); fix != "" {
					// The diagnostic points at the member, so replace only it.
					member := fix[strings.LastIndexByte(fix, '.')+1:]
					actions = append(actions, replaceAction(uri, "Change enum member to "+fix, actionRange(text, d.Range, member), member))
				}
			}
		case strings.Contains(d.Message, "cannot find import"):
			if rel := quoted(d.Message); rel != "" {
				if action := createImportAction(uri, rel); action != nil {
					actions = append(actions, action)
				}
			}
		case strings.Contains(d.Message, "no main function"):
			actions = append(actions, map[string]any{
				"title": "Add a main function",
				"kind":  "quickfix",
				"edit": map[string]any{
					"changes": map[string]any{uri: []any{map[string]any{
						"range":   lspRange{Start: lspPosition{0, 0}, End: lspPosition{0, 0}},
						"newText": "func main() {\n    for {\n        yield()\n    }\n}\n\n",
					}}},
				},
			})
		}
	}
	reply(w, id, actions)
}

func replaceAction(uri, title string, r lspRange, text string) any {
	return map[string]any{
		"title":       title,
		"kind":        "quickfix",
		"isPreferred": true,
		"edit": map[string]any{
			"changes": map[string]any{uri: []any{map[string]any{"range": r, "newText": text}}},
		},
	}
}

// createImportAction offers to create a missing imported file next to the
// document, as a CreateFile resource operation followed by a short edit.
func createImportAction(docURI, rel string) any {
	base := fileURIToPath(docURI)
	if base == "" {
		return nil
	}
	name := rel
	if filepath.Ext(name) == "" {
		name += ".icg"
	}
	target := name
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(base), filepath.FromSlash(name))
	}
	targetURI := (&url.URL{Scheme: "file", Path: filepath.ToSlash(target)}).String()
	return map[string]any{
		"title":       "Create " + name,
		"kind":        "quickfix",
		"isPreferred": true,
		"edit": map[string]any{
			"documentChanges": []any{
				map[string]any{
					"kind":    "create",
					"uri":     targetURI,
					"options": map[string]any{"overwrite": false},
				},
				map[string]any{
					"textDocument": map[string]any{"uri": targetURI, "version": nil},
					"edits": []any{map[string]any{
						"range":   lspRange{Start: lspPosition{0, 0}, End: lspPosition{0, 0}},
						"newText": "// " + name + "\n",
					}},
				},
			},
		},
	}
}

func quoted(msg string) string {
	i := strings.IndexByte(msg, '"')
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(msg[i+1:], '"')
	if j < 0 {
		return ""
	}
	return msg[i+1 : i+1+j]
}

// actionRange returns the range a quickfix should replace for a diagnostic
// whose message names an identifier of length nameLen. The compiler points the
// diagnostic at the identifier start but leaves End unset, so the range is
// widened to the whole word. When the document text is unavailable the original
// range is kept.
func actionRange(text string, r lspRange, name string) lspRange {
	if text == "" {
		return r
	}
	return nameRange(text, name, posToOffset(text, r.Start))
}

// ---------------------------------------------------------------------------
// Semantic tokens
// ---------------------------------------------------------------------------

// semanticTokenTypes is the legend; custom types (device/logicType/builtin)
// are appended after the standard ones.
var semanticTokenTypes = []string{
	"namespace", "type", "class", "enum", "interface", "struct", "typeParameter",
	"parameter", "variable", "property", "enumMember", "event", "function", "method",
	"macro", "keyword", "modifier", "comment", "string", "number", "regexp", "operator",
	"decorator", "device", "logicType", "builtin",
}

var semanticTokenIndex = func() map[string]int {
	m := map[string]int{}
	for i, t := range semanticTokenTypes {
		m[t] = i
	}
	return m
}()

func (s *Server) semanticTokens(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, map[string]any{"data": []int{}})
		return
	}
	reply(w, id, map[string]any{"data": encodeSemanticTokens(semanticTokensFor(s.docs[p.TextDocument.URI]))})
}

func (s *Server) semanticTokensRange(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Range lspRange `json:"range"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, map[string]any{"data": []int{}})
		return
	}
	var filtered []semanticToken
	for _, t := range semanticTokensFor(s.docs[p.TextDocument.URI]) {
		if tokenInRange(t, p.Range) {
			filtered = append(filtered, t)
		}
	}
	reply(w, id, map[string]any{"data": encodeSemanticTokens(filtered)})
}

type semanticToken struct {
	line, char, length, typ int
}

// encodeSemanticTokens turns absolute tokens into the LSP delta encoding.
func encodeSemanticTokens(toks []semanticToken) []int {
	var data []int
	prevLine, prevChar := 0, 0
	for _, t := range toks {
		if t.length <= 0 {
			continue
		}
		dl := t.line - prevLine
		dc := t.char
		if dl == 0 {
			dc = t.char - prevChar
		}
		data = append(data, dl, dc, t.length, t.typ, 0)
		prevLine, prevChar = t.line, t.char
	}
	return data
}

func tokenInRange(t semanticToken, r lspRange) bool {
	if t.line < r.Start.Line || t.line > r.End.Line {
		return false
	}
	if t.line == r.Start.Line && t.char < r.Start.Character {
		return false
	}
	if t.line == r.End.Line && t.char > r.End.Character {
		return false
	}
	return true
}

// specialBuiltins are builtins lowered outside builtin.Funcs (handled specially
// by the lowerer); they still deserve the "builtin" semantic token.
var specialBuiltins = map[string]bool{
	"hash": true, "str": true, "raw": true,
	"read": true, "write": true, "readDev": true, "writeDev": true,
	"readById": true, "writeById": true, "readDevSlot": true, "writeDevSlot": true,
	"readByIdSlot": true, "writeByIdSlot": true,
	"jump": true, "jumpRel": true, "ireg": true, "setIreg": true,
	"isLoadValid": true, "isStoreValid": true,
}

func isBuiltinName(name string) bool {
	if _, ok := builtin.Funcs[name]; ok {
		return true
	}
	return specialBuiltins[name]
}

// enumReceiverSet is the set of dotted namespaces that resolve to game enum
// members (e.g. SorterInstruction, PrinterInstruction, ConditionOperation).
var enumReceiverSet = func() map[string]bool {
	m := map[string]bool{"LogicType": true}
	for k := range builtin.EnumConstants {
		if i := strings.IndexByte(k, '.'); i > 0 {
			m[k[:i]] = true
		}
	}
	return m
}()

func semanticTokensFor(text string) []semanticToken {
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	busNames := busNamesIn(text)
	var out []semanticToken
	for i, t := range toks {
		pos := offsetToLSP(text, t.Pos.Offset)
		length := utf16Len(t.Text)
		typ := -1
		switch {
		case t.Kind == token.Device:
			typ = semanticTokenIndex["device"]
		case t.Kind == token.Number:
			typ = semanticTokenIndex["number"]
		case t.Kind == token.String:
			typ = semanticTokenIndex["string"]
		case t.Kind == token.Ident:
			switch {
			case isBuiltinName(t.Text):
				typ = semanticTokenIndex["builtin"]
			case isBareEnum(t.Text):
				typ = semanticTokenIndex["enumMember"]
			case isRawConst(t.Text):
				typ = semanticTokenIndex["number"]
			case isBatchMode(t.Text):
				typ = semanticTokenIndex["enumMember"]
			case t.Text == "batch" || t.Text == "sorter" || t.Text == "printer":
				typ = semanticTokenIndex["namespace"]
			case busNames[t.Text]:
				typ = semanticTokenIndex["namespace"]
			case i > 0 && (toks[i-1].Kind == token.Chip || toks[i-1].Kind == token.Bus || toks[i-1].Kind == token.Use):
				typ = semanticTokenIndex["namespace"]
			case builtin.LogicTypes[t.Text]:
				typ = semanticTokenIndex["logicType"]
			case builtin.SlotTypes[t.Text]:
				typ = semanticTokenIndex["logicType"]
			case i+1 < len(toks) && toks[i+1].Kind == token.Dot && enumReceiverSet[t.Text]:
				typ = semanticTokenIndex["enum"]
			case i > 0 && toks[i-1].Kind == token.Dot:
				if i >= 2 && toks[i-2].Kind == token.Ident && enumReceiverSet[toks[i-2].Text] {
					typ = semanticTokenIndex["enumMember"]
				} else {
					typ = semanticTokenIndex["property"]
				}
			case i+1 < len(toks) && toks[i+1].Kind == token.LParen:
				typ = semanticTokenIndex["function"]
			default:
				typ = semanticTokenIndex["variable"]
			}
		case t.Kind >= token.Const && t.Kind <= token.Import:
			typ = semanticTokenIndex["keyword"]
		default:
			typ = semanticTokenIndex["operator"]
		}
		if length > 0 {
			out = append(out, semanticToken{line: pos.Line, char: pos.Character, length: length, typ: typ})
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Inlay hints
// ---------------------------------------------------------------------------

func (s *Server) inlayHint(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text := s.docs[p.TextDocument.URI]
	var hints []any

	// Variable/parameter type hints from the sema type checker.
	if tree := parseText(text); tree != nil {
		info := sema.Check(tree, &diag.Bag{})
		for ident, t := range info.DeclTypes {
			if t == sema.Any {
				continue
			}
			hints = append(hints, map[string]any{
				"position": offsetToLSP(text, ident.Pos().Offset+len(ident.Name)),
				"label":    ": " + t.String(),
				"kind":     2, // Type
			})
		}
		// Top-level data tables are not part of DeclTypes; annotate them too.
		for _, d := range flatDecls(tree.Decls) {
			if dd, ok := d.(*ast.DataDecl); ok {
				hints = append(hints, map[string]any{
					"position": offsetToLSP(text, dd.Name.Pos().Offset+len(dd.Name.Name)),
					"label":    ": data",
					"kind":     2, // Type
				})
			}
		}
	}

	// Budget hint at the end of the file.
	name := p.TextDocument.URI
	opts := s.compileOpts()
	if fp := fileURIToPath(p.TextDocument.URI); fp != "" {
		name = fp
		opts.Imports = true
	}
	code, diags, err := ic10.CompileWithOptions(name, []byte(text), opts)
	if err == nil && !diags.HasErrors() {
		st := ic10.StatsOf(code)
		lim := ic10.LimitsFor(opts)
		var label string
		if s.zh {
			label = fmt.Sprintf("  IC10: %d/%d 行 · %d/%d 字节 · %d/%d 寄存器", st.Lines, lim.Lines, st.Bytes, lim.Bytes, st.RegsUsed, 16)
		} else {
			label = fmt.Sprintf("  IC10: %d/%d lines · %d/%d bytes · %d/%d regs", st.Lines, lim.Lines, st.Bytes, lim.Bytes, st.RegsUsed, 16)
		}
		if base, size, _, _ := ic10.DataStats(name, []byte(text), opts); base >= 0 {
			label += fmt.Sprintf(" · data %d..%d", base, base+size-1)
		}
		if depth, unbounded, derr := ic10.MaxStackDepth(name, []byte(text), opts); derr == nil {
			switch {
			case unbounded:
				if s.zh {
					label += " · 栈 无界"
				} else {
					label += " · stack unbounded"
				}
			case depth > 0:
				if s.zh {
					label += fmt.Sprintf(" · 栈 %d", depth)
				} else {
					label += fmt.Sprintf(" · stack %d", depth)
				}
			}
		}
		lastLine := strings.Count(text, "\n")
		lastStart := strings.LastIndexByte(text, '\n') + 1
		hints = append(hints, map[string]any{
			"position": lspPosition{Line: lastLine, Character: utf16Len(text[lastStart:])},
			"label":    label,
			"kind":     1,
		})
	}

	sort.SliceStable(hints, func(i, j int) bool {
		a := hints[i].(map[string]any)["position"].(lspPosition)
		b := hints[j].(map[string]any)["position"].(lspPosition)
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Character < b.Character
	})
	reply(w, id, hints)
}

// colorNames maps the IC10 `Color` enum members to their RGB values (see
// docs/target-ic10.md §5.5).
var colorNames = []struct {
	name    string
	r, g, b float64
}{
	{"Blue", 0x21, 0x2A, 0xA5},
	{"Gray", 0x7B, 0x7B, 0x7B},
	{"Green", 0x3F, 0x9B, 0x39},
	{"Orange", 0xFF, 0x66, 0x2B},
	{"Red", 0xE7, 0x02, 0x00},
	{"Yellow", 0xFF, 0xBC, 0x1B},
	{"White", 0xE7, 0xE7, 0xE7},
	{"Black", 0x08, 0x09, 0x08},
	{"Brown", 0x63, 0x3C, 0x2B},
	{"Khaki", 0x63, 0x63, 0x3F},
	{"Pink", 0xE4, 0x1C, 0x99},
	{"Purple", 0x73, 0x2C, 0xA7},
}

func colorRGB(name string) ([3]float64, bool) {
	for _, c := range colorNames {
		if c.name == name {
			return [3]float64{c.r / 255, c.g / 255, c.b / 255}, true
		}
	}
	return [3]float64{}, false
}

// documentColor reports the `Color.<Name>` enum members as color swatches.
func (s *Server) documentColor(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p textDocumentOnlyParams
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	text := s.docs[p.TextDocument.URI]
	file := source.NewFile("", []byte(text))
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	var out []any
	for i := 0; i+2 < len(toks); i++ {
		if toks[i].Kind != token.Ident || toks[i].Text != "Color" ||
			toks[i+1].Kind != token.Dot || toks[i+2].Kind != token.Ident {
			continue
		}
		rgb, ok := colorRGB(toks[i+2].Text)
		if !ok {
			continue
		}
		out = append(out, map[string]any{
			"range": lspRange{
				Start: offsetToLSP(text, toks[i].Pos.Offset),
				End:   offsetToLSP(text, toks[i+2].Pos.Offset+len(toks[i+2].Text)),
			},
			"color": map[string]any{"red": rgb[0], "green": rgb[1], "blue": rgb[2], "alpha": 1.0},
		})
	}
	reply(w, id, out)
}

// colorPresentation maps a picked colour back to the closest Color.<Name>.
func (s *Server) colorPresentation(w *bufio.Writer, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Color struct {
			Red   float64 `json:"red"`
			Green float64 `json:"green"`
			Blue  float64 `json:"blue"`
		} `json:"color"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		reply(w, id, []any{})
		return
	}
	best := ""
	bestDist := math.MaxFloat64
	for _, c := range colorNames {
		r, g, b := c.r/255, c.g/255, c.b/255
		d := (r-p.Color.Red)*(r-p.Color.Red) + (g-p.Color.Green)*(g-p.Color.Green) + (b-p.Color.Blue)*(b-p.Color.Blue)
		if d < bestDist {
			bestDist = d
			best = c.name
		}
	}
	if best == "" {
		reply(w, id, []any{})
		return
	}
	reply(w, id, []any{map[string]any{"label": "Color." + best}})
}

// publishStats notifies the client of the compiled program's budget so it can
// show a persistent status indicator.
func (s *Server) publishStats(w *bufio.Writer, uri, text string, compiled ic10.Result, err error, diags *diag.Bag) {
	if err != nil || diags.HasErrors() {
		notify(w, "icg/stats", map[string]any{"uri": uri, "error": true})
		return
	}
	st := ic10.StatsOf(compiled.Code)
	multi := len(compiled.Chips) > 1
	if multi {
		// Report the tightest budget across the chips.
		for _, ch := range compiled.Chips {
			cs := ic10.StatsOf(ch.Code)
			if cs.Lines > st.Lines {
				st.Lines = cs.Lines
			}
			if cs.Bytes > st.Bytes {
				st.Bytes = cs.Bytes
			}
			if cs.MaxLineLen > st.MaxLineLen {
				st.MaxLineLen = cs.MaxLineLen
			}
			if cs.RegsUsed > st.RegsUsed {
				st.RegsUsed = cs.RegsUsed
			}
		}
	}
	// Worst-case instructions between two tick boundaries (the game runs at
	// most 128 per tick); the editor shows it next to the other budgets.
	tickLimit := tick.DefaultLimit
	tickCost, tickExceeds := 0, false
	var tickLoops []map[string]any
	analyzeTick := func(code string, lineMap []int, chip string) {
		rep, err := tick.AnalyzeOpts(code, tick.Options{Limit: tickLimit, LineMap: lineMap})
		if err != nil {
			return
		}
		for _, seg := range rep.Segments {
			if seg.Cost > tickCost {
				tickCost = seg.Cost
			}
			if seg.Exceeds {
				tickExceeds = true
			}
		}
		for _, lp := range rep.Loops {
			entry := map[string]any{
				"source":  lp.Source,
				"body":    lp.Body,
				"bodyMin": lp.BodyMin,
				"trips":   lp.Trips,
				"spans":   lp.Spans,
			}
			if chip != "" {
				entry["chip"] = chip
			}
			tickLoops = append(tickLoops, entry)
		}
	}
	if multi {
		// The top-level result mirrors chips[0], so analysing both it and all
		// chips would duplicate chip 0's loops. Analyse each chip once, labelled.
		for _, ch := range compiled.Chips {
			analyzeTick(ch.Code, ch.LineMap, ch.Name)
		}
	} else {
		analyzeTick(compiled.Code, compiled.LineMap, "")
	}

	limits := ic10.LimitsFor(s.compileOpts())
	payload := map[string]any{
		"uri":         uri,
		"lines":       st.Lines,
		"bytes":       st.Bytes,
		"maxLineLen":  st.MaxLineLen,
		"regs":        st.RegsUsed,
		"maxLines":    limits.Lines,
		"maxBytes":    limits.Bytes,
		"maxLineMax":  limits.MaxLine,
		"maxRegs":     16,
		"tickLimit":   tickLimit,
		"tickCost":    tickCost,
		"tickExceeds": tickExceeds,
	}
	if multi {
		payload["chips"] = len(compiled.Chips)
	}
	if len(tickLoops) > 0 {
		payload["tickLoops"] = tickLoops
	}
	if !multi {
		// Follow imports and library dirs so the budget reflects the real build.
		statsName := uri
		statsOpts := s.compileOpts()
		if fp := fileURIToPath(uri); fp != "" {
			statsName = fp
			statsOpts.Imports = true
		}
		if rep, err := ic10.Size(statsName, []byte(text), statsOpts); err == nil {
			stack := rep.Stack
			payload["stackUser"] = stack.UserUsed
			payload["stackUserLimit"] = stack.UserLimit
			payload["stackUserMax"] = stack.UserMax
			payload["stackDynamic"] = stack.Dynamic
			payload["stackPush"] = stack.UserPush
			payload["stackManual"] = stack.UserManual
			payload["stackUnbounded"] = stack.UserUnbounded
			payload["stackCompiler"] = stack.CompilerUsed
			payload["stackCompilerBase"] = stack.CompilerBase
			payload["stackData"] = stack.DataSlots
			payload["stackSpills"] = stack.SpillSlots
		}
		if base, size, autoTabled, warn := ic10.DataStats(statsName, []byte(text), statsOpts); base >= 0 {
			payload["dataBase"] = base
			payload["dataSize"] = size
			payload["dataEnd"] = base + size - 1
			payload["autoTabled"] = autoTabled
			if warn != "" {
				payload["dataWarn"] = warn
			}
		}
	}
	// A one-time loader (data segment and/or hoisted setup) must be installed on
	// the IC and run once before the main code; surface its size in the status.
	if loaderLines := loaderLineCount(compiled.Loaders); loaderLines > 0 {
		payload["loaderLines"] = loaderLines
	}
	notify(w, "icg/stats", payload)
}

// tickUnit is one program to analyse: compiled .icg runtime code (with its line
// map), or native IC10 text (identity line map, line N maps to N).
type tickUnit struct {
	code    string
	lineMap []int
	chip    string // chip-block name ("" for a single-chip program / native text)
}

// compiledUnits builds the tick units for a compiled .icg result.
func compiledUnits(compiled ic10.Result) []tickUnit {
	var units []tickUnit
	if len(compiled.Chips) > 0 {
		for _, ch := range compiled.Chips {
			units = append(units, tickUnit{code: ch.Code, lineMap: ch.LineMap, chip: ch.Name})
		}
	} else {
		units = append(units, tickUnit{code: compiled.Code, lineMap: compiled.LineMap})
	}
	return units
}

// identityLineMap maps IC10 line N (1-based) to itself, for native text.
func identityLineMap(text string) []int {
	n := strings.Count(text, "\n") + 2
	m := make([]int, n)
	for i := range m {
		m[i] = i
	}
	return m
}

// tickDiagnostics reports, as information diagnostics, worst-case ticks that
// exceed the game's per-tick instruction budget: a loop between two yields
// spans ticks. Overrunning segments that share the same dominant loop — or,
// when the report names none (the whole tick body is too long), the same
// cross-tick loop or tick-body start — collapse into a single diagnostic, so
// one overrunning loop is not reported once per segment. Returns nil when
// nothing exceeds.
func tickDiagnostics(units []tickUnit, uri string, zh bool) []lspDiagnostic {
	type hit struct {
		seg  tick.Segment
		loop *tick.Loop // dominant loop, when the report names one
		span *tick.Loop // the cross-tick loop the body belongs to (else nil)
		chip string
	}
	var hits []hit
	// Advisory diagnostics that do not depend on the budget: a busy-wait poll
	// burns the whole tick, and an idle segment spends a tick doing nothing.
	// Both are worth showing even when nothing exceeds.
	advisory := []lspDiagnostic{}
	seenAdvisory := map[string]bool{}
	mkAdvisory := func(code string, severity int, msg string, line int) lspDiagnostic {
		i := 0
		if line > 0 {
			i = line - 1 // LSP lines are 0-based
		}
		r := lspRange{Start: lspPosition{Line: i}, End: lspPosition{Line: i}}
		return lspDiagnostic{Range: r, Severity: severity, Source: "ic10c", Code: code, Message: msg}
	}
	for _, u := range units {
		rep, err := tick.AnalyzeOpts(u.code, tick.Options{Limit: tick.DefaultLimit, LineMap: u.lineMap})
		if err != nil {
			continue
		}
		for i := range rep.Segments {
			s := rep.Segments[i]
			line := s.DominantSource
			if line == 0 {
				line = s.Source
			}
			if line == 0 {
				continue
			}
			key := u.chip + "|" + strconv.Itoa(line)
			switch {
			case s.Poll && !seenAdvisory["poll|"+key]:
				seenAdvisory["poll|"+key] = true
				m := "this loop has no yield() and only re-reads devices: the chip spins until a value changes, burning the whole tick. Put a yield() inside so it checks once per tick."
				if zh {
					m = "这个循环没有 yield()，只在反复读设备：芯片会一直自旋到值变化，把整 tick 烧掉。在循环里加一句 yield()，改成每 tick 查一次。"
				}
				advisory = append(advisory, mkAdvisory("poll-loop", 2, m, line))
			case s.Idle && !seenAdvisory["idle|"+key]:
				seenAdvisory["idle|"+key] = true
				m := "this segment only yields and jumps back, so the chip spends a whole tick on it. Two yields in a row look like this, and they halve the loop's rate."
				if zh {
					m = "这一段只由 yield 和回跳组成，芯片会在它上面空转一整 tick。连续两个 yield 就是这个形状，会让循环半速运行。"
				}
				advisory = append(advisory, mkAdvisory("idle-segment", 3, m, line))
			}
		}
		for i := range rep.Segments {
			s := rep.Segments[i]
			if !s.Exceeds {
				continue
			}
			h := hit{seg: s, chip: u.chip}
			for j := range rep.Loops {
				if rep.Loops[j].Header == s.Dominant {
					lp := rep.Loops[j]
					h.loop = &lp
				}
			}
			// With no dominant loop the overrun is the whole tick body; if it
			// sits inside a loop that spans ticks, point at that loop (the
			// innermost one containing the body start).
			if h.loop == nil {
				for j := range rep.Loops {
					lp := rep.Loops[j]
					if lp.Spans && lp.Start <= s.Start && s.Start <= lp.End {
						if h.span == nil || lp.End-lp.Start < h.span.End-h.span.Start {
							lpc := lp
							h.span = &lpc
						}
					}
				}
			}
			hits = append(hits, h)
		}
	}
	if len(hits) == 0 {
		return advisory
	}
	// Collapse hits that share the same dominant loop (or, without one, the same
	// cross-tick loop or tick-body start) within the same chip.
	type group struct {
		chip string
		loop *tick.Loop
		span *tick.Loop
		segs []tick.Segment
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, h := range hits {
		key := fmt.Sprintf("%s|body|%d", h.chip, h.seg.Start)
		switch {
		case h.loop != nil:
			key = fmt.Sprintf("%s|loop|%d", h.chip, h.loop.Header)
		case h.span != nil:
			key = fmt.Sprintf("%s|span|%d", h.chip, h.span.Header)
		}
		g := byKey[key]
		if g == nil {
			g = &group{chip: h.chip, loop: h.loop, span: h.span}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.segs = append(g.segs, h.seg)
	}
	at := func(line int) lspRange {
		i := 0
		if line > 0 {
			i = line - 1 // LSP lines are 0-based
		}
		return lspRange{Start: lspPosition{Line: i}, End: lspPosition{Line: i}}
	}
	tripsText := func(lp *tick.Loop) string {
		if lp != nil && lp.Trips > 0 {
			return strconv.Itoa(lp.Trips)
		}
		return "?"
	}
	bodyText := func(lp *tick.Loop) string {
		if lp.BodyMin != lp.Body {
			return fmt.Sprintf("%d..%d", lp.BodyMin, lp.Body)
		}
		return fmt.Sprintf("%d", lp.Body)
	}
	out := make([]lspDiagnostic, 0, len(groups))
	for _, g := range groups {
		anchor := 0
		if g.loop != nil && g.loop.Source > 0 {
			anchor = g.loop.Source
		} else if len(g.segs) > 0 {
			anchor = g.segs[0].Source
		}
		// Distinct tick-body start lines and the worst dominant cost.
		var starts []int
		seen := map[int]bool{}
		maxCost := 0
		for _, s := range g.segs {
			if s.Source > 0 && !seen[s.Source] {
				seen[s.Source] = true
				starts = append(starts, s.Source)
			}
			if s.DominantCost > maxCost {
				maxCost = s.DominantCost
			}
		}
		var msg strings.Builder
		if zh {
			if g.loop != nil {
				fmt.Fprintf(&msg, "两个 yield 之间的最坏路径超过 %d 条，循环会被切到下一 tick。", tick.DefaultLimit)
			} else {
				fmt.Fprintf(&msg, "两个 yield 之间的最坏路径超过 %d 条，这段 tick 体会被切到下一 tick。", tick.DefaultLimit)
			}
			switch {
			case len(g.segs) == 1 && len(starts) == 1:
				fmt.Fprintf(&msg, "\ntick 体从源码第 %d 行开始", starts[0])
				if g.segs[0].Barrier >= 0 && g.segs[0].BarrierSource > 0 {
					fmt.Fprintf(&msg, "，到下一个 yield（源码第 %d 行）结束", g.segs[0].BarrierSource)
				}
				msg.WriteString("。")
			case len(starts) > 0:
				fmt.Fprintf(&msg, "\n受影响的分段起点：源码第 %s 行。", joinInts(starts, "、"))
			}
			if g.loop != nil {
				fmt.Fprintf(&msg, "\n支配循环在源码第 %d 行：每圈 %s 条（最快..最慢）× %s 次 ≈ %d 条。",
					g.loop.Source, bodyText(g.loop), tripsText(g.loop), maxCost)
			} else if g.span != nil {
				fmt.Fprintf(&msg, "\n该 tick 体属于源码第 %d 行的跨 tick 循环：完整一圈约 %s 条。",
					g.span.Source, bodyText(g.span))
			}
			msg.WriteString("\n用 `ic10c tick --path` 看完整最坏路径。")
		} else {
			if g.loop != nil {
				fmt.Fprintf(&msg, "worst case between two yields exceeds %d instructions, so the loop is cut to the next tick.", tick.DefaultLimit)
			} else {
				fmt.Fprintf(&msg, "worst case between two yields exceeds %d instructions, so this tick body is cut to the next tick.", tick.DefaultLimit)
			}
			switch {
			case len(g.segs) == 1 && len(starts) == 1:
				fmt.Fprintf(&msg, "\ntick body starts at source line %d", starts[0])
				if g.segs[0].Barrier >= 0 && g.segs[0].BarrierSource > 0 {
					fmt.Fprintf(&msg, ", ends at the next yield (source line %d)", g.segs[0].BarrierSource)
				}
				msg.WriteString(".")
			case len(starts) > 0:
				fmt.Fprintf(&msg, "\naffected segment starts: source lines %s.", joinInts(starts, ", "))
			}
			if g.loop != nil {
				fmt.Fprintf(&msg, "\ndominant loop at source line %d: %s instructions (best..worst x %s iterations ≈ %d).",
					g.loop.Source, bodyText(g.loop), tripsText(g.loop), maxCost)
			} else if g.span != nil {
				fmt.Fprintf(&msg, "\nthis tick body belongs to the cross-tick loop at source line %d: a full pass is about %s instructions.",
					g.span.Source, bodyText(g.span))
			}
			maxWT := 0
			for _, s := range g.segs {
				if s.WriteTargets > maxWT {
					maxWT = s.WriteTargets
				}
			}
			if maxWT >= 4 {
				fmt.Fprintf(&msg, "\nthis loop writes %d device targets every pass: if their values rarely change, one state check around the whole block is much cheaper than guarding each write (keep the transitions outside the check).", maxWT)
			}
			msg.WriteString("\nrun `ic10c tick --path` for the worst-case path.")
		}
		d := lspDiagnostic{
			Range:    at(anchor),
			Severity: 3, // Information: exceeding a tick is often intentional
			Source:   "ic10c",
			Code:     "tick-budget",
			Message:  msg.String(),
		}
		var related []relatedInfo
		switch {
		case g.loop != nil && g.loop.Source > 0:
			m := fmt.Sprintf("dominant loop header (body %s, %s iterations)", bodyText(g.loop), tripsText(g.loop))
			if zh {
				m = fmt.Sprintf("支配的循环头（每圈 %s 条，%s 次）", bodyText(g.loop), tripsText(g.loop))
			}
			related = append(related, relatedInfo{
				Location: map[string]any{"uri": uri, "range": at(g.loop.Source)},
				Message:  m,
			})
		case g.span != nil && g.span.Source > 0:
			m := fmt.Sprintf("cross-tick loop (a full pass is %s instructions)", bodyText(g.span))
			if zh {
				m = fmt.Sprintf("跨 tick 循环（完整一圈 %s 条）", bodyText(g.span))
			}
			related = append(related, relatedInfo{
				Location: map[string]any{"uri": uri, "range": at(g.span.Source)},
				Message:  m,
			})
		}
		for _, s := range starts {
			if s == anchor {
				continue
			}
			m := "tick body starts here"
			if zh {
				m = "tick 体从这里开始"
			}
			related = append(related, relatedInfo{
				Location: map[string]any{"uri": uri, "range": at(s)},
				Message:  m,
			})
		}
		d.RelatedInformation = related
		out = append(out, d)
	}
	return append(advisory, out...)
}

// joinInts renders a slice of ints as a separator-joined string.
func joinInts(xs []int, sep string) string {
	var b strings.Builder
	for i, x := range xs {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(strconv.Itoa(x))
	}
	return b.String()
}

// spansSuffix marks a loop that contains a yield/sleep and so spans ticks.
func spansSuffix(spans, zh bool) string {
	if !spans {
		return ""
	}
	if zh {
		return "（跨 tick）"
	}
	return " (spans ticks)"
}

// tickLoopList summarises every loop (best..worst per iteration × trips) as one
// information diagnostic per program, anchored at that program's first loop. For
// a .icg with `chip` blocks each chip gets its own diagnostic (its loops are
// listed separately). Native IC10 has no other place to show the full list.
func tickLoopList(units []tickUnit, uri string, zh bool) []lspDiagnostic {
	out := make([]lspDiagnostic, 0, len(units))
	for _, u := range units {
		rep, err := tick.AnalyzeOpts(u.code, tick.Options{Limit: tick.DefaultLimit, LineMap: u.lineMap})
		if err != nil {
			continue
		}
		var lines []string
		first := 0
		for _, lp := range rep.Loops {
			body := fmt.Sprintf("%d", lp.Body)
			if lp.BodyMin != lp.Body {
				body = fmt.Sprintf("%d..%d", lp.BodyMin, lp.Body)
			}
			where := fmt.Sprintf("line %d", lp.Header+1)
			if lp.Source > 0 {
				where = fmt.Sprintf("L%d", lp.Source)
			}
			switch {
			case zh && lp.Trips > 0:
				lines = append(lines, fmt.Sprintf("源码 %s：每圈 %s 条 × %d 次%s", where, body, lp.Trips, spansSuffix(lp.Spans, true)))
			case zh:
				lines = append(lines, fmt.Sprintf("源码 %s：每圈 %s 条 × 迭代次数未知%s", where, body, spansSuffix(lp.Spans, true)))
			case lp.Trips > 0:
				lines = append(lines, fmt.Sprintf("%s: %s x %d iterations%s", where, body, lp.Trips, spansSuffix(lp.Spans, false)))
			default:
				lines = append(lines, fmt.Sprintf("%s: %s x unknown iterations%s", where, body, spansSuffix(lp.Spans, false)))
			}
			if first == 0 && lp.Source > 0 {
				first = lp.Source
			}
		}
		if len(lines) == 0 {
			continue
		}
		label := ""
		if u.chip != "" {
			if zh {
				label = fmt.Sprintf(" [芯片 %s]", u.chip)
			} else {
				label = fmt.Sprintf(" [chip %s]", u.chip)
			}
		}
		// The fewest and most instructions one iteration takes (they differ when
		// a loop has branches); different loops can differ, so this spans them all.
		best, worst := 0, 0
		for _, lp := range rep.Loops {
			lo := lp.BodyMin
			if lo == 0 {
				lo = lp.Body
			}
			if best == 0 || lo < best {
				best = lo
			}
			if lp.Body > worst {
				worst = lp.Body
			}
		}
		perIter := strconv.Itoa(worst)
		if best != worst {
			perIter = fmt.Sprintf("%d..%d", best, worst)
		}
		head := fmt.Sprintf("循环分析%s：共 %d 个循环（每圈 %s 条）：", label, len(lines), perIter)
		if !zh {
			head = fmt.Sprintf("Loop analysis%s: %d loop(s) (%s instructions per iteration):", label, len(lines), perIter)
		}
		msg := head + "\n" + strings.Join(lines, "\n")
		line := 0
		if first > 0 {
			line = first - 1
		}
		out = append(out, lspDiagnostic{
			Range:    lspRange{Start: lspPosition{Line: line}, End: lspPosition{Line: line}},
			Severity: 3, // Information
			Source:   "ic10c",
			Code:     "tick-loops",
			Message:  msg,
		})
	}
	return out
}

// publishNativeStats sends the budget + per-loop tick analysis for a native
// IC10 document, so the editor status bar / hover works for .ic/.ic10 too.
func (s *Server) publishNativeStats(w *bufio.Writer, uri, text string) {
	st := ic10.StatsOf(text)
	limits := ic10.LimitsFor(s.compileOpts())
	tickLimit := tick.DefaultLimit
	tickCost, tickExceeds := 0, false
	var tickLoops []map[string]any
	if rep, err := tick.AnalyzeOpts(text, tick.Options{Limit: tickLimit, LineMap: identityLineMap(text)}); err == nil {
		for _, seg := range rep.Segments {
			if seg.Cost > tickCost {
				tickCost = seg.Cost
			}
			if seg.Exceeds {
				tickExceeds = true
			}
		}
		for _, lp := range rep.Loops {
			tickLoops = append(tickLoops, map[string]any{
				"source":  lp.Source,
				"body":    lp.Body,
				"bodyMin": lp.BodyMin,
				"trips":   lp.Trips,
				"spans":   lp.Spans,
			})
		}
	}
	payload := map[string]any{
		"uri":         uri,
		"native":      true,
		"lines":       st.Lines,
		"bytes":       st.Bytes,
		"maxLineLen":  st.MaxLineLen,
		"regs":        st.RegsUsed,
		"maxLines":    limits.Lines,
		"maxBytes":    limits.Bytes,
		"maxLineMax":  limits.MaxLine,
		"maxRegs":     16,
		"tickLimit":   tickLimit,
		"tickCost":    tickCost,
		"tickExceeds": tickExceeds,
	}
	if len(tickLoops) > 0 {
		payload["tickLoops"] = tickLoops
	}
	notify(w, "icg/stats", payload)
}

// loaderLineCount reports the total line count of the one-time loader chunks.
func loaderLineCount(loaders []string) int {
	n := 0
	for _, chunk := range loaders {
		if chunk == "" {
			continue
		}
		n += strings.Count(chunk, "\n")
		if !strings.HasSuffix(chunk, "\n") {
			n++
		}
	}
	return n
}

// deviceAliasOf returns the device port a name aliases via `const NAME = dN`.
func deviceAliasOf(text, word string) string {
	tree := parseText(text)
	if tree == nil {
		return ""
	}
	info := sema.Check(tree, &diag.Bag{})
	return info.Devices[word]
}
