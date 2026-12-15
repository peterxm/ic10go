// Package decomp translates IC10 assembly into .icg source.
//
// It is a best-effort, faithful translation: control flow becomes label/goto/
// call/ret, registers become variables named r0..r15, aliases and defines are
// substituted, and the remaining instructions map onto .icg operators and
// builtins. Unsupported instructions are reported as warnings and emitted as
// comments.
package decomp

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"ic10go/internal/builtin"
	"ic10go/internal/ic10asm"
	"ic10go/internal/token"
)

// Warning describes an instruction that could not be translated.
type Warning struct {
	Line int
	Text string
}

type icLine struct {
	num  int
	op   string
	args []string
	raw  string
}

type decompiler struct {
	symbols    map[string]string
	labelsAt   map[int][]string
	nameToLine map[string]int
	labelAt    map[int]string
	endLabels  []string
	declared   map[string]bool
	usedLabels map[string]bool
	lineCount  int
	tmpN       int
	warnings   []Warning
	// bankLo/bankHi are the registers a dynamic indirect access can name; they
	// stay physical (reserveRegs + ireg/setIreg). noBank when there is none.
	bankLo, bankHi int
	// prefabs resolves numeric hashes back to prefab names; the game tables by
	// default, plus any mod packs the caller loaded.
	prefabs *builtin.Catalog
}

// sharedStackDirective marks the output's housing stack as shared, so the
// compiler keeps explicit housing-stack writes instead of treating them as
// private scratch. See the comment in decompile where it is emitted.
const sharedStackDirective = "// icg: shared-stack\n"

// usesHousingStack reports whether the program touches the housing stack: the
// 512 slots behind `db`, written by `put db`, `push`/`poke` and read by
// `get db`, `pop`/`peek`. Only such a program needs the shared-stack pragma.
func usesHousingStack(lines []icLine) bool {
	for _, l := range lines {
		switch l.op {
		case "push", "pop", "peek", "poke":
			return true
		case "get", "put":
			if len(l.args) > 0 && l.args[0] == "db" {
				return true
			}
		}
	}
	return false
}

// Options tune a decompilation. The zero value is the plain one: the embedded
// game tables and nothing else.
type Options struct {
	// Prefabs resolves numeric hashes to prefab names. A catalog with mod packs
	// lets a program that uses a mod's prefabs decompile to hash("Name") instead
	// of a bare number. Nil means builtin.Base().
	Prefabs *builtin.Catalog
}

// Decompile converts IC10 source into .icg source. Control flow is expressed
// with label/goto/call/ret.
func Decompile(src string) (string, []Warning, error) {
	return DecompileWith(src, Options{})
}

// DecompileWith is Decompile with options.
func DecompileWith(src string, opts Options) (string, []Warning, error) {
	return decompile(src, false, opts)
}

// DecompileStructured is like Decompile but attempts to recover structured
// control flow (if/else/for). It is best-effort and falls back to goto for
// patterns it cannot recognise.
func DecompileStructured(src string) (string, []Warning, error) {
	return DecompileStructuredWith(src, Options{})
}

// DecompileStructuredWith is DecompileStructured with options.
func DecompileStructuredWith(src string, opts Options) (string, []Warning, error) {
	return decompile(src, true, opts)
}

func decompile(src string, structured bool, opts Options) (string, []Warning, error) {
	prefabs := opts.Prefabs
	if prefabs == nil {
		prefabs = builtin.Base()
	}
	d := &decompiler{
		symbols:    map[string]string{},
		labelsAt:   map[int][]string{},
		nameToLine: map[string]int{},
		labelAt:    map[int]string{},
		usedLabels: map[string]bool{},
		prefabs:    prefabs,
	}

	raw := strings.Split(src, "\n")
	d.lineCount = len(raw)
	// Defines are position independent (measured in game 2026-10-18: a use above
	// `define LIMIT 42` still substitutes 42, and a duplicate is an ExtraDefine
	// error), so collect them before resolving any operand. Aliases bind in
	// source order and are applied as the walk reaches them.
	for _, l := range raw {
		text := strings.TrimSpace(ic10asm.StripComment(l))
		if text == "" || ic10asm.IsLabel(text) {
			continue
		}
		fields := ic10asm.Tokenize(text)
		if len(fields) >= 3 && strings.EqualFold(fields[0], "define") {
			d.symbols[fields[1]] = strings.Join(fields[2:], " ")
		}
	}
	var lines []icLine
	for i, l := range raw {
		text := strings.TrimSpace(ic10asm.StripComment(l))
		if text == "" {
			continue
		}
		if ic10asm.IsLabel(text) {
			name := strings.TrimSuffix(text, ":")
			clean := d.cleanLabel(name)
			d.labelsAt[i] = append(d.labelsAt[i], clean)
			d.nameToLine[name] = i
			d.nameToLine[clean] = i
			lines = append(lines, icLine{num: i, raw: text})
			continue
		}
		fields := ic10asm.Tokenize(text)
		op := strings.ToLower(fields[0])
		args := fields[1:]
		switch op {
		case "define":
			continue // collected above (position independent)
		case "alias":
			if len(args) >= 2 {
				d.symbols[args[0]] = args[1]
			}
			continue
		}
		// Bind aliases as of this line. A real program re-aliases a name to
		// change which device it means, and the lines above the rebinding keep
		// the old binding (seen in a dish controller: `alias dish d0` ... `alias
		// dish d0`/`jr 2`/`alias dish d1` -- the first three writes are d0's, the
		// rest are d1's). Substituting the final binding into the whole program
		// would flatten that to one device.
		for j, a := range args {
			args[j] = d.resolve(a)
		}
		lines = append(lines, icLine{num: i, op: op, args: args, raw: text})
	}

	// Assign labels to every jump target.
	targets := map[int]bool{}
	for _, l := range lines {
		if t, ok := d.jumpTarget(l); ok {
			targets[t] = true
		}
	}
	// Sorted, not map order: two targets can land on the same instruction (both
	// the alias line and the line after it resolve to the next real instruction),
	// and the first one processed names the shared label. Left to map order the
	// output named it L15 or L16 at random, and the flat emitter could then print
	// a goto to a label it had dropped.
	order := make([]int, 0, len(targets))
	for t := range targets {
		order = append(order, t)
	}
	sort.Ints(order)
	for _, t := range order {
		if names := d.labelsAt[t]; len(names) > 0 {
			d.labelAt[t] = names[0]
			continue
		}
		name := d.cleanLabel(fmt.Sprintf("L%d", t))
		// A target outside the program (negative, or past the last line) has no
		// instruction to land on: it halts, so give it an end label.
		if t < 0 || (d.lineCount > 0 && t >= d.lineCount) {
			d.labelAt[t] = name
			d.endLabels = append(d.endLabels, name)
			continue
		}
		if next, ok := d.nextLine(lines, t); ok && next == t {
			d.labelAt[t] = name
			continue
		} else if ok {
			// The target does not land on an emitted instruction (a directive
			// or blank line): attach the label to the next instruction, reusing
			// the name already attached there.
			if names := d.labelsAt[next]; len(names) > 0 {
				d.labelAt[t] = names[0]
			} else {
				d.labelAt[t] = name
				d.labelsAt[next] = append(d.labelsAt[next], name)
			}
			continue
		}
		// Past the last instruction: a jump here ends the program.
		d.labelAt[t] = name
		d.endLabels = append(d.endLabels, name)
	}

	var b strings.Builder
	// A decompiled program's housing stack ("db") may be an interface: the
	// original IC10 could have been one chip of a multi-chip system that
	// publishes values for others to read. The compiler otherwise treats a
	// single-chip program's stack as private and may drop housing-stack writes
	// that the program never reads back, silently deleting the published data
	// (a `put db N v` loader compiles to nothing). Mark the output shared only
	// when the program actually touches the housing stack; most programs do not,
	// and for them the directive is noise that also pins the stack layout.
	if usesHousingStack(lines) {
		b.WriteString(sharedStackDirective)
	}
	b.WriteString("func main() {\n")
	d.bankLo, d.bankHi = noBank, noBank
	if line, has := dynamicIndirect(lines); has {
		lo, hi, ok := d.indirectBank(lines)
		if !ok {
			// A register written through a pointer the analysis cannot bound
			// cannot be modelled: the variable translation may read the wrong
			// register. Report it rather than emitting silently wrong code.
			d.warnings = append(d.warnings, Warning{Line: line, Text: "register access through an unbounded pointer"})
		} else {
			d.bankLo, d.bankHi = lo, hi
			fmt.Fprintf(&b, "    // registers written through a runtime pointer stay physical\n    reserveRegs(%d, %d)\n", lo, hi)
		}
	}
	d.declared = map[string]bool{}
	regs := d.readFirstRegisters(lines)
	if structured {
		// Structuring may reorder emission, so declare every register up front.
		regs = d.allRegisters(lines)
	}
	for _, r := range regs {
		if d.bankReg(r) {
			continue // a physical register: no variable, and it starts at 0
		}
		d.declared[r] = true
		fmt.Fprintf(&b, "    var %s = 0\n", r)
	}
	if structured {
		if code := d.structure(lines); code != "" {
			b.WriteString(code)
		} else {
			// Structuring could not be trusted; fall back to the flat form.
			d.flat(&b, lines)
		}
	} else {
		var fb strings.Builder
		d.flat(&fb, lines)
		b.WriteString(dropUnusedLabels(fb.String()))
	}
	for _, n := range d.endLabels {
		fmt.Fprintf(&b, "    label %s:\n", n)
	}
	if len(d.endLabels) > 0 {
		// A jump past the last instruction halts the IC.
		b.WriteString("    jump(9999)\n")
	}
	b.WriteString("}\n")
	return b.String(), d.warnings, nil
}

// flat emits the program with explicit labels and gotos.
func (d *decompiler) flat(b *strings.Builder, lines []icLine) {
	for _, l := range lines {
		names := d.labelsAt[l.num]
		for _, n := range names {
			fmt.Fprintf(b, "    label %s:\n", n)
		}
		if name, ok := d.labelAt[l.num]; ok && !containsString(names, name) {
			fmt.Fprintf(b, "    label %s:\n", name)
		}
		if l.op == "" {
			continue
		}
		for _, s := range d.translate(l) {
			fmt.Fprintf(b, "    %s\n", s)
		}
	}
}

// ---------------------------------------------------------------------------
// Parsing helpers
// ---------------------------------------------------------------------------

// containsString reports whether list contains s.
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (d *decompiler) resolve(s string) string {
	for i := 0; i < 10; i++ {
		v, ok := d.symbols[s]
		if !ok {
			return s
		}
		s = v
	}
	return s
}

func (d *decompiler) operand(s string) string {
	s = d.resolve(s)
	if derefs, base, ok := ic10asm.IndirectParts(s); ok {
		// `rrN` -> ireg(rN); `rrrN` -> ireg(ireg(rN)); each extra r nests once.
		inner := base
		for j := 0; j < derefs; j++ {
			inner = "ireg(" + inner + ")"
		}
		return inner
	}
	if d.bankReg(s) {
		// A bank register is physical: read it directly (ireg with a constant
		// pointer is the zero-copy form).
		i, _ := bankRegIndex(s)
		return fmt.Sprintf("ireg(%d)", i)
	}
	// A label used as a value is its line number; .icg expresses that with the
	// label itself, which the compiler resolves against its own layout. Names
	// that are something else in operand position (a logic type, a port, a
	// number, ...) keep their meaning.
	if line, ok := d.nameToLine[s]; ok && !knownOperandNames[s] && !isNumberOperand(s) &&
		!isPortName(s) && !isCallLike(s) && !isStringLiteral(s) {
		return d.labelOf(line)
	}
	// A bare identifier the compiler does not know (a game special register such
	// as `rgas`, a reagent name, ...) is emitted verbatim through raw(), so the
	// instruction is preserved instead of being dropped.
	if isBareIdent(s) && !d.valueOperandOK(s) {
		return "raw(" + strconv.Quote(s) + ")"
	}
	return normalizeCall(d.normalizeHash(normalizeNumber(s)))
}

// isBareIdent reports whether s is a plain identifier (letters, digits and
// underscores, not starting with a digit).

// normalizeHash rewrites a numeric prefab hash back to hash("Name") when the
// value is a known prefab. It is semantically identical but far more readable.
func (d *decompiler) normalizeHash(s string) string {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return s
	}
	if name, ok := d.prefabs.PrefabName(uint32(int32(v))); ok {
		return "hash(" + strconv.Quote(name) + ")"
	}
	return s
}

// normalizeNumber rewrites IC10 literals that .icg's lexer rejects: leading-dot
// (.85) and trailing-dot (1.) forms, and the native $hex / %bin prefixes
// (which .icg spells 0x / 0b).
func normalizeNumber(s string) string {
	if strings.HasPrefix(s, "$") {
		return "0x" + s[1:]
	}
	if strings.HasPrefix(s, "%") {
		return "0b" + s[1:]
	}
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	rest := s[i:]
	if rest == "" {
		return s
	}
	if rest[0] == '.' {
		if len(rest) > 1 && isDigitByte(rest[1]) {
			return s[:i] + "0" + rest
		}
		return s
	}
	if rest[len(rest)-1] == '.' {
		for j := 0; j < len(rest)-1; j++ {
			if !isDigitByte(rest[j]) {
				return s
			}
		}
		return s[:len(s)-1]
	}
	return s
}

func isDigitByte(c byte) bool { return c >= '0' && c <= '9' }

func isBareIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z'):
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// normalizeCall lower-cases the IC10 HASH()/STR() functions to the .icg names.
func normalizeCall(s string) string {
	upper := strings.ToUpper(s)
	switch {
	case strings.HasPrefix(upper, "HASH("):
		return "hash(" + s[len("HASH("):]
	case strings.HasPrefix(upper, "STR("):
		return "str(" + s[len("STR("):]
	}
	return s
}

func (d *decompiler) newTmp() string {
	d.tmpN++
	return fmt.Sprintf("t%d", d.tmpN)
}

func isReg(s string) bool {
	if s == "ra" || s == "sp" {
		return true
	}
	if len(s) >= 2 && s[0] == 'r' {
		if n, err := strconv.Atoi(s[1:]); err == nil && n >= 0 && n < 16 {
			return true
		}
	}
	return false
}

// isIndirect reports whether s is an indirect register operand: `rrN` names the
// register whose index is rN's value, `rrrN` dereferences once more, and so on.
func isIndirect(s string) bool {
	_, _, ok := ic10asm.IndirectParts(s)
	return ok
}

func isDirectReg(s string) bool {
	if len(s) >= 2 && s[0] == 'r' {
		if n, err := strconv.Atoi(s[1:]); err == nil && n >= 0 && n < 16 {
			return true
		}
	}
	return false
}

func regNum(s string) int {
	n, _ := strconv.Atoi(s[1:])
	return n
}

// destOps lists instructions whose first argument is a register destination.
var destOps = map[string]bool{
	"move": true, "l": true, "lr": true, "ls": true, "lb": true, "lbn": true, "lbs": true, "lbns": true,
	"pop": true, "peek": true, "get": true, "getd": true, "rmap": true, "sdse": true, "sdns": true,
	"not": true, "abs": true, "sgn": true, "sqrt": true, "exp": true, "log": true,
	"floor": true, "ceil": true, "round": true, "trunc": true, "rand": true,
	"sin": true, "cos": true, "tan": true, "asin": true, "acos": true, "atan": true,
	"add": true, "sub": true, "mul": true, "div": true, "mod": true, "pow": true,
	"atan2": true, "min": true, "max": true, "sla": true, "srl": true, "rol": true,
	"ror": true, "and": true, "or": true, "xor": true, "nor": true, "sll": true, "sra": true,
	"seq": true, "sne": true, "slt": true, "sle": true, "sgt": true, "sge": true,
	"seqz": true, "snez": true, "sltz": true, "slez": true, "sgtz": true, "sgez": true,
	"snan": true, "snanz": true, "sap": true, "sna": true, "sapz": true, "snaz": true,
	"select": true, "clamp": true, "lerp": true, "ext": true, "ins": true,
}

// allRegisters returns every direct register referenced by the program, sorted.
func (d *decompiler) allRegisters(lines []icLine) []string {
	set := map[string]bool{}
	for _, l := range lines {
		for _, a := range l.args {
			r := d.resolve(a)
			for _, rr := range operandRegs(r) {
				set[rr] = true
			}
		}
	}
	regs := make([]string, 0, len(set))
	for r := range set {
		regs = append(regs, r)
	}
	sort.Slice(regs, func(i, j int) bool { return regNum(regs[i]) < regNum(regs[j]) })
	return regs
}

// operandRegs returns every physical register named by an operand, including
// the port register in drN and the pointer register in rrN/rrrN.
func operandRegs(s string) []string {
	var out []string
	add := func(r string) {
		if isDirectReg(r) {
			out = append(out, r)
		}
	}
	if isDirectReg(s) {
		add(s)
	}
	if len(s) >= 2 && s[0] == 'd' {
		rest := s[1:]
		if isDirectReg(rest) {
			add(rest)
		} else if _, base, ok := ic10asm.IndirectParts(rest); ok {
			add(base)
		}
	}
	if _, base, ok := ic10asm.IndirectParts(s); ok {
		add(base)
	}
	return out
}

// readFirstRegisters returns the direct registers that are read before being
// written, sorted. Only these need an explicit declaration; other registers
// are declared with := at their first assignment.
func (d *decompiler) readFirstRegisters(lines []icLine) []string {
	written := map[string]bool{}
	readFirst := map[string]bool{}
	for _, l := range lines {
		if l.op == "" {
			continue
		}
		// Instructions that will be emitted as a comment neither read nor
		// write their registers, so they must not suppress a declaration.
		if d.dropped(l) {
			continue
		}
		hasDest := destOps[l.op]
		// Uses are read before the destination is written. "ins" reads its
		// destination as well (IC10 read-modify-write), so it is not skipped.
		for i, a := range l.args {
			if hasDest && i == 0 && l.op != "ins" {
				continue
			}
			r := d.resolve(a)
			for _, rr := range operandRegs(r) {
				if !written[rr] {
					readFirst[rr] = true
				}
			}
		}
		if hasDest {
			if len(l.args) > 0 {
				if r := d.resolve(l.args[0]); isDirectReg(r) {
					written[r] = true
				}
			}
		}
	}
	regs := make([]string, 0, len(readFirst))
	for r := range readFirst {
		regs = append(regs, r)
	}
	sort.Slice(regs, func(i, j int) bool { return regNum(regs[i]) < regNum(regs[j]) })
	return regs
}

// ---------------------------------------------------------------------------
// Jump targets
// ---------------------------------------------------------------------------

func (d *decompiler) jumpTarget(l icLine) (int, bool) {
	switch l.op {
	case "j":
		return d.absolute(l, 0)
	case "jal":
		return d.absolute(l, 0)
	case "jr":
		if len(l.args) == 1 {
			if v, err := strconv.Atoi(d.resolve(l.args[0])); err == nil {
				return l.num + v, true
			}
		}
		return 0, false
	}
	cond, relative, _, ok := ic10asm.BranchInfo(l.op)
	if !ok {
		return 0, false
	}
	idx := ic10asm.TargetIndex(cond)
	if len(l.args) <= idx {
		return 0, false
	}
	if relative {
		if v, err := strconv.Atoi(d.resolve(l.args[idx])); err == nil {
			return l.num + v, true
		}
		return 0, false
	}
	return d.absolute(l, idx)
}

func (d *decompiler) absolute(l icLine, idx int) (int, bool) {
	if len(l.args) <= idx {
		return 0, false
	}
	arg := d.resolve(l.args[idx])
	if line, ok := d.nameToLine[arg]; ok {
		return line, true
	}
	if v, err := strconv.Atoi(arg); err == nil {
		return v, true
	}
	return 0, false
}

func (d *decompiler) labelOf(line int) string {
	if name, ok := d.labelAt[line]; ok {
		return name
	}
	// A label that is not a jump target still has a source name; use it so a
	// label used as a value (its line number) resolves to a defined label.
	if names := d.labelsAt[line]; len(names) > 0 {
		return names[0]
	}
	return fmt.Sprintf("L%d", line)
}

// cleanLabel turns an IC10 label name into a valid, unique .icg identifier.
// IC10 labels may contain characters such as '-' or '.' that .icg rejects.
func (d *decompiler) cleanLabel(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if s == "" {
		s = "L"
	}
	if r := rune(s[0]); !(r == '_' || unicode.IsLetter(r)) {
		s = "L" + s
	}
	// A label must not collide with a .icg keyword (e.g. an IC10 label named
	// "return" or "for"): suffix it so the decompiled source still parses.
	if token.Lookup(s) != token.Ident {
		s += "_"
	}
	base := s
	for i := 2; d.usedLabels[s]; i++ {
		s = fmt.Sprintf("%s_%d", base, i)
	}
	d.usedLabels[s] = true
	return s
}

// nextLine returns the smallest emitted instruction line at or after t.
func (d *decompiler) nextLine(lines []icLine, t int) (int, bool) {
	best := -1
	for _, l := range lines {
		if l.num >= t && (best == -1 || l.num < best) {
			best = l.num
		}
	}
	return best, best != -1
}
