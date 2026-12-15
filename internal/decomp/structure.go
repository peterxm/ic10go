package decomp

import (
	"fmt"
	"sort"
	"strings"

	"ic10go/internal/ic10asm"
)

// sBlock is a basic block of IC10 instructions.
type sBlock struct {
	index      int
	entryLine  int
	labels     []string
	labelLines []int
	insns      []icLine
	term       *icLine // nil means fall through
}

// sLoop describes a natural loop [header, end].
type sLoop struct {
	header int
	end    int
}

type structurer struct {
	d             *decompiler
	blocks        []*sBlock
	lineBlk       map[int]int
	lineKeys      []int
	blockLabels   map[int][]string
	loops         map[int]*sLoop
	out           strings.Builder
	indent        int
	emittedLabels map[string]bool
	visited       map[int]int

	succ [][]int
	pred [][]int
	pdom []map[int]bool

	jalTargets map[int]bool
}

// structure rewrites the flat instruction list into structured .icg source. It
// returns "" when the structuring cannot be trusted (every basic block must be
// emitted exactly once); the caller then falls back to the flat form.
func (d *decompiler) structure(lines []icLine) string {
	st := &structurer{d: d, lineBlk: map[int]int{}, lineKeys: nil, blockLabels: map[int][]string{}, loops: map[int]*sLoop{}, indent: 1, emittedLabels: map[string]bool{}, visited: map[int]int{}}
	st.buildBlocks(lines)
	st.buildCFG()
	st.computePdom()
	st.findLoops()
	st.emitRegion(0, len(st.blocks), -1)
	if !st.complete() {
		return ""
	}
	return dropUnusedLabels(st.out.String())
}

// dropUnusedLabels removes `label X:` lines whose name is not referenced
// anywhere else in the structured output. Structuring consumes some references
// (a loop back-edge `goto` becomes a `for`), which otherwise leaves the loop
// header's label behind unreferenced.
func dropUnusedLabels(code string) string {
	lines := strings.Split(code, "\n")
	labelName := func(s string) (string, bool) {
		t := strings.TrimSpace(s)
		if strings.HasPrefix(t, "label ") && strings.HasSuffix(t, ":") {
			return strings.TrimSuffix(strings.TrimPrefix(t, "label "), ":"), true
		}
		return "", false
	}
	used := map[string]bool{}
	for _, ln := range lines {
		if _, ok := labelName(ln); ok {
			continue // a definition is not a use
		}
		for _, tok := range identTokens(ln) {
			used[tok] = true
		}
	}
	keep := lines[:0]
	for _, ln := range lines {
		if n, ok := labelName(ln); ok && !used[n] {
			continue
		}
		keep = append(keep, ln)
	}
	return strings.Join(keep, "\n")
}

// identTokens returns the identifier-like tokens in a line.
func identTokens(s string) []string {
	var out []string
	isIdent := func(c byte) bool {
		return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			j := i + 1
			for j < len(s) && isIdent(s[j]) {
				j++
			}
			out = append(out, s[i:j])
			i = j
			continue
		}
		i++
	}
	return out
}

// visit records that a basic block was emitted.
func (s *structurer) visit(i int) {
	if i >= 0 && i < len(s.blocks) {
		s.visited[i]++
	}
}

// complete reports whether every basic block was emitted exactly once.
func (s *structurer) complete() bool {
	if len(s.blocks) == 0 {
		return true
	}
	if len(s.visited) != len(s.blocks) {
		return false
	}
	for i := range s.blocks {
		if s.visited[i] != 1 {
			return false
		}
	}
	return true
}

// buildCFG computes successors and predecessors for structuring.
func (s *structurer) buildCFG() {
	n := len(s.blocks)
	s.succ = make([][]int, n)
	s.pred = make([][]int, n)
	s.jalTargets = map[int]bool{}
	for _, b := range s.blocks {
		if b.term == nil {
			continue
		}
		// `jal` and the `-al` branch forms are calls: their target is a
		// function entry, not a loop header (tail-call state machines look
		// like loops but should stay as gotos).
		if b.term.op == "jal" {
			if t, ok := s.labelIndex(*b.term); ok {
				s.jalTargets[t] = true
			}
			continue
		}
		if _, _, withRA, ok := ic10asm.BranchInfo(b.term.op); ok && withRA {
			if t, ok := s.labelIndex(*b.term); ok {
				s.jalTargets[t] = true
			}
		}
	}
	for i, b := range s.blocks {
		var ss []int
		add := func(v int) {
			if v >= 0 && v < n {
				ss = append(ss, v)
			}
		}
		if b.term == nil {
			if i+1 < n {
				ss = append(ss, i+1)
			}
		} else {
			term := *b.term
			switch term.op {
			case "j", "jr":
				if t, ok := s.labelIndex(term); ok {
					add(t)
				}
			case "jal":
				if i+1 < n {
					ss = append(ss, i+1)
				}
			case "ret":
				// no successor
			default:
				if t, ok := s.labelIndex(term); ok {
					add(t)
				}
				if i+1 < n {
					ss = append(ss, i+1)
				}
			}
		}
		s.succ[i] = ss
	}
	for i, ss := range s.succ {
		for _, v := range ss {
			s.pred[v] = append(s.pred[v], i)
		}
	}
}

// computePdom computes post-dominator sets (from the virtual exit).
func (s *structurer) computePdom() {
	n := len(s.blocks)
	exit := n // virtual exit
	all := map[int]bool{}
	for i := 0; i <= n; i++ {
		all[i] = true
	}
	pdom := make([]map[int]bool, n+1)
	for i := 0; i <= n; i++ {
		pdom[i] = copyIntSet(all)
	}
	pdom[exit] = map[int]bool{exit: true}
	// Blocks with no successor reach the exit.
	succ := make([][]int, n+1)
	for i := 0; i < n; i++ {
		succ[i] = s.succ[i]
		if len(succ[i]) == 0 {
			succ[i] = []int{exit}
		}
	}
	for changed := true; changed; {
		changed = false
		for i := n - 1; i >= 0; i-- {
			var nd map[int]bool
			if len(succ[i]) == 0 {
				nd = map[int]bool{i: true}
			} else {
				nd = copyIntSet(pdom[succ[i][0]])
				for _, t := range succ[i][1:] {
					nd = intersectIntSet(nd, pdom[t])
				}
			}
			nd[i] = true
			if !intSetEqual(nd, pdom[i]) {
				pdom[i] = nd
				changed = true
			}
		}
	}
	s.pdom = pdom
}

// lca returns the closest common post-dominator of a and b.
func (s *structurer) lca(a, b int) int {
	best := -1
	bestSize := 1 << 30
	for n := range s.pdom[a] {
		if !s.pdom[b][n] {
			continue
		}
		size := len(s.pdom[n])
		if size < bestSize || (size == bestSize && n < best) {
			bestSize = size
			best = n
		}
	}
	return best
}

// regionClosed reports whether blocks [start, end) form a single-entry region
// that only leaves to exit.
func (s *structurer) regionClosed(start, end, exit int) bool {
	if start >= end {
		return true
	}
	for k := start; k < end; k++ {
		for _, su := range s.succ[k] {
			if su != exit && (su < start || su >= end) {
				return false
			}
		}
		if k == start {
			continue
		}
		for _, pr := range s.pred[k] {
			if pr < start || pr >= end {
				return false
			}
		}
	}
	return true
}

func copyIntSet(m map[int]bool) map[int]bool {
	c := make(map[int]bool, len(m))
	for k := range m {
		c[k] = true
	}
	return c
}

func intersectIntSet(a, b map[int]bool) map[int]bool {
	c := map[int]bool{}
	for k := range a {
		if b[k] {
			c[k] = true
		}
	}
	return c
}

func intSetEqual(a, b map[int]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func isTransferOp(op string) bool {
	switch op {
	case "j", "jal", "jr", "ret":
		return true
	}
	_, _, _, ok := ic10asm.BranchInfo(op)
	return ok
}

func (s *structurer) buildBlocks(lines []icLine) {
	var blocks []*sBlock
	cur := &sBlock{entryLine: -1}
	flush := func() {
		if len(cur.labels) > 0 || len(cur.insns) > 0 || cur.term != nil {
			cur.index = len(blocks)
			blocks = append(blocks, cur)
			cur = &sBlock{entryLine: -1}
		}
	}
	var targetLines []int
	for ln := range s.d.labelAt {
		targetLines = append(targetLines, ln)
	}
	sort.Ints(targetLines)
	ti := 0
	prevLine := -1
	for _, l := range lines {
		if l.op == "" { // label line
			if len(cur.insns) > 0 || cur.term != nil {
				flush()
			}
			if cur.entryLine < 0 {
				cur.entryLine = l.num
			}
			cur.labels = append(cur.labels, s.d.labelsAt[l.num]...)
			cur.labelLines = append(cur.labelLines, l.num)
			if l.num > prevLine {
				prevLine = l.num
			}
			continue
		}
		if cur.term != nil {
			flush()
		}
		// Split at branch targets so generated labels land on the right
		// instruction. A target may sit on a blank line between two
		// instructions, so also split when one falls strictly between the
		// previous line and this one.
		for ti < len(targetLines) && targetLines[ti] <= l.num {
			if targetLines[ti] == l.num || targetLines[ti] > prevLine {
				flush()
			}
			ti++
		}
		if cur.entryLine < 0 {
			cur.entryLine = l.num
		}
		if isTransferOp(l.op) {
			lc := l
			cur.term = &lc
			flush()
			if l.num > prevLine {
				prevLine = l.num
			}
			continue
		}
		cur.insns = append(cur.insns, l)
		if l.num > prevLine {
			prevLine = l.num
		}
	}
	flush()
	s.blocks = blocks
	for bi, b := range s.blocks {
		for _, l := range b.insns {
			s.lineBlk[l.num] = bi
		}
		for _, ln := range b.labelLines {
			s.lineBlk[ln] = bi
		}
		// A block whose only instruction is its terminator (a bare branch) has
		// no body line, so map the terminator's line too. Otherwise a branch
		// targeting that block looks up an unset entry and resolves to block 0.
		if b.term != nil {
			s.lineBlk[b.term.num] = bi
		}
	}
	for ln := range s.lineBlk {
		s.lineKeys = append(s.lineKeys, ln)
	}
	sort.Ints(s.lineKeys)
	// Register every synthesized label (e.g. a target on a blank line) against
	// the block that resolves to it, so it is emitted where the flat form would.
	for t, name := range s.d.labelAt {
		if name == "" {
			continue
		}
		if bi, ok := s.blockAtLine(t); ok {
			s.blockLabels[bi] = append(s.blockLabels[bi], name)
		}
	}
}

// blockAtLine resolves a branch target line to a block. A target may be a blank
// or label-only line that no block owns, so fall back to the next instruction
// at or after it (matching where the flat form emits the label).
func (s *structurer) blockAtLine(line int) (int, bool) {
	if bi, ok := s.lineBlk[line]; ok && bi >= 0 {
		return bi, true
	}
	i := sort.SearchInts(s.lineKeys, line)
	if i < len(s.lineKeys) {
		return s.lineBlk[s.lineKeys[i]], true
	}
	return 0, false
}

func (s *structurer) labelIndex(term icLine) (int, bool) {
	t, ok := s.d.jumpTarget(term)
	if !ok {
		return 0, false
	}
	return s.blockAtLine(t)
}

func (s *structurer) findLoops() {
	// A back edge is a terminator in block j targeting block i with i <= j.
	// The loop spans [i, maxLatch].
	for j, b := range s.blocks {
		if b.term == nil {
			continue
		}
		t, ok := s.labelIndex(*b.term)
		if !ok || t > j {
			continue
		}
		// Function entries are not loop headers: tail-call state machines
		// look like loops but should stay as gotos.
		if s.jalTargets[t] {
			continue
		}
		if lp, exists := s.loops[t]; exists && j <= lp.end {
			continue
		}
		// Loops whose body contains a ret are usually tail-call state
		// machines; leave them as gotos.
		if s.loopHasRet(t, j) {
			continue
		}
		// Only structure a natural loop: blocks (header, end] must have no
		// predecessor outside [header, end], otherwise a call or state
		// transition enters the range mid-body and the loop is mis-structured.
		if !s.naturalLoop(t, j) {
			continue
		}
		s.loops[t] = &sLoop{header: t, end: j}
	}
}

// naturalLoop reports whether blocks [header, end] form a natural loop: only
// the header may have predecessors from outside the range (single entry).
func (s *structurer) naturalLoop(header, end int) bool {
	for k := header + 1; k <= end; k++ {
		for _, p := range s.pred[k] {
			if p < header || p > end {
				return false
			}
		}
	}
	return true
}

func (s *structurer) loopHasRet(header, latch int) bool {
	body := map[int]bool{header: true}
	stack := []int{latch}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if body[n] {
			continue
		}
		body[n] = true
		for _, p := range s.pred[n] {
			if !body[p] {
				stack = append(stack, p)
			}
		}
	}
	for n := range body {
		if b := s.blocks[n]; b.term != nil && b.term.op == "ret" {
			return true
		}
	}
	return false
}

func (s *structurer) line(text string) {
	for i := 0; i < s.indent; i++ {
		s.out.WriteString("    ")
	}
	s.out.WriteString(text)
	s.out.WriteByte('\n')
}

// emitTranslated falls back to the flat translation of a terminator.
func (s *structurer) emitTranslated(term icLine) {
	for _, stmt := range s.d.translate(term) {
		s.line(stmt)
	}
}

func (s *structurer) emitLabels(b *sBlock) {
	emitted := map[string]bool{}
	emit := func(n string) {
		if n == "" || emitted[n] || s.emittedLabels[n] {
			return
		}
		emitted[n] = true
		s.emittedLabels[n] = true
		s.line("label " + n + ":")
	}
	for _, n := range b.labels {
		emit(n)
	}
	if b.entryLine >= 0 {
		if name, ok := s.d.labelAt[b.entryLine]; ok {
			emit(name)
		}
	}
	for _, n := range s.blockLabels[b.index] {
		emit(n)
	}
}

// emitRegion structures blocks [start, end). suppress is a block index whose
// fall-through jump should be omitted, or -1.
func (s *structurer) emitRegion(start, end, suppress int) {
	i := start
	for i < end {
		if lp, ok := s.loops[i]; ok && lp.end < end {
			s.emitLoop(lp)
			i = lp.end + 1
			continue
		}
		i = s.emitBlock(i, end, suppress)
	}
}

func (s *structurer) emitBlock(i, end, suppress int) int {
	b := s.blocks[i]
	s.visit(i)
	s.emitLabels(b)
	for _, ins := range b.insns {
		for _, stmt := range s.d.translate(ins) {
			s.line(stmt)
		}
	}
	if b.term == nil {
		return i + 1
	}
	term := *b.term
	switch term.op {
	case "j":
		if len(term.args) > 0 && s.d.resolve(term.args[0]) == "ra" {
			s.line("ret")
			return i + 1
		}
		t, ok := s.labelIndex(term)
		if !ok {
			s.emitTranslated(term)
			return i + 1
		}
		if t == i+1 || t == suppress {
			return i + 1
		}
		s.line("goto " + s.target(term))
		return i + 1
	case "jal":
		if _, ok := s.labelIndex(term); !ok {
			s.emitTranslated(term)
			return i + 1
		}
		s.line("call " + s.target(term))
		return i + 1
	case "jr":
		if _, ok := s.labelIndex(term); !ok {
			s.emitTranslated(term)
			return i + 1
		}
		s.line("goto " + s.target(term))
		return i + 1
	case "ret":
		s.line("ret")
		return i + 1
	}

	cond, _, withRA, ok := ic10asm.BranchInfo(term.op)
	if !ok {
		return i + 1
	}
	t, hasTarget := s.labelIndex(term)
	if !hasTarget {
		s.emitTranslated(term)
		return i + 1
	}
	if withRA {
		if expr, ok := s.d.branchExpr(cond, term); ok {
			s.line(fmt.Sprintf("if %s { call %s }", expr, s.target(term)))
		} else {
			s.line("call " + s.target(term))
		}
		return i + 1
	}
	if t == suppress {
		if expr, ok := s.d.branchExpr(cond, term); ok {
			s.line(fmt.Sprintf("if %s { continue }", expr))
		}
		return i + 1
	}
	if t > i && t <= end {
		return s.emitIf(i, t, end, term, cond)
	}
	// Backward branch that is not a recognised loop header: keep a goto.
	if expr, ok := s.d.branchExpr(cond, term); ok {
		s.line(fmt.Sprintf("if %s { goto %s }", expr, s.target(term)))
	}
	return i + 1
}

func (s *structurer) emitIf(i, t, end int, term icLine, cond string) int {
	expr, exprOK := s.d.branchExpr(cond, term)
	inv, invOK := invertCond(cond)
	var invExpr string
	if invOK {
		invExpr, invOK = s.d.branchExpr(inv, term)
	}
	if !exprOK {
		// The branch condition could not be expressed; fall back to the flat
		// translation (which reports it as unsupported) rather than dropping it.
		s.emitTranslated(term)
		return i + 1
	}
	fallback := func() int {
		s.line(fmt.Sprintf("if %s { goto %s }", expr, s.target(term)))
		return i + 1
	}
	if !invOK {
		return fallback()
	}

	merge := s.lca(t, i+1)
	if merge < t || merge >= len(s.blocks) {
		// The post-dominator relation is degenerate (e.g. an infinite loop that
		// never exits, so no virtual exit is reachable and lca falls back to
		// it). Treat the branch target as the merge, i.e. an if-then; the
		// blocks after it are emitted by the enclosing region.
		merge = t
	}
	if merge < 0 || t <= i+1 {
		return fallback()
	}
	if !s.regionClosed(i+1, t, merge) || !s.regionClosed(t, merge, merge) {
		return fallback()
	}

	switch {
	case merge == t:
		s.line("if " + invExpr + " {")
		s.indent++
		s.emitRegion(i+1, t, -1)
		s.indent--
		s.line("}")
	default:
		s.line("if " + expr + " {")
		s.indent++
		s.emitRegion(t, merge, -1)
		s.indent--
		s.line("} else {")
		s.indent++
		s.emitRegion(i+1, t, -1)
		s.indent--
		s.line("}")
	}
	return merge
}

func (s *structurer) emitLoop(lp *sLoop) {
	// Recognise a loop whose header tests the exit condition first: the header
	// branch leaves the loop and there are no header instructions before it.
	header := s.blocks[lp.header]
	if header.term != nil && len(header.insns) == 0 {
		if cond, _, withRA, ok := ic10asm.BranchInfo(header.term.op); ok && !withRA {
			if t, ok := s.labelIndex(*header.term); ok && t > lp.end {
				// while-style loop: the branch leaves the loop when cond is true,
				// so the loop condition is its inverse. The header label/back edge
				// is implicit in `for`.
				if inv, ok := invertCond(cond); ok {
					if expr, ok := s.d.branchExpr(inv, *header.term); ok {
						s.line(fmt.Sprintf("for %s {", expr))
						s.indent++
						s.visit(lp.header)
						s.emitRegion(lp.header+1, lp.end+1, lp.header)
						s.indent--
						s.line("}")
						return
					}
				}
			}
		}
	}
	// General loop: for { ... }
	s.line("for {")
	s.indent++
	s.emitLoopBody(lp)
	s.indent--
	s.line("}")
}

func (s *structurer) emitLoopBody(lp *sLoop) {
	for i := lp.header; i <= lp.end; i++ {
		b := s.blocks[i]
		// A branch back to the loop header.
		if b.term != nil {
			_, _, withRA, isBr := ic10asm.BranchInfo(b.term.op)
			if t, ok := s.labelIndex(*b.term); ok && t == lp.header && (!isBr || !withRA) {
				s.visit(i)
				s.emitLabels(b)
				for _, ins := range b.insns {
					for _, stmt := range s.d.translate(ins) {
						s.line(stmt)
					}
				}
				if i == lp.end {
					// The latch's back edge is the loop's normal
					// iteration; falling through exits the loop. Even when the
					// branch condition has no inverse (e.g. bnan), keep the exit:
					// `if cond { continue }; break` is exact for any boolean cond.
					if cond, _, _, ok := ic10asm.BranchInfo(b.term.op); ok {
						if inv, ok := invertCond(cond); ok {
							if expr, ok := s.d.branchExpr(inv, *b.term); ok {
								s.line(fmt.Sprintf("if %s { break }", expr))
							}
						} else if expr, ok := s.d.branchExpr(cond, *b.term); ok {
							s.line(fmt.Sprintf("if %s { continue }", expr))
							s.line("break")
						}
					}
				} else if cond, _, _, ok := ic10asm.BranchInfo(b.term.op); ok {
					// An interior conditional back edge: taken means skip to
					// the next iteration.
					if expr, ok := s.d.branchExpr(cond, *b.term); ok {
						s.line(fmt.Sprintf("if %s { continue }", expr))
					}
				} else {
					// An interior unconditional back edge.
					s.line("continue")
				}
				continue
			}
		}
		// A branch to the loop exit becomes a break. A call (-al branch) is not
		// an exit even when it targets the block after the loop.
		if b.term != nil {
			if cond, _, withRA, ok := ic10asm.BranchInfo(b.term.op); ok && !withRA {
				if t, ok := s.labelIndex(*b.term); ok && t == lp.end+1 {
					s.visit(i)
					s.emitLabels(b)
					for _, ins := range b.insns {
						for _, stmt := range s.d.translate(ins) {
							s.line(stmt)
						}
					}
					if expr, ok := s.d.branchExpr(cond, *b.term); ok {
						s.line(fmt.Sprintf("if %s { break }", expr))
					}
					continue
				}
			}
		}
		// emitBlock may have consumed several blocks (e.g. an if/else); resume
		// at the block it returned.
		i = s.emitBlock(i, lp.end+1, -1) - 1
	}
}

func (s *structurer) target(term icLine) string {
	if t, ok := s.d.jumpTarget(term); ok {
		return s.d.labelOf(t)
	}
	return "?"
}

var inverseCond = map[string]string{
	"eq": "ne", "ne": "eq", "lt": "ge", "ge": "lt", "le": "gt", "gt": "le",
	"eqz": "nez", "nez": "eqz", "ltz": "gez", "gez": "ltz",
	"lez": "gtz", "gtz": "lez", "ap": "na", "na": "ap", "apz": "naz", "naz": "apz",
	"dns": "dse", "dse": "dns",
	"dnvl": "dvl", "dvl": "dnvl", "dnvs": "dvs", "dvs": "dnvs",
}

func invertCond(cond string) (string, bool) {
	c, ok := inverseCond[cond]
	return c, ok
}
