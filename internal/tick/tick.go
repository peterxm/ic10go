// Package tick analyses an IC10 program's per-tick instruction budget.
//
// The game runs a chip for at most 128 instructions per tick and ends the tick
// early at yield/sleep. A loop whose body (between two yields) can execute more
// than 128 instructions therefore spills across ticks, so a "run this loop once
// per tick" design only holds while the worst-case path fits.
//
// Analyze walks the control-flow graph and, for every yield/sleep-delimited
// segment, computes the worst-case number of instructions along any path to the
// next tick boundary. It bounds loops by the budget itself: a path may execute
// at most limit instructions before we stop, so a segment whose worst case
// exceeds the budget is reported as exceeding it without needing an exact trip
// count. Segments that fit are exact. It works on compiled .icg output and on
// hand-written IC10 alike (both parse through internal/vm).
package tick

import (
	"fmt"
	"ic10go/internal/builtin"
	"sort"
	"strconv"
	"strings"

	"ic10go/internal/ic10asm"
	"ic10go/internal/vm"
)

// DefaultLimit is the game's per-tick instruction budget (ProgrammableChip).
const DefaultLimit = 128

// maxTrackedLoops bounds how many loop back edges carry an iteration count in
// the bounded walk. Loops beyond it simply rely on the budget cap.
const maxTrackedLoops = 8

// maxDPStates caps the bounded walk's state space (the product of the tracked
// loop iteration counts). Additional loops fall back to the budget cap, which
// keeps the analysis linear in the program size.
const maxDPStates = 200000

// Options configures Analyze.
type Options struct {
	// Limit is the per-tick instruction budget (0 = DefaultLimit).
	Limit int
	// LineMap maps a 1-based IC10 line to the 1-based source line it came from
	// (0 = unknown). When set, segments and loops also report their source line,
	// and the worst-case path carries a parallel source-line list.
	LineMap []int
}

// Segment is one yield/sleep-delimited run of the program.
type Segment struct {
	Start    int   `json:"start"`              // 0-based line of the first instruction
	Barrier  int   `json:"barrier"`            // 0-based line of the terminating yield/sleep, or -1
	Cost     int   `json:"cost"`               // worst-case instructions; Limit+1 means "exceeds"
	Exceeds  bool  `json:"exceeds"`            // Cost > Limit (the exact count is unknown)
	Path     []int `json:"path,omitempty"`     // one worst-case path (line numbers)
	Indirect bool  `json:"indirect,omitempty"` // a computed branch target was hit

	// Source* are filled when Options.LineMap is set: the 1-based source line of
	// Start / Barrier / the dominant loop header, and the mapped worst-case path.
	Source         int   `json:"source,omitempty"`
	BarrierSource  int   `json:"barrierSource,omitempty"`
	SourcePath     []int `json:"sourcePath,omitempty"`
	Dominant       int   `json:"dominant,omitempty"`       // 0-based header of the loop that dominates this segment (-1 = none)
	DominantSource int   `json:"dominantSource,omitempty"` // source line of Dominant
	DominantCost   int   `json:"dominantCost,omitempty"`   // estimated instructions from that loop

	// Duplicates lists device targets this segment writes twice within one pass
	// over its worst-case path (one loop iteration when a loop dominates), with
	// no read of that device in between. Only filled for segments that exceed
	// the budget, where such a write is a merge candidate.
	Duplicates []DupWrite `json:"duplicates,omitempty"`

	// Idle marks a segment that only yields and jumps: the chip spends a whole
	// tick there. Two yields in a row look exactly like this, and they make the
	// loop run at half rate (a bare single-yield segment has cost 1 and is not
	// idle in this sense).
	Idle bool `json:"idle,omitempty"`

	// Poll marks a segment with no yield at all whose dominant loop is tiny and
	// only reads devices: the chip spins in it until a value changes, spending
	// the whole tick re-reading. A yield inside the loop makes it check once per
	// tick instead.
	Poll bool `json:"poll,omitempty"`

	// WriteTargets counts the distinct device targets written in one pass over
	// the worst-case path (device+logic, plus the slot for slot writes). A high
	// number is what the group-guard advice talks about: many device writes that
	// repeat every tick. Only filled for segments that exceed the budget.
	WriteTargets int `json:"writeTargets,omitempty"`
}

// DupWrite is a device target written more than once in one pass. The
// intermediate writes are invisible to the program (the last one wins), but the
// device itself still sees them, so a deliberate pulse looks the same — merge
// only when it is not intentional.
type DupWrite struct {
	Target string `json:"target"`           // e.g. d0.On, d1.Setting[3]
	Lines  []int  `json:"lines"`            // IC10 lines that write it, in order
	Source []int  `json:"source,omitempty"` // their source lines (with Options.LineMap)
}

// Loop is a natural loop found in the program (informational).
type Loop struct {
	Header  int  `json:"header"`           // 0-based line of the loop header (branch back target)
	Latch   int  `json:"latch"`            // 0-based line of the branch that jumps back
	Start   int  `json:"start"`            // lowest line in the loop body
	End     int  `json:"end"`              // highest line in the loop body
	Body    int  `json:"body"`             // worst-case (longest) instructions in one iteration
	BodyMin int  `json:"bodyMin"`          // best-case (shortest) instructions in one iteration
	Trips   int  `json:"trips"`            // detected constant trip count, or 0 when unknown
	Spans   bool `json:"spans,omitempty"`  // the loop contains a yield/sleep and so spans ticks
	Source  int  `json:"source,omitempty"` // 1-based source line of Header (with Options.LineMap)
	// SourceStart / SourceEnd are the 1-based source lines of Start / End (with
	// Options.LineMap), for highlighting the loop's range in an editor.
	SourceStart int `json:"sourceStart,omitempty"`
	SourceEnd   int `json:"sourceEnd,omitempty"`
}

// Report is the analysis result.
type Report struct {
	Limit    int       `json:"limit"`
	Lines    int       `json:"lines"`
	Segments []Segment `json:"segments"`
	Loops    []Loop    `json:"loops"`
	Indirect bool      `json:"indirect,omitempty"` // any unresolved computed target was hit

	// TicksPerRound estimates how many ticks the loop that spans ticks needs for
	// one round: ceil(body/limit) of its largest spanning loop, so 1 means the
	// loop finishes within a tick. This is the number a user cares about ("how
	// slow is my control loop"), unlike the raw instruction count.
	TicksPerRound int `json:"ticksPerRound"`

	// Dynamic, when set, is a measured run (the CLI's --run N): how many
	// instructions each tick actually executed. The static analysis reports the
	// worst path; this is what the program does in practice, and the two
	// together say whether an overrun is a hot loop or a rarely-taken path.
	Dynamic *Dynamic `json:"dynamic,omitempty"`
}

// Dynamic is a measured per-tick run.
type Dynamic struct {
	Ticks  int     `json:"ticks"`
	Max    int     `json:"max"`
	Avg    float64 `json:"avg"`
	Halted int     `json:"halted,omitempty"` // tick it halted on, if it did
}

type node struct {
	line    int
	op      string
	args    []string
	succ    []int // successors within a tick (barrier/halt nodes have none)
	weight  int   // instruction cost of the node (0 = 1); a summarized call costs 1 + the callee
	barrier bool
	halt    bool
	// dsucc adds the barrier continuation (the instruction after yield/sleep) so
	// dominance and loop detection see the whole program, not a graph cut at
	// every tick boundary. The bounded walk uses succ, not dsucc.
	dsucc    []int
	indirect bool
	// raReturn marks an indirect `j ra` / `jr ra`: its targets are refined from a
	// forward analysis of the possible constant `ra` values, falling back to the
	// conservative set of every call return site.
	raReturn bool
}

// raSet is the set of constant line numbers the `ra` register can hold at a
// program point. unknown means "not a known constant", so the caller falls back
// to the conservative return-site set.
type raSet struct {
	unknown bool
	vals    map[int]bool
}

func raClone(s raSet) raSet {
	if s.unknown {
		return raSet{unknown: true}
	}
	out := raSet{vals: make(map[int]bool, len(s.vals))}
	for v := range s.vals {
		out.vals[v] = true
	}
	return out
}

func raMerge(a, b raSet) raSet {
	if a.unknown || b.unknown {
		return raSet{unknown: true}
	}
	out := raSet{vals: make(map[int]bool, len(a.vals)+len(b.vals))}
	for v := range a.vals {
		out.vals[v] = true
	}
	for v := range b.vals {
		out.vals[v] = true
	}
	return out
}

func raEqual(a, b raSet) bool {
	if a.unknown != b.unknown || len(a.vals) != len(b.vals) {
		return false
	}
	for v := range a.vals {
		if !b.vals[v] {
			return false
		}
	}
	return true
}

// Analyze parses src as IC10 and reports its per-tick budget. limit <= 0 uses
// DefaultLimit.
func Analyze(src string, limit int) (*Report, error) {
	return AnalyzeOpts(src, Options{Limit: limit})
}

// AnalyzeOpts is Analyze with explicit options.
func AnalyzeOpts(src string, opts Options) (*Report, error) {
	if opts.Limit <= 0 {
		opts.Limit = DefaultLimit
	}
	prog, err := vm.Parse(src)
	if err != nil {
		return nil, err
	}
	return analyzeProg(prog, opts)
}

func analyzeProg(prog *vm.Program, opts Options) (*Report, error) {
	limit := opts.Limit
	srcOf := func(line int) int {
		// line is 0-based; LineMap is 1-based.
		if len(opts.LineMap) == 0 || line < 0 {
			return 0
		}
		i := line + 1
		if i >= len(opts.LineMap) {
			return 0
		}
		return opts.LineMap[i]
	}
	instrs := prog.Instrs
	lines := make([]int, 0, len(instrs))
	for i, ins := range instrs {
		if ins != nil {
			lines = append(lines, i)
		}
	}
	if len(lines) == 0 {
		return &Report{Limit: limit, Lines: 0}, nil
	}

	next := func(i int) int {
		for j := i + 1; j < len(instrs); j++ {
			if instrs[j] != nil {
				return j
			}
		}
		return -1
	}

	// norm moves a resolved target onto the next real instruction: a label sits
	// on a blank/comment line of its own, but only instruction lines have nodes.
	norm := func(t int) (int, bool) {
		if t < 0 {
			return 0, false
		}
		for t < len(instrs) && instrs[t] == nil {
			t++
		}
		if t >= len(instrs) {
			return 0, false
		}
		return t, true
	}

	// resolveTargetInfo reports (target, resolved, literal). A literal target
	// outside the instruction list is a deliberate halt (codegen uses
	// len(lines)+1 / jump(9999) as halt markers), not an unresolved indirect
	// jump. Labels are always resolved via norm.
	resolveTargetInfo := func(cur int, s string) (int, bool, bool) {
		if l, ok := prog.Labels[s]; ok {
			t, rok := norm(l)
			return t, rok, false
		}
		if v, err := strconv.Atoi(s); err == nil {
			t, rok := norm(v)
			return t, rok, true
		}
		return 0, false, false
	}
	resolveTarget := func(cur int, s string) (int, bool) {
		t, ok, _ := resolveTargetInfo(cur, s)
		return t, ok
	}

	// Return sites of call-like jumps (jal / -al) and hand-rolled / tail calls
	// (`move ra <line>`). An indirect `j ra` / `jr` connects to these rather than
	// every line, so outlined functions don't explode the walk.
	var calls []int
	for _, i := range lines {
		ins := instrs[i]
		if ins.Op == "jal" {
			calls = append(calls, next(i))
			continue
		}
		if _, _, withRA, ok := ic10asm.BranchInfo(ins.Op); ok && withRA {
			calls = append(calls, next(i))
			continue
		}
		if ins.Op == "move" && len(ins.Args) == 2 && ins.Args[0] == "ra" {
			if t, ok := resolveTarget(i, ins.Args[1]); ok {
				calls = append(calls, t)
			}
		}
	}

	// jrTableTargets recognises the verified codegen jump-table idiom:
	//
	//	sltz rA idx        # idx = tag - lo
	//	sgt  rB idx K      # K = hi - lo
	//	or   rB rA rB      # rB = (idx < 0) | (idx > K)
	//	bnez rB out        # out of range -> default arm
	//	add  idx idx 1
	//	jr   idx           # relative: lands on line jr+1 .. jr+K+1
	//	j <case0>          # exactly K+1 consecutive absolute `j` lines
	//	...
	//
	// When the lines match exactly (every operand line a real instruction, no
	// label or blank line holes the run), reaching the `jr` proves idx is in
	// [0, K] — ±Inf is caught by sgt — so the successors are exactly the entry
	// lines, and each entry contributes its own `j` to the path cost. A NaN idx
	// would slip past the checks, but no line count can be derived from it: the
	// VM faults the chip (pc out of range) rather than continuing, and the game
	// does not resume execution at a computable instruction either, so the
	// entry set stays an upper bound on instructions executed per tick.
	//
	// Anything the shape does not prove keeps the old conservative handling:
	// a jump-table-shaped but unproven `jr` is reported as indirect and its
	// successors widened, because for "does this fit the budget" a false
	// underestimate is worse than an overestimate (docs/fast-statemachine.md §2.4).
	jrTableTargets := func(i int) ([]int, bool) {
		if i < 5 || i+1 >= len(instrs) {
			return nil, false
		}
		arg := func(j int) (*vm.Instr, bool) {
			if j < 0 || j >= len(instrs) {
				return nil, false
			}
			ins := instrs[j]
			return ins, ins != nil
		}
		isReg := func(s string) bool {
			if len(s) < 2 || s[0] != 'r' {
				return false
			}
			for _, c := range s[1:] {
				if c < '0' || c > '9' {
					return false
				}
			}
			return true
		}
		one := func(j int, op string, n int) (*vm.Instr, bool) {
			ins, ok := arg(j)
			if !ok || ins.Op != op || len(ins.Args) != n {
				return nil, false
			}
			return ins, true
		}
		// combines reports whether an `or` instruction writes dst and reads a
		// and b (in either operand order).
		combines := func(ins *vm.Instr, dst, a, b string) bool {
			if ins == nil || ins.Op != "or" || len(ins.Args) != 3 || ins.Args[0] != dst {
				return false
			}
			return (ins.Args[1] == a && ins.Args[2] == b) ||
				(ins.Args[1] == b && ins.Args[2] == a)
		}
		idx := instrs[i].Args[0]
		if !isReg(idx) || idx == "ra" {
			return nil, false
		}
		// add idx idx 1
		a, ok := one(i-1, "add", 3)
		if !ok || a.Args[0] != idx || a.Args[1] != idx || a.Args[2] != "1" {
			return nil, false
		}
		// bnez flag <anything>: the branch that gates the table must test the
		// register holding the combined out-of-range/guard result.
		b, ok := one(i-2, "bnez", 2)
		if !ok || !isReg(b.Args[0]) {
			return nil, false
		}
		flag := b.Args[0]

		// checkBounds validates the exact bounds sequence ending at base:
		//
		//	sltz rL checked
		//	sgt  rG checked K
		//	or   out rL rG
		//
		// and returns the checked register, K, and whether the shape matched.
		checkBounds := func(orIdx int, out string) (checked string, k int, ok bool) {
			g, ok := one(orIdx-1, "sgt", 3)
			if !ok || !isReg(g.Args[0]) || !isReg(g.Args[1]) {
				return "", 0, false
			}
			k, err := strconv.Atoi(g.Args[2])
			if err != nil || k < 0 {
				return "", 0, false
			}
			l, ok := one(orIdx-2, "sltz", 2)
			if !ok || !isReg(l.Args[0]) || !isReg(l.Args[1]) || l.Args[0] == g.Args[0] {
				return "", 0, false
			}
			if l.Args[1] != g.Args[1] {
				return "", 0, false
			}
			checked = g.Args[1]
			// The comparison outputs and the combined result must not clobber
			// the checked value before the add/jr uses it.
			if l.Args[0] == checked || g.Args[0] == checked || out == checked {
				return "", 0, false
			}
			bo, ok := one(orIdx, "or", 3)
			if !ok || !combines(bo, out, l.Args[0], g.Args[0]) {
				return "", 0, false
			}
			return checked, k, true
		}
		// writes reports whether ins writes reg (first operand destination).
		writes := func(ins *vm.Instr, reg string) bool {
			return ins != nil && regDestOps[ins.Op] && len(ins.Args) > 0 && ins.Args[0] == reg
		}
		intConst := func(s string) bool {
			_, err := strconv.Atoi(s)
			return err == nil
		}
		// relates reports whether checked is defined from gtag by an integer
		// translation (checked = gtag +/- integer), preserving integrality.
		relates := func(ins *vm.Instr, checked, gtag string) bool {
			if ins == nil || len(ins.Args) < 2 || ins.Args[0] != checked {
				return false
			}
			switch ins.Op {
			case "move":
				return len(ins.Args) == 2 && ins.Args[1] == gtag
			case "sub", "add":
				if len(ins.Args) != 3 {
					return false
				}
				return (ins.Args[1] == gtag && intConst(ins.Args[2])) ||
					(ins.Args[2] == gtag && intConst(ins.Args[1]))
			}
			return false
		}

		var checked string
		var K int
		o, hasOuter := one(i-3, "or", 3)
		if !hasOuter || o.Args[0] != flag {
			return nil, false
		}
		sn, okSN := one(i-4, "sne", 3)
		tr, okTR := one(i-5, "trunc", 2)
		if okSN && okTR && isReg(sn.Args[0]) && isReg(tr.Args[0]) &&
			isReg(sn.Args[1]) && sn.Args[1] == tr.Args[1] && sn.Args[2] == tr.Args[0] {
			// Guarded form: `or flag bad0 nonInt`, where bad0 comes from the
			// bounds `or` two instructions above and nonInt from sne/trunc.
			if tr.Args[0] == tr.Args[1] {
				return nil, false // trunc in place cannot prove integrality
			}
			bad0 := ""
			if o.Args[1] == sn.Args[0] && isReg(o.Args[2]) {
				bad0 = o.Args[2]
			} else if o.Args[2] == sn.Args[0] && isReg(o.Args[1]) {
				bad0 = o.Args[1]
			} else {
				return nil, false
			}
			if bad0 == sn.Args[0] || bad0 == tr.Args[0] {
				return nil, false // guard or trunc would clobber the bounds result
			}
			checked, K, ok = checkBounds(i-6, bad0)
			if !ok {
				return nil, false
			}
			// The guard's source tag must survive the bounds computation, and
			// neither the trunc/sne/outer-or outputs may clobber checked.
			gtag := sn.Args[1]
			lo, okL := one(i-8, "sltz", 2)
			if !okL {
				return nil, false
			}
			hi, okG := one(i-7, "sgt", 3)
			if !okG {
				return nil, false
			}
			if gtag == lo.Args[0] || gtag == hi.Args[0] || gtag == bad0 || gtag == tr.Args[0] {
				return nil, false
			}
			if sn.Args[0] == checked || tr.Args[0] == checked || flag == checked || bad0 == checked {
				return nil, false
			}
			if gtag != checked {
				// Non-zero table low: checked = tag - int; verify that relation at
				// the nearest definition of checked before the comparisons.
				found := false
				for j := i - 9; j >= 0 && j >= i-20; j-- {
					ins, ok := arg(j)
					if !ok {
						break
					}
					if !writes(ins, checked) {
						continue
					}
					found = relates(ins, checked, gtag)
					break
				}
				if !found {
					return nil, false
				}
			}
		} else {
			// Unguarded form: the outer `or` is itself the bounds `or` writing
			// flag, combining the exact sltz/sgt outputs.
			checked, K, ok = checkBounds(i-3, flag)
			if !ok {
				return nil, false
			}
			if flag == checked {
				return nil, false
			}
		}
		// idx is either the same register as the checked value, or a copy made
		// by a preceding `move idx checked` (register coalescing can leave the
		// copy).
		if idx != checked {
			found := false
			for j := i - 2; j >= 0 && j >= i-16; j-- {
				ins, ok := arg(j)
				if !ok {
					break
				}
				if !writes(ins, idx) {
					continue
				}
				found = ins.Op == "move" && len(ins.Args) == 2 && ins.Args[1] == checked
				break
			}
			if !found {
				return nil, false
			}
		}
		// K+1 consecutive `j` entry lines right after the jr, all resolvable.
		if i+K+1 >= len(instrs) {
			return nil, false
		}
		succ := make([]int, 0, K+1)
		for j := i + 1; j <= i+K+1; j++ {
			e, ok := one(j, "j", 1)
			if !ok {
				return nil, false
			}
			if _, ok := resolveTarget(j, e.Args[0]); !ok {
				return nil, false
			}
			succ = append(succ, j)
		}
		return succ, true
	}

	nodes := make(map[int]*node, len(lines))
	for _, i := range lines {
		ins := instrs[i]
		n := &node{line: i, op: ins.Op, args: ins.Args}
		switch {
		case ins.Op == "yield" || ins.Op == "sleep":
			n.barrier = true // terminal: the tick ends here
		case ins.Op == "hcf":
			n.halt = true
		case ins.Op == "j":
			if t, ok, literal := resolveTargetInfo(i, ins.Args[0]); ok {
				n.succ = []int{t}
			} else if ins.Args[0] == "ra" {
				// `j ra` is an outlined-function return: connect to the call
				// return sites (refined below by the `ra` analysis).
				n.raReturn = true
				n.succ = append([]int(nil), calls...)
				n.indirect = true
			} else if literal {
				n.halt = true
			} else {
				n.indirect = true
			}
		case ins.Op == "jal":
			if t, ok, literal := resolveTargetInfo(i, ins.Args[0]); ok {
				n.succ = []int{t}
			} else if literal {
				n.halt = true
			} else {
				n.indirect = true
			}
		case ins.Op == "jr":
			if v, err := strconv.Atoi(ins.Args[0]); err == nil {
				if t, ok := norm(i + v); ok {
					n.succ = []int{t}
				} else {
					n.halt = true
				}
			} else if ins.Args[0] == "ra" {
				n.raReturn = true
				n.succ = append([]int(nil), calls...)
				n.indirect = true
			} else if ts, ok := jrTableTargets(i); ok {
				// Proven-bounded codegen jump table: the entry lines are the
				// exact successor set (no widening, no indirect flag) — see
				// jrTableTargets.
				n.succ = ts
			} else if len(calls) > 0 {
				n.succ = append([]int(nil), calls...)
				n.indirect = true
			} else {
				n.indirect = true
			}
		default:
			if cond, relative, _, ok := ic10asm.BranchInfo(ins.Op); ok {
				ti := ic10asm.TargetIndex(cond)
				var target int
				var tok bool
				literal := false
				if relative {
					if v, err := strconv.Atoi(ins.Args[ti]); err == nil {
						literal = true
						target, tok = norm(i + v)
					}
				} else {
					target, tok, literal = resolveTargetInfo(i, ins.Args[ti])
				}
				nxt := next(i)
				if tok {
					if nxt >= 0 {
						n.succ = []int{target, nxt}
					} else {
						n.succ = []int{target}
					}
				} else if literal && nxt < 0 {
					n.halt = true
				} else if literal {
					// A branch to a halt marker: only the fall-through path continues.
					n.succ = []int{nxt}
				} else {
					n.indirect = true
					n.succ = []int{nxt}
				}
			} else {
				n.succ = []int{next(i)}
			}
		}
		nodes[i] = n
	}

	// Outlined functions: `jal f` / `j ra` (and the `-al` conditional-call forms)
	// are calls and returns. The `ra` analysis below is context-insensitive, so a
	// callee reached from several sites would have its `j ra` connect to every
	// return site and invent a phantom loop (reported as an unbounded segment).
	// Summarise each callee instead: a call becomes a straight-line step that
	// costs the callee's worst case and returns to the site after the call, so
	// the callee body stays out of the caller's CFG. A callee that loops, yields,
	// or contains a nested call is left as-is (the conservative path).
	callTarget := func(n *node) (int, bool) {
		if n.op == "jal" && len(n.args) == 1 {
			return resolveTarget(n.line, n.args[0])
		}
		if cond, _, withRA, ok := ic10asm.BranchInfo(n.op); ok && withRA {
			if ti := ic10asm.TargetIndex(cond); ti < len(n.args) {
				return resolveTarget(n.line, n.args[ti])
			}
		}
		return 0, false
	}
	// A callee to summarise must be self-contained: it may branch and loop, but
	// must not call another function or jump into one (a tail call would return
	// elsewhere). Calls already rewritten count as straight-line steps, so a
	// nested call is summarised first and its caller retried next round.
	callEntries := map[int]bool{}
	for _, i := range lines {
		if t, ok := callTarget(nodes[i]); ok {
			callEntries[t] = true
		}
	}
	type fnInfo struct {
		cost int
		ok   bool
	}
	fnCache := map[int]fnInfo{}
	summarize := func(entry int) (int, bool) {
		if info, done := fnCache[entry]; done {
			return info.cost, info.ok
		}
		if _, ok := nodes[entry]; !ok {
			return 0, false
		}
		// Build the callee's own CFG: reachable from the entry, stopping at
		// `j ra` (a terminal here, so the walk returns) and bailing on anything
		// that does not return inside one tick (a barrier/halt, a nested call
		// that is not summarised yet, or a tail call into another function).
		sub := map[int]*node{}
		var subLines []int
		stack := []int{entry}
		for len(stack) > 0 {
			i := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if _, seen := sub[i]; seen {
				continue
			}
			n, ok := nodes[i]
			if !ok {
				return 0, false
			}
			c := &node{line: n.line, op: n.op, args: n.args, weight: n.weight, indirect: n.indirect}
			if n.raReturn {
				c.halt = true // `j ra`: the callee returns
				sub[i] = c
				continue
			}
			if n.barrier || n.halt || len(n.succ) == 0 {
				return 0, false
			}
			if _, isCall := callTarget(n); isCall && n.weight == 0 {
				return 0, false // nested call, not summarised yet
			}
			if n.op == "j" {
				if t, ok := resolveTarget(i, n.args[0]); ok && callEntries[t] {
					return 0, false // tail call into another function
				}
			}
			c.succ = n.succ
			sub[i] = c
			subLines = append(subLines, i)
			stack = append(stack, n.succ...)
		}
		sort.Ints(subLines)
		for _, i := range subLines {
			sub[i].dsucc = sub[i].succ
		}
		w := newBoundedWalk(sub, subLines, dominators(sub, entry))
		v := w.steps(entry, limit+1, [maxTrackedLoops]byte{})
		fnCache[entry] = fnInfo{cost: v, ok: true}
		return v, true
	}
	// Fixpoint: rewriting an inner call lets its caller be summarised next round.
	for progress := true; progress; {
		progress = false
		tried := map[int]bool{} // callees that failed this round (retried next)
		for _, i := range lines {
			n := nodes[i]
			if n.weight > 0 {
				continue // already rewritten
			}
			t, isCall := callTarget(n)
			if !isCall || tried[t] {
				continue
			}
			cost, ok := summarize(t)
			if !ok {
				tried[t] = true
				continue
			}
			if nxt := next(i); nxt >= 0 {
				n.succ = []int{nxt}
			} else {
				n.succ = nil
			}
			n.weight = 1 + cost
			progress = true
		}
	}

	// Refine `j ra` / `jr ra` returns by propagating the possible constant values
	// of `ra` forward. Connecting every such return to *all* call return sites
	// can invent a loop when a return site sits inside the return's own
	// continuation (the compiled `jal f` / `move ra r` / `j ra` chain): the walk
	// then revisits that site forever. With the actual `ra` value the return goes
	// where it really does and the phantom loop disappears.
	raTransfer := func(n *node, in raSet) raSet {
		switch {
		case n.op == "jal":
			if t := next(n.line); t >= 0 {
				return raSet{vals: map[int]bool{t: true}}
			}
			return raSet{unknown: true}
		case regDestOps[n.op] && len(n.args) > 0 && n.args[0] == "ra":
			if n.op == "move" && len(n.args) == 2 {
				if t, ok := resolveTarget(n.line, n.args[1]); ok {
					return raSet{vals: map[int]bool{t: true}}
				}
			}
			return raSet{unknown: true}
		default:
			if _, _, withRA, ok := ic10asm.BranchInfo(n.op); ok && withRA {
				out := raClone(in)
				if t := next(n.line); t >= 0 {
					if out.vals == nil {
						out.vals = map[int]bool{}
					}
					out.vals[t] = true
				}
				return out
			}
			return in
		}
	}
	raIn := make(map[int]raSet, len(lines))
	for _, i := range lines {
		raIn[i] = raSet{}
	}
	if len(lines) > 0 {
		raIn[lines[0]] = raSet{unknown: true}
	}
	// raSucc is the flow graph for the `ra` analysis: a `j ra` does not propagate
	// `ra` (the return site's `ra` is the caller's), so it has no successors here.
	raSucc := func(i int) []int {
		if nodes[i].raReturn {
			return nil
		}
		var out []int
		for _, s := range nodes[i].succ {
			if _, ok := nodes[s]; ok {
				out = append(out, s)
			}
		}
		return out
	}
	for changed := true; changed; {
		changed = false
		for _, i := range lines {
			out := raTransfer(nodes[i], raIn[i])
			for _, s := range raSucc(i) {
				m := raMerge(raIn[s], out)
				if !raEqual(m, raIn[s]) {
					raIn[s] = m
					changed = true
				}
			}
		}
	}
	for _, i := range lines {
		n := nodes[i]
		if !n.raReturn {
			continue
		}
		out := raTransfer(n, raIn[i])
		if !out.unknown && len(out.vals) > 0 {
			var ts []int
			for v := range out.vals {
				if _, ok := nodes[v]; ok {
					ts = append(ts, v)
				}
			}
			sort.Ints(ts)
			if len(ts) > 0 {
				n.succ = ts
				n.indirect = len(ts) > 1
				continue
			}
		}
		if len(calls) > 0 {
			n.succ = append([]int(nil), calls...)
			n.indirect = true
		}
	}

	// An unresolved jump could go anywhere: make it a conservative edge set so
	// the result stays a sound upper bound. (Reported via Indirect.)
	all := lines
	for _, n := range nodes {
		if n.indirect && len(n.succ) == 0 {
			for _, t := range all {
				if t != n.line {
					n.succ = append(n.succ, t)
				}
			}
		}
	}

	// An outlined body that nothing reaches (every call to it was summarised
	// away) must not contribute edges: a stray `j ra` would otherwise look like
	// a predecessor of its return site and pollute dominance, hiding the real
	// loop. Drop the edges of unreachable nodes.
	reach := map[int]bool{}
	stack := []int{lines[0]}
	for len(stack) > 0 {
		u := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if reach[u] {
			continue
		}
		reach[u] = true
		n := nodes[u]
		if n == nil {
			continue
		}
		stack = append(stack, n.succ...)
		if n.barrier {
			if c := next(u); c >= 0 {
				stack = append(stack, c)
			}
		}
	}
	for _, i := range lines {
		if n := nodes[i]; n != nil && !reach[i] {
			n.succ = nil
		}
	}

	// The dominance/loop CFG adds the barrier continuation, so a loop that spans
	// a yield (e.g. `for { yield(); ... }`) is seen whole.
	for _, n := range nodes {
		n.dsucc = n.succ
		if n.barrier {
			if c := next(n.line); c >= 0 && len(n.succ) == 0 {
				n.dsucc = []int{c}
			}
		}
	}

	rep := &Report{Limit: limit, Lines: len(lines)}

	// Segments: start at the entry and after every barrier.
	starts := []int{lines[0]}
	for _, i := range lines {
		if nodes[i].barrier {
			if s := next(i); s >= 0 {
				starts = append(starts, s)
			}
		}
	}
	sort.Ints(starts)
	starts = dedup(starts)

	// Back edges whose trip count we know let the walk stop repeating a loop
	// once it has run its course. Loops without a known trip count are still
	// bounded by the remaining budget, so an unbounded loop is reported as
	// exceeding the budget (its worst case is genuinely unbounded).
	dom := dominators(nodes, lines[0])
	walk := newBoundedWalk(nodes, lines, dom)

	rep.Loops = findLoops(nodes, lines, dom, &rep.Indirect)
	rep.TicksPerRound = 1

	for _, st := range starts {
		if _, ok := nodes[st]; !ok {
			continue
		}
		cost := walk.steps(st, limit+1, [maxTrackedLoops]byte{})
		if cost > limit {
			// The exact count is unknown once it exceeds the budget (the walk
			// stops there); report limit+1, the documented "exceeds" marker.
			cost = limit + 1
		}
		seg := Segment{Start: st, Barrier: -1, Cost: cost}
		seg.Exceeds = cost > limit
		if seg.Exceeds && rep.TicksPerRound < 2 {
			// A segment that cannot finish inside one tick needs at least two.
			rep.TicksPerRound = 2
		}
		// Reconstruct the worst-case path and find its terminal barrier.
		cur, rem := st, limit+1
		counts := [maxTrackedLoops]byte{}
		for cur >= 0 && rem > 0 {
			seg.Path = append(seg.Path, cur)
			n, ok := nodes[cur]
			if !ok {
				break
			}
			if n.indirect {
				seg.Indirect = true
			}
			if n.barrier {
				seg.Barrier = cur
				break
			}
			if n.halt || len(n.succ) == 0 {
				break
			}
			to, ok := walk.choice[dpKey{cur, rem, counts}]
			if !ok || to < 0 {
				break
			}
			if bi, ok := walk.edgeIdx[[2]int{cur, to}]; ok {
				counts[bi]++
			}
			rem -= nodeCost(n)
			cur = to
		}
		if seg.Indirect {
			rep.Indirect = true
		}
		// Attribute the worst case: the loop that contributes the most along the
		// reconstructed path (visits to its header times its body size).
		visits := map[int]int{}
		for _, ln := range seg.Path {
			visits[ln]++
		}
		seg.Dominant = -1
		for _, lp := range rep.Loops {
			if v := visits[lp.Header]; v > 0 && v*lp.Body > seg.DominantCost {
				seg.Dominant, seg.DominantCost = lp.Header, v*lp.Body
			}
		}
		// Source mapping (for .icg callers that pass a LineMap).
		seg.Source = srcOf(seg.Start)
		if seg.Barrier >= 0 {
			seg.BarrierSource = srcOf(seg.Barrier)
		}
		if seg.Dominant >= 0 {
			seg.DominantSource = srcOf(seg.Dominant)
		}
		if len(opts.LineMap) > 0 && len(seg.Path) > 0 {
			seg.SourcePath = make([]int, len(seg.Path))
			for i, ln := range seg.Path {
				seg.SourcePath[i] = srcOf(ln)
			}
		}
		// Idle segments (nothing but yields and jumps) matter regardless of the
		// budget: they cost a whole tick.
		seg.Idle = idleSegment(seg.Path, nodes)
		// A write that happens twice in one pass with nothing reading the device
		// between is dead weight in a segment that already exceeds the budget.
		if seg.Exceeds && len(seg.Path) > 0 {
			headers := map[int]bool{}
			for _, lp := range rep.Loops {
				headers[lp.Header] = true
			}
			seg.Duplicates = dupWrites(seg.Path, nodes, headers)
			seg.WriteTargets = passWriteTargets(seg.Path, nodes, headers)
			seg.Poll = pollSegment(seg, nodes)
			for i := range seg.Duplicates {
				for _, ln := range seg.Duplicates[i].Lines {
					seg.Duplicates[i].Source = append(seg.Duplicates[i].Source, srcOf(ln))
				}
			}
		}
		rep.Segments = append(rep.Segments, seg)
	}

	for i := range rep.Loops {
		l := &rep.Loops[i]
		// Ticks-per-round only counts loops that span ticks (they contain a
		// yield/sleep): those are the control loops whose period is perceived.
		if l.Spans {
			r := (l.Body + limit - 1) / limit
			if r < 1 {
				r = 1
			}
			if r > rep.TicksPerRound {
				rep.TicksPerRound = r
			}
		}
		l.Source = srcOf(l.Header)

		// SourceStart/End: the source-line span of the loop's IC10 range, so an
		// editor can highlight the whole loop. Mapping only Start/End is wrong
		// when the latch (a back jump) maps back to the header's source line.
		for ln := l.Start; ln <= l.End; ln++ {
			s := srcOf(ln)
			if s <= 0 {
				continue
			}
			if l.SourceStart == 0 || s < l.SourceStart {
				l.SourceStart = s
			}
			if s > l.SourceEnd {
				l.SourceEnd = s
			}
		}
	}
	return rep, nil
}

func dedup(xs []int) []int {
	if len(xs) == 0 {
		return xs
	}
	out := xs[:1]
	for _, x := range xs[1:] {
		if x != out[len(out)-1] {
			out = append(out, x)
		}
	}
	return out
}

// findLoops finds natural loops (back edges via dominance) and, for each, the
// worst-case one-iteration body size and, best effort, a constant trip count.
func findLoops(nodes map[int]*node, lines []int, dom map[int]map[int]bool, indirect *bool) []Loop {
	// Group back-edge latches by header.
	byHeader := map[int]map[int]bool{}
	var headers []int
	for _, u := range lines {
		for _, v := range nodes[u].dsucc {
			if _, ok := nodes[v]; !ok {
				continue
			}
			if dom[u][v] { // v dominates u -> back edge u->v
				if byHeader[v] == nil {
					byHeader[v] = map[int]bool{}
				}
				if !byHeader[v][u] {
					byHeader[v][u] = true
					if len(byHeader[v]) == 1 {
						headers = append(headers, v)
					}
				}
			}
		}
	}
	sort.Ints(headers)

	var loops []Loop
	for _, h := range headers {
		set := naturalLoop(nodes, h, byHeader[h])
		l := Loop{Header: h, Trips: 0, Spans: containsBarrier(nodes, set)}
		l.Start, l.End = h, h
		for x := range set {
			if x < l.Start {
				l.Start = x
			}
			if x > l.End {
				l.End = x
			}
		}
		// Latch = the back-edge source (pick the largest line for determinism).
		for u := range byHeader[h] {
			if u > l.Latch {
				l.Latch = u
			}
		}
		l.Body = loopBody(nodes, set, h, byHeader[h])
		l.BodyMin = loopBodyMin(nodes, set, h, byHeader[h])
		l.Trips = detectTrips(nodes, set, h)
		loops = append(loops, l)
	}
	return loops
}

// dpKey is the bounded-walk memo key: a node, the remaining budget and the
// per-loop iteration counts used so far.
type dpKey struct {
	i, rem int
	counts [maxTrackedLoops]byte
}

// boundedWalk is the worst-case path DP over a CFG. From a node with rem
// instructions left it returns the worst-case number of instructions to a
// terminal (barrier/halt/no successor), following each loop's back edge only as
// many times as its detected trip count allows.
type boundedWalk struct {
	nodes    map[int]*node
	edgeTrip map[[2]int]int // how many times a back edge is taken (0 = unknown)
	edgeIdx  map[[2]int]int // tracked loops: index into counts (absent = untracked)
	memo     map[dpKey]int
	choice   map[dpKey]int
}

// newBoundedWalk reads the loop back edges out of dom and prepares the walk.
func newBoundedWalk(nodes map[int]*node, lines []int, dom map[int]map[int]bool) *boundedWalk {
	w := &boundedWalk{
		nodes:    nodes,
		edgeTrip: map[[2]int]int{},
		edgeIdx:  map[[2]int]int{},
		memo:     map[dpKey]int{},
		choice:   map[dpKey]int{},
	}
	type backEdge struct {
		e    [2]int
		trip int // detected trip count (0 = unknown)
		cap  int // how many times this edge itself is taken
	}
	var backs []backEdge
	for _, u := range lines {
		for _, v := range nodes[u].dsucc {
			if _, ok := nodes[v]; !ok {
				continue
			}
			if !dom[u][v] {
				continue
			}
			set := naturalLoop(nodes, v, map[int]bool{u: true})
			t := detectTrips(nodes, set, v)
			// How many times this back edge itself is taken: a latch that is the
			// loop's exit check runs trips-1 times, a plain jump at the bottom
			// runs trips times.
			c := t
			if t > 0 && isConditional(nodes[u].op) {
				for _, s := range nodes[u].dsucc {
					if !set[s] {
						c = t - 1 // exits on this branch
						break
					}
				}
			}
			if c < 0 {
				c = 0
			}
			backs = append(backs, backEdge{e: [2]int{u, v}, trip: t, cap: c})
		}
	}
	// Carry iteration counts only while the walk's state space (the product of
	// the counts) stays small; the rest rely on the budget cap.
	sort.Slice(backs, func(i, j int) bool { return backs[i].cap < backs[j].cap })
	tracked, product := 0, 1
	for _, b := range backs {
		w.edgeTrip[b.e] = b.cap
		if b.trip <= 0 || tracked >= maxTrackedLoops || product*(b.cap+1) > maxDPStates {
			continue
		}
		w.edgeIdx[b.e] = tracked
		tracked++
		product *= b.cap + 1
	}
	return w
}

// idleSegment reports whether a segment only yields and jumps: the chip spends a
// whole tick there for nothing. A bare single-yield segment (cost 1) is the
// normal loop boundary and is not idle; a yield *plus* a jump back is the
// "two yields in a row" signature, which halves the loop's rate.
func idleSegment(path []int, nodes map[int]*node) bool {
	if len(path) < 2 {
		return false
	}
	for _, ln := range path {
		n := nodes[ln]
		if n == nil {
			continue
		}
		switch n.op {
		case "yield", "sleep", "j", "jr":
			// control only
		default:
			if strings.HasPrefix(n.op, "b") || strings.HasPrefix(n.op, "br") {
				continue
			}
			return false
		}
	}
	return true
}

// pollSegment reports whether a segment is a busy-wait: it never yields (so the
// chip cannot leave it until the tick budget runs out) and the part of the path
// it repeats only reads devices.
//
// The repeated lines are what matter, not the whole path: a segment that sets a
// device up and then waits would otherwise be disqualified by the setup write.
// Measured on a dish controller: three setup writes followed by a 31-iteration
// spin over four read-only lines, and the setup writes hid the spin.
func pollSegment(seg Segment, nodes map[int]*node) bool {
	if seg.Barrier >= 0 || seg.Dominant < 0 || len(seg.Path) == 0 {
		return false
	}
	counts := map[int]int{}
	for _, ln := range seg.Path {
		counts[ln]++
	}
	reads, writes, distinct := 0, 0, 0
	for ln, n := range counts {
		if n < 2 {
			continue // executed once: setup, not the spin
		}
		distinct++
		nd := nodes[ln]
		if nd == nil {
			continue
		}
		if dev, _, write, _ := deviceOperand(nd); dev != "" {
			if write {
				writes++
			} else {
				reads++
			}
		}
	}
	// No line repeated: the loop ran at most once in the budget, so this is work,
	// not a spin -- the hint would mislead.
	if distinct == 0 {
		return false
	}
	return reads > 0 && writes == 0 && distinct <= 6
}

// passWriteTargets counts the distinct device targets written in one pass, using
// the same pass splitting as dupWrites: a target written once per iteration is
// one, not many.
func passWriteTargets(path []int, nodes map[int]*node, headers map[int]bool) int {
	start := 0
	passes := [][2]int{}
	if len(headers) > 0 {
		for i, ln := range path {
			if i > start && headers[ln] {
				passes = append(passes, [2]int{start, i})
				start = i
			}
		}
	}
	passes = append(passes, [2]int{start, len(path)})
	best := 0
	for _, p := range passes {
		seen := map[string]bool{}
		for _, ln := range path[p[0]:p[1]] {
			n := nodes[ln]
			if n == nil {
				continue
			}
			if dev, key, write, known := deviceOperand(n); write && known && dev != "" {
				seen[key] = true
			}
		}
		if len(seen) > best {
			best = len(seen)
		}
	}
	return best
}

func (w *boundedWalk) steps(i, rem int, counts [maxTrackedLoops]byte) int {
	n := w.nodes[i]
	if rem <= 0 {
		return 0
	}
	c := nodeCost(n)
	if n.barrier || n.halt || len(n.succ) == 0 {
		return c // the terminal instruction itself counts
	}
	key := dpKey{i, rem, counts}
	if v, ok := w.memo[key]; ok {
		return v
	}
	best, bestTo := 0, -1
	for _, s := range n.succ {
		if _, ok := w.nodes[s]; !ok {
			continue
		}
		e := [2]int{i, s}
		nc := counts // arrays are values: this is already a copy
		if bi, ok := w.edgeIdx[e]; ok {
			if int(counts[bi]) >= w.edgeTrip[e] {
				continue // the loop has run all its iterations
			}
			nc[bi]++
		}
		if v := w.steps(s, rem-c, nc); v > best {
			best, bestTo = v, s
		}
	}
	res := c + best
	w.memo[key] = res
	w.choice[key] = bestTo
	return res
}

// nodeCost is the instruction cost of a node: 1, or the summarized callee cost
// of a rewritten call.
func nodeCost(n *node) int {
	if n == nil {
		return 1
	}
	if n.weight > 0 {
		return n.weight
	}
	return 1
}

// loopBody is the worst-case instructions from the header to a latch along
// edges inside the loop (one iteration, excluding the back edge).
func loopBody(nodes map[int]*node, set map[int]bool, header int, latches map[int]bool) int {
	memo := map[int]int{}
	onPath := map[int]bool{}
	var walk func(i int) int
	walk = func(i int) int {
		if latches[i] {
			return nodeCost(nodes[i])
		}
		if v, ok := memo[i]; ok {
			return v
		}
		if onPath[i] {
			return 0 // irreducible cycle: break it (conservative lower bound)
		}
		onPath[i] = true
		best := 0
		for _, s := range nodes[i].dsucc {
			if !set[s] || s == header {
				continue // don't follow the back edge
			}
			if v := walk(s); v > best {
				best = v
			}
		}
		onPath[i] = false
		memo[i] = nodeCost(nodes[i]) + best
		return nodeCost(nodes[i]) + best
	}
	return walk(header)
}

// loopBodyMin is the best-case (shortest) instructions from the header to a
// latch along edges inside the loop (one iteration, excluding the back edge).
func loopBodyMin(nodes map[int]*node, set map[int]bool, header int, latches map[int]bool) int {
	memo := map[int]int{}
	onPath := map[int]bool{}
	var walk func(i int) int
	walk = func(i int) int {
		if latches[i] {
			return nodeCost(nodes[i])
		}
		if v, ok := memo[i]; ok {
			return v
		}
		if onPath[i] {
			return 0
		}
		onPath[i] = true
		best, seen := 0, false
		for _, s := range nodes[i].dsucc {
			if !set[s] || s == header {
				continue
			}
			if v := walk(s); !seen || v < best {
				best, seen = v, true
			}
		}
		onPath[i] = false
		memo[i] = nodeCost(nodes[i]) + best
		return nodeCost(nodes[i]) + best
	}
	return walk(header)
}

// naturalLoop returns the natural loop of header h closed over the given back
// edges: h plus every node that reaches a latch without passing through h.
func naturalLoop(nodes map[int]*node, h int, latches map[int]bool) map[int]bool {
	set := map[int]bool{h: true}
	stack := make([]int, 0, len(latches))
	for l := range latches {
		if !set[l] {
			set[l] = true
			stack = append(stack, l)
		}
	}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, p := range preds(nodes, n) {
			if p == h || set[p] {
				continue
			}
			set[p] = true
			stack = append(stack, p)
		}
	}
	return set
}

func preds(nodes map[int]*node, v int) []int {
	var out []int
	for u, n := range nodes {
		for _, s := range n.dsucc {
			if s == v {
				out = append(out, u)
				break
			}
		}
	}
	// Ascending order: callers like findInit take the FIRST match they see, so a
	// map-ordered slice made the result depend on Go's randomised iteration order
	// (two predecessor blocks that each write the induction register with a
	// different constant gave different trip counts -- and therefore different
	// worst-case ticks -- on different runs of the same input).
	sort.Ints(out)
	return out
}

func dominators(nodes map[int]*node, entry int) map[int]map[int]bool {
	all := make([]int, 0, len(nodes))
	for i := range nodes {
		all = append(all, i)
	}
	sort.Ints(all)
	// Precompute predecessors once: the fixpoint below would otherwise re-scan
	// every node for predecessors on each pass.
	predsOf := make(map[int][]int, len(nodes))
	for u, n := range nodes {
		for _, s := range n.dsucc {
			if _, ok := nodes[s]; ok {
				predsOf[s] = append(predsOf[s], u)
			}
		}
	}
	dom := map[int]map[int]bool{}
	dom[entry] = map[int]bool{entry: true}
	for _, n := range all {
		if n == entry {
			continue
		}
		dom[n] = map[int]bool{}
		for _, x := range all {
			dom[n][x] = true
		}
	}
	changed := true
	for changed {
		changed = false
		for _, n := range all {
			if n == entry {
				continue
			}
			var newSet map[int]bool
			for _, p := range predsOf[n] {
				if _, ok := dom[p]; !ok {
					continue
				}
				if newSet == nil {
					newSet = copySet(dom[p])
				} else {
					newSet = intersect(newSet, dom[p])
				}
			}
			if newSet == nil {
				newSet = map[int]bool{}
			}
			newSet[n] = true
			if !sameSet(newSet, dom[n]) {
				dom[n] = newSet
				changed = true
			}
		}
	}
	return dom
}

func copySet(m map[int]bool) map[int]bool {
	out := make(map[int]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func intersect(a, b map[int]bool) map[int]bool {
	out := map[int]bool{}
	for k := range a {
		if b[k] {
			out[k] = true
		}
	}
	return out
}

func sameSet(a, b map[int]bool) bool {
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

// regDestOps lists the IC10 ops whose first operand is a register written by the
// instruction. Used to tell a real write to the induction register from a branch
// (or a device/stack store) that merely names it.
var regDestOps = map[string]bool{
	"move": true, "select": true, "rand": true, "not": true,
	"add": true, "sub": true, "mul": true, "div": true, "mod": true, "pow": true, "atan2": true, "min": true, "max": true,
	"and": true, "or": true, "xor": true, "nor": true, "sll": true, "sra": true, "srl": true, "sla": true, "rol": true, "ror": true,
	"ext": true, "ins": true, "clamp": true, "lerp": true,
	"abs": true, "sgn": true, "sqrt": true, "exp": true, "log": true, "floor": true, "ceil": true,
	"round": true, "trunc": true, "sin": true, "cos": true, "tan": true, "asin": true, "acos": true, "atan": true,
	"seq": true, "sne": true, "slt": true, "sle": true, "sgt": true, "sge": true,
	"sap": true, "sna": true, "sapz": true, "snaz": true,
	"seqz": true, "snez": true, "sltz": true, "slez": true, "sgtz": true, "sgez": true, "snan": true, "snanz": true,
	"l": true, "ld": true, "lr": true, "ls": true, "lb": true, "lbn": true, "lbs": true, "lbns": true,
	"get": true, "getd": true, "peek": true, "pop": true, "rmap": true,
}

// setKeys returns the lines of a loop body in ascending order. Detecting trips
// must not depend on Go's randomised map iteration order: the scan below returns
// the first exit branch that matches, so it used to pick a different branch (and
// report a different trip count, and therefore a different worst-case tick) on
// different runs of the same input.
func setKeys(set map[int]bool) []int {
	ks := make([]int, 0, len(set))
	for x := range set {
		ks = append(ks, x)
	}
	sort.Ints(ks)
	return ks
}

// detectTrips recognises a canonical counting loop and returns its trip count,
// or 0 when it cannot be determined. It handles both compiler output (exit check
// at the header, e.g. `bge rX BOUND out`) and hand-written loops (exit check at
// the latch, e.g. `blt rX BOUND header`) by finding the loop's single induction
// write `add/sub rX rX k` and the branch that leaves the loop.
func detectTrips(nodes map[int]*node, set map[int]bool, header int) int {
	// Candidate induction registers: exactly one write in the loop, of the form
	// add/sub reg reg k.
	writes := map[string][]*node{}
	for _, x := range setKeys(set) {
		n := nodes[x]
		if regDestOps[n.op] && len(n.args) > 0 {
			writes[n.args[0]] = append(writes[n.args[0]], n)
		}
	}
	type cand struct {
		reg  string
		step float64
	}
	var cands []cand
	for reg, ws := range writes {
		if !isReg(reg) || len(ws) != 1 {
			continue
		}
		w := ws[0]
		if (w.op == "add" || w.op == "sub") && len(w.args) == 3 && w.args[1] == reg {
			k, err := strconv.ParseFloat(w.args[2], 64)
			if err != nil || k == 0 {
				continue
			}
			if w.op == "sub" {
				k = -k
			}
			cands = append(cands, cand{reg, k})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].reg < cands[j].reg })

	for _, c := range cands {
		init, ok := findInit(nodes, set, header, c.reg)
		if !ok {
			continue
		}
		for _, x := range setKeys(set) {
			n := nodes[x]
			cond, _, _, ok := ic10asm.BranchInfo(n.op)
			if !ok || len(n.dsucc) != 2 {
				continue
			}
			if set[n.dsucc[0]] == set[n.dsucc[1]] {
				continue // both inside (no exit) or both outside (no back edge)
			}
			cmp, ok := compareFn(cond, n.args, c.reg)
			if !ok {
				continue
			}
			continueOnTaken := set[n.dsucc[0]]
			cont := cmp
			if !continueOnTaken {
				cont = func(v float64) bool { return !cmp(v) }
			}
			var trips int
			if x == header {
				trips = countTrue(init, c.step, cont) // top-tested
			} else {
				trips = 1 + countTrue(init+c.step, c.step, cont) // bottom-tested
			}
			if trips < 0 {
				return 0 // unbounded
			}
			return trips
		}
	}
	return 0
}

// containsBarrier reports whether any node in set ends a tick (yield/sleep/hcf).
func containsBarrier(nodes map[int]*node, set map[int]bool) bool {
	for x := range set {
		if n := nodes[x]; n != nil && (n.barrier || n.halt) {
			return true
		}
	}
	return false
}

func isConditional(op string) bool {
	_, _, _, ok := ic10asm.BranchInfo(op)
	return ok
}

// compareFn builds the branch's condition as a predicate over the induction
// register: P(value) is true when the comparison as written holds.
func compareFn(cond string, args []string, reg string) (func(float64) bool, bool) {
	if ic10asm.IsBinaryCond(cond) {
		if len(args) < 3 {
			return nil, false
		}
		regLeft, regRight := args[0] == reg, args[1] == reg
		if !regLeft && !regRight {
			return nil, false
		}
		op := cond
		other := args[1]
		if regRight {
			op = flipCond(cond)
			other = args[0]
		}
		c, err := strconv.ParseFloat(other, 64)
		if err != nil {
			return nil, false
		}
		return func(v float64) bool { return compareOp(op, v, c) }, true
	}
	if len(args) < 1 || args[0] != reg {
		return nil, false
	}
	return func(v float64) bool { return compareOp(cond, v, 0) }, true
}

func compareOp(op string, v, c float64) bool {
	switch op {
	case "eq", "eqz":
		return v == c
	case "ne", "nez":
		return v != c
	case "lt", "ltz":
		return v < c
	case "le", "lez":
		return v <= c
	case "gt", "gtz":
		return v > c
	case "ge", "gez":
		return v >= c
	}
	return false
}

func flipCond(op string) string {
	switch op {
	case "lt":
		return "gt"
	case "le":
		return "ge"
	case "gt":
		return "lt"
	case "ge":
		return "le"
	}
	return op
}

// countTrue counts how many times cont holds as v starts at v0 and steps by
// step, stopping at the first false (with a sanity cap).
func countTrue(v0, step float64, cont func(float64) bool) int {
	v := v0
	for t := 0; t < 1<<20; t++ {
		if !cont(v) {
			return t
		}
		v += step
	}
	return -1 // effectively unbounded
}

// findInit walks backwards along the linear predecessor chain of the header to
// the nearest write of reg before the loop and returns its constant.
func findInit(nodes map[int]*node, set map[int]bool, header int, reg string) (float64, bool) {
	// Collect predecessors outside the loop.
	queue := preds(nodes, header)
	seen := map[int]bool{}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] || set[p] {
			continue
		}
		seen[p] = true
		n := nodes[p]
		if regDestOps[n.op] && len(n.args) > 0 && n.args[0] == reg {
			switch n.op {
			case "move":
				if v, err := strconv.ParseFloat(n.args[1], 64); err == nil {
					return v, true
				}
			case "add", "sub":
				if len(n.args) == 3 {
					a, e1 := strconv.ParseFloat(n.args[1], 64)
					b, e2 := strconv.ParseFloat(n.args[2], 64)
					if e1 == nil && e2 == nil {
						if n.op == "sub" {
							return a - b, true
						}
						return a + b, true
					}
				}
			}
			return 0, false // written by something unknown
		}
		queue = append(queue, preds(nodes, p)...)
	}
	return 0, false
}

func isReg(s string) bool {
	if s == "sp" || s == "ra" {
		return true
	}
	if len(s) >= 2 && s[0] == 'r' {
		if _, err := strconv.Atoi(s[1:]); err == nil {
			return true
		}
	}
	return false
}

func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "per-tick budget: limit %d, %d instructions\n", r.Limit, r.Lines)
	if len(r.Segments) == 0 {
		b.WriteString("  (no instructions)\n")
		return b.String()
	}
	anyExceeds := false
	for i, s := range r.Segments {
		bar := " -> (program end)"
		if s.Barrier >= 0 {
			bar = " -> yield " + loc(s.Barrier, s.BarrierSource)
		} else if s.Exceeds {
			bar = fmt.Sprintf(" -> (no yield within %d)", r.Limit)
		}
		status := "fits"
		if s.Exceeds {
			status = fmt.Sprintf("EXCEEDS %d", r.Limit)
			anyExceeds = true
		}
		fmt.Fprintf(&b, "  tick segment %d: %s%s  worst-case %d instructions [%s]", i, loc(s.Start, s.Source), bar, s.Cost, status)
		if s.Exceeds && s.Dominant >= 0 {
			fmt.Fprintf(&b, "  <- dominated by loop %s (~%d instr)", loc(s.Dominant, s.DominantSource), s.DominantCost)
		}
		b.WriteByte('\n')
		for _, d := range s.Duplicates {
			locs := make([]string, len(d.Lines))
			for j, ln := range d.Lines {
				src := 0
				if j < len(d.Source) {
					src = d.Source[j]
				}
				locs[j] = loc(ln, src)
			}
			fmt.Fprintf(&b, "    %s written %d× in one pass with no read between: %s\n",
				d.Target, len(d.Lines), strings.Join(locs, ", "))
		}
		if len(s.Duplicates) > 0 {
			b.WriteString("      (the program only sees the last one; the device still sees each — merge them if none is a\n" +
				"       deliberate pulse, and prefer one state check around the whole block)\n")
		}
		if s.Idle {
			b.WriteString("    idle: this segment only yields and jumps back, so the chip spends a whole tick on it —\n" +
				"          two yields in a row look like this and halve the loop's rate.\n")
		}
		if s.Poll {
			b.WriteString("    poll: this segment never yields and only re-reads devices — the chip spins until the\n" +
				"          value changes, burning the tick. Put a yield() in the loop to check once per tick.\n")
		}
		if s.Exceeds && s.WriteTargets >= 4 {
			fmt.Fprintf(&b, "    hint: this segment writes %d device targets every pass — if their values rarely change, one\n"+
				"          state check around the whole block is much cheaper than guarding each write (keep the\n"+
				"          transitions outside the check; see docs/tick-budget.md).\n", s.WriteTargets)
		}
	}
	for _, l := range r.Loops {
		trips := "?"
		if l.Trips > 0 {
			trips = strconv.Itoa(l.Trips)
		}
		spans := ""
		if l.Spans {
			spans = " (spans ticks)"
		}
		body := fmt.Sprintf("%d", l.Body)
		if l.BodyMin != l.Body {
			body = fmt.Sprintf("%d..%d", l.BodyMin, l.Body)
		}
		fmt.Fprintf(&b, "  loop %s..%s (header %s): body %s x %s iterations%s\n",
			loc(l.Start, 0), loc(l.End, 0), loc(l.Header, l.Source), body, trips, spans)
	}
	if r.TicksPerRound > 1 {
		body := 0
		for _, l := range r.Loops {
			if l.Spans && l.Body > body {
				body = l.Body
			}
		}
		if body > 0 && (body+r.Limit-1)/r.Limit >= r.TicksPerRound {
			fmt.Fprintf(&b, "  round ~%d ticks: the loop that spans ticks needs that many per pass (body %d instructions, %d per tick)\n",
				r.TicksPerRound, body, r.Limit)
		} else {
			fmt.Fprintf(&b, "  round >=2 ticks: some interval between yields cannot finish within %d instructions, so it carries over\n", r.Limit)
		}
	}
	if anyExceeds {
		b.WriteString("  worst case: a loop between yields can exceed the budget, so the chip resumes mid-loop on the next tick.\n")

	}
	return b.String()
}

// deviceOperand resolves a node's device operand: its name ("" when the
// instruction has none), the write target when it is a device write, whether the
// instruction writes, and whether the operand is one this analysis can name (a
// register-held ReferenceId is not). The operand position comes from the game's
// own signature table.
func deviceOperand(n *node) (dev, key string, write, known bool) {
	ins, ok := builtin.IC10Instructions[n.op]
	if !ok {
		return "", "", false, false
	}
	kinds := strings.Fields(ins.Sig)
	idx := -1
	for i, k := range kinds {
		if strings.Contains(k, "DEVICE") {
			idx = i
			break
		}
	}
	if idx < 0 || idx >= len(n.args) {
		return "", "", false, false
	}
	dev = n.args[idx]
	known = isLiteralDevice(dev)
	// Every store form the compiler emits (IR Store/StoreSlot/StoreDyn and the
	// three BatchStore kinds). The target key is everything between the device
	// operand and the value: `s` -> the logic, `ss` -> slot+logic, `sbn` ->
	// name-hash+logic, and so on. Getting this wrong is easy and it silently
	// turns "wrote two different logics" into "wrote the same target twice".
	switch n.op {
	case "s", "ss", "sb", "sbn", "sbs", "put", "putd", "sd", "clr", "clrd":
		write = true
		if len(n.args) > idx+1 {
			key = dev + "." + strings.Join(n.args[idx+1:len(n.args)-1], " ")
		}
	default:
		key = dev // a read: the key is unused
	}
	if write && key == "" {
		key = dev
	}
	if key == "" {
		key = dev
	}
	return dev, key, write, known
}

// isLiteralDevice reports whether a device operand is a port (d0..d5, db) or a
// bare ReferenceId, i.e. something the analysis can name. A register operand
// (an id in rN, a port in drN) is not.
func isLiteralDevice(s string) bool {
	if s == "db" {
		return true
	}
	if len(s) > 1 && s[0] == 'd' {
		if _, err := strconv.Atoi(s[1:]); err == nil {
			return true
		}
	}
	_, err := strconv.Atoi(s)
	return err == nil
}

// dupWrites reports device targets written twice within one pass over the
// worst-case path with no read of that device in between. Passes are delimited
// by visits to a loop header, so "once per iteration" is not reported (that is
// the group-guard case, not a duplicate), and only the executed path is walked,
// so the two arms of an if/else can never be mistaken for one.
func dupWrites(path []int, nodes map[int]*node, headers map[int]bool) []DupWrite {
	type target struct{ dev, key string }

	// Split the path at each return to the dominant loop header: one iteration
	// is one pass. (With no dominant loop the whole path is one pass.)
	// One pass is one iteration of the innermost loop on the path, so a write
	// that repeats every iteration (a deliberate re-assertion, or a poll loop's
	// read) is not mistaken for dead weight: cut at *every* loop header, not just
	// the dominant one.
	start := 0
	passes := [][2]int{}
	if len(headers) > 0 {
		for i, ln := range path {
			if i > start && headers[ln] {
				passes = append(passes, [2]int{start, i})
				start = i
			}
		}
	}
	passes = append(passes, [2]int{start, len(path)})

	seen := map[target]bool{}
	var out []DupWrite
	for _, p := range passes {
		writes := map[target][]int{} // this pass's unredeemed writes, by target
		live := map[target]bool{}
		byDev := map[string][]target{}
		for _, ln := range path[p[0]:p[1]] {
			n := nodes[ln]
			if n == nil {
				continue
			}
			dev, key, isWrite, known := deviceOperand(n)
			if dev == "" {
				continue // no device operand
			}
			if !known {
				// A device the analysis cannot name may alias any of them.
				writes, live, byDev = map[target][]int{}, map[target]bool{}, map[string][]target{}
				continue
			}
			if !isWrite {
				// Reading the device consumes the writes before it: they are no
				// longer dead.
				for _, t := range byDev[dev] {
					delete(writes, t)
					delete(live, t)
				}
				delete(byDev, dev)
				continue
			}
			t := target{dev, key}
			writes[t] = append(writes[t], ln)
			live[t] = true
			byDev[dev] = append(byDev[dev], t)
		}
		for t, lns := range writes {
			if len(lns) < 2 || seen[t] {
				continue
			}
			seen[t] = true
			out = append(out, DupWrite{Target: t.key, Lines: append([]int(nil), lns...)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out
}

// Triage contrasts the static worst case with a measured run, so an overrun on a
// rarely-taken path is not mistaken for a loop that is hot every tick. It
// returns "" when there is nothing to say (no measurement, or nothing exceeds).
func (r *Report) Triage() string {
	if r.Dynamic == nil {
		return ""
	}
	exceeds := false
	for _, s := range r.Segments {
		if s.Exceeds {
			exceeds = true
			break
		}
	}
	if !exceeds {
		return ""
	}
	d := r.Dynamic
	switch {
	case d.Avg*3 < float64(r.Limit):
		return fmt.Sprintf("  note: the overrun is on a rarely-taken path (measured avg %.0f of %d over %d ticks): the chip just\n"+
			"        spans ticks there, so the steady state is still ~1 tick per round. Add a yield on that path\n"+
			"        if you want it explicit, otherwise ignore this.\n",
			d.Avg, r.Limit, d.Ticks)
	case d.Avg*4 >= float64(r.Limit)*3:
		return fmt.Sprintf("  note: this loop really is over the budget every tick (measured avg %.0f of %d over %d ticks).\n",
			d.Avg, r.Limit, d.Ticks)
	default:
		return fmt.Sprintf("  note: measured avg %.0f of %d instructions/tick over %d ticks.\n", d.Avg, r.Limit, d.Ticks)
	}
}

// loc renders an IC10 line, adding its source line when known.
func loc(ic10, source int) string {
	if source > 0 {
		return fmt.Sprintf("L%d (src L%d)", ic10+1, source)
	}
	return fmt.Sprintf("L%d", ic10+1)
}
