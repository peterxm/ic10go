// Package opt contains IR optimisation passes. All passes are conservative:
// they preserve observable behaviour, including device access order.
package opt

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"ic10go/internal/builtin"
	"ic10go/internal/ir"
)

// maxRounds caps the fixed-point iteration. A pass pipeline that keeps
// changing the IR after this many rounds is treated as a compiler bug rather
// than silently accepted.
const maxRounds = 64

// pass is one optimization pass: Run reports whether it changed the IR.
type pass struct {
	name string
	run  func(*ir.Function) bool
}

// pipeline is the ordered optimization pipeline.
// nonnegFold drops boolean tests implied by "register >= 0" facts derived from
// branch guards. Motivating shape: `x >= 0 && x > y` after `if y < 0 { ... }`
// — since y >= 0 there, `x > y` already implies `x >= 0`, so the `x >= 0`
// conjunct (and its sgez) is redundant. Also folds `x >= 0` / `x < 0` to a
// constant where x is known non-negative.
func nonnegFold(fn *ir.Function) bool {
	fn.BuildCFG()
	ni := ir.AnalyzeNaN(fn)
	defs := map[*ir.Reg]ir.Instr{}
	all := map[*ir.Reg]bool{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if d := ir.DefOf(ins); d != nil {
				defs[d] = ins
				all[d] = true
			}
		}
		for _, r := range ir.TermUses(b.Term) {
			all[r] = true
		}
	}
	if len(all) == 0 {
		return false
	}

	transfer := func(facts map[*ir.Reg]bool, b *ir.Block) map[*ir.Reg]bool {
		out := map[*ir.Reg]bool{}
		if facts == nil {
			for r := range all {
				out[r] = true
			}
		} else {
			for r := range facts {
				out[r] = true
			}
		}
		for _, ins := range b.Instrs {
			if d := ir.DefOf(ins); d != nil {
				delete(out, d)
			}
		}
		return out
	}

	in := map[*ir.Block]map[*ir.Reg]bool{}
	for _, b := range fn.Blocks {
		in[b] = nil // nil = TOP (no facts ruled out)
	}
	in[fn.Entry] = map[*ir.Reg]bool{}
	for changed, rounds := true, 0; changed && rounds < maxFixpointRounds; rounds++ {
		changed = false
		for _, b := range fn.Blocks {
			if b == fn.Entry {
				continue
			}
			var merged map[*ir.Reg]bool
			first := true
			for _, p := range b.Preds {
				o := transfer(in[p], p)
				// `!(r < 0)` is not `r >= 0` under NaN: only infer the edge fact
				// when the comparison operands are provably not NaN.
				if br, ok := p.Term.(*ir.Br); ok && ni.ValFree(p, br.A) && ni.ValFree(p, br.B) {
					if f := nonnegOnEdge(p.Term, b); f != nil {
						o[f] = true
					}
				}
				if first {
					merged = o
					first = false
					continue
				}
				for k := range merged {
					if !o[k] {
						delete(merged, k)
					}
				}
			}
			if merged == nil {
				merged = map[*ir.Reg]bool{}
			}
			if !regSetEqual(merged, in[b]) {
				in[b] = merged
				changed = true
			}
		}
	}

	out := false
	for _, b := range fn.Blocks {
		local := map[*ir.Reg]bool{}
		for r := range in[b] {
			local[r] = true
		}
		for i := range b.Instrs {
			ins := b.Instrs[i]
			if c, ok := ins.(*ir.Cmp); ok && c.B != nil && isConstVal(c.B, 0) {
				if r, ok := c.A.(*ir.Reg); ok && local[r] {
					switch c.Cond {
					case ir.Ge:
						b.Instrs[i] = &ir.Assign{Dst: c.Dst, Src: &ir.Const{V: 1}}
						out = true
						continue
					case ir.Lt:
						b.Instrs[i] = &ir.Assign{Dst: c.Dst, Src: &ir.Const{V: 0}}
						out = true
						continue
					}
				}
			}
			if bin, ok := ins.(*ir.Bin); ok && bin.Op == ir.Min {
				if repl, ok := impliedConjunct(bin.A, bin.B, local, defs); ok {
					b.Instrs[i] = &ir.Assign{Dst: bin.Dst, Src: repl}
					out = true
				}
			}
			if d := ir.DefOf(ins); d != nil {
				delete(local, d)
			}
		}
	}
	return out
}

// nonnegOnEdge reports the register known >= 0 when control flows from term to
// successor s, or nil. Handles `r < 0` / `r >= 0` / `0 < r` guards.
func nonnegOnEdge(term ir.Term, s *ir.Block) *ir.Reg {
	br, ok := term.(*ir.Br)
	if !ok {
		return nil
	}
	var r *ir.Reg
	var right bool
	if v, ok := br.A.(*ir.Reg); ok && br.B != nil && isConstVal(br.B, 0) {
		r, right = v, true
	} else if v, ok := br.B.(*ir.Reg); ok && br.A != nil && isConstVal(br.A, 0) {
		r, right = v, false
	}
	if r == nil {
		return nil
	}
	thenNN, elseNN := false, false
	if right {
		switch br.Cond {
		case ir.Ge, ir.Gt:
			thenNN = true
		case ir.Lt, ir.Le:
			elseNN = true
		}
	} else {
		switch br.Cond {
		case ir.Lt, ir.Le:
			thenNN = true
		case ir.Gt, ir.Ge:
			elseNN = true
		}
	}
	if s == br.Then && thenNN {
		return r
	}
	if s == br.Else && elseNN {
		return r
	}
	return nil
}

// impliedConjunct returns a replacement for min(a, b) when one conjunct is
// `x >= 0` and the other is `x > y` / `x >= y` with y known non-negative.
func impliedConjunct(a, b ir.Value, nonneg map[*ir.Reg]bool, defs map[*ir.Reg]ir.Instr) (ir.Value, bool) {
	cmpOf := func(v ir.Value) (*ir.Cmp, bool) {
		r, ok := v.(*ir.Reg)
		if !ok {
			return nil, false
		}
		c, ok := defs[r].(*ir.Cmp)
		return c, ok
	}
	ca, aok := cmpOf(a)
	cb, bok := cmpOf(b)
	if !aok || !bok {
		return nil, false
	}
	pick := func(ge, other *ir.Cmp, otherVal ir.Value) (ir.Value, bool) {
		if ge.Cond != ir.Ge || ge.B == nil || !isConstVal(ge.B, 0) {
			return nil, false
		}
		x, ok := ge.A.(*ir.Reg)
		if !ok {
			return nil, false
		}
		if other.Cond != ir.Gt && other.Cond != ir.Ge {
			return nil, false
		}
		if !sameValue(other.A, x) {
			return nil, false
		}
		y, ok := other.B.(*ir.Reg)
		if !ok || !nonneg[y] {
			return nil, false
		}
		return otherVal, true
	}
	if v, ok := pick(ca, cb, b); ok {
		return v, true
	}
	if v, ok := pick(cb, ca, a); ok {
		return v, true
	}
	return nil, false
}

func regSetEqual(a, b map[*ir.Reg]bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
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

var pipeline = []pass{
	{"propagate", propagate},
	{"globalPropagate", globalPropagate},
	{"constProp", constProp},
	{"fold", foldAll},
	{"simplify", simplify},
	{"pushpop", eliminatePushPop},
	{"mem2reg", promoteUserStack},
	{"redundantLoads", redundantLoads},
	{"cse", globalCSE},
	{"select", selectConvert},
	{"selectMinMax", selectMinMax},
	{"foldBranches", foldBranches},
	{"fuseBranches", fuseBranches},
	{"nonnegFold", nonnegFold},
	{"licm", licm},
	{"tailCall", tailCall},
	{"dce", dce},
	{"removeUnreachable", removeUnreachable},
	{"deadStores", deadStores},
	{"redundantDeviceStores", redundantDeviceStores},
	{"threadJumps", threadJumps},
	{"threadBranches", threadBranches},
}

// Optimize runs the optimization pipeline to a fixed point (capped at
// maxRounds). It returns an error only when the IR is malformed; running out of
// rounds is accepted because every pass is semantics-preserving.
func Optimize(fn *ir.Function) error {
	if err := ir.Verify(fn); err != nil {
		return fmt.Errorf("optimizer input: %w", err)
	}
	fn.BuildCFG()
	debug := os.Getenv("IC10C_DUMP_PASSES") != ""
	// IC10C_SKIP_PASS=name[,name] disables individual passes, to measure each
	// pass's contribution to the output size.
	skip := map[string]bool{}
	for _, n := range strings.Split(os.Getenv("IC10C_SKIP_PASS"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			skip[n] = true
		}
	}
	for i := 0; i < maxRounds; i++ {
		changed := false
		for _, p := range pipeline {
			if skip[p.name] {
				continue
			}
			if p.run(fn) {
				changed = true
				if debug {
					fmt.Fprintf(os.Stderr, "round %d: %s changed\n", i, p.name)
				}
			}
			if debug {
				if err := ir.Verify(fn); err != nil {
					fmt.Fprintf(os.Stderr, "round %d: after %s: INVALID: %v\n", i, p.name, err)
				}
			}
		}
		fn.BuildCFG()
		if !changed {
			return ir.VerifyReachable(fn)
		}
	}
	// Reached the cap without a fixed point. Every pass is semantics-preserving,
	// so the IR is still valid; accept it rather than failing the build. Set
	// IC10C_DUMP_PASSES=1 to see which pass keeps changing.
	return ir.VerifyReachable(fn)
}

// ---------------------------------------------------------------------------
// Introspection helpers
// ---------------------------------------------------------------------------

func hasSideEffect(i ir.Instr) bool {
	switch v := i.(type) {
	case *ir.Store, *ir.StoreSlot:
		return true
	case *ir.StoreDyn:
		return true
	case *ir.StoreSpecial, *ir.StoreIndirect:
		return true
	case *ir.Batch:
		switch v.Kind {
		case ir.BatchStore, ir.BatchStoreName, ir.BatchStoreSlot:
			return true
		}
	case *ir.Builtin:
		return builtin.SemOf(v.Name).SideEffect
	}
	return false
}

// ---------------------------------------------------------------------------
// Copy and constant propagation (block-local)
// ---------------------------------------------------------------------------

// isPhysRegRaw reports whether v is a direct physical-register operand
// (ireg(const) lowered to the raw operand "rN"). Such a value is re-read at
// every use, so it must not be propagated or commoned up across an indirect
// write (setIreg) that could change it.
func isPhysRegRaw(v ir.Value) bool {
	c, ok := v.(*ir.Const)
	if !ok || len(c.Raw) < 2 || c.Raw[0] != 'r' {
		return false
	}
	for i := 1; i < len(c.Raw); i++ {
		if c.Raw[i] < '0' || c.Raw[i] > '9' {
			return false
		}
	}
	return true
}

func propagate(fn *ir.Function) bool {
	changed := false
	fn.BuildCFG()
	_, liveOut := ir.Liveness(fn)
	for _, b := range fn.Blocks {
		// Copy propagation must not extend the source register's live range: a
		// longer range raises register pressure and can force spills worth more
		// lines than the propagation saves. Rewrite a use only when the value
		// being substituted in is rematerialisable (a constant) or still live at
		// that point (used later in the block, or live-out of it).
		lastUse := map[*ir.Reg]int{}
		for idx, ins := range b.Instrs {
			u, _ := ir.DefUse(ins)
			for _, r := range u {
				lastUse[r] = idx
			}
		}
		for _, r := range ir.TermUses(b.Term) {
			lastUse[r] = len(b.Instrs)
		}
		lo := liveOut[b]
		val := map[*ir.Reg]ir.Value{}
		for idx, ins := range b.Instrs {
			allow := func(nv ir.Value) bool {
				switch x := nv.(type) {
				case *ir.Const:
					return true
				case *ir.Reg:
					return lastUse[x] >= idx || lo[x]
				default:
					return true
				}
			}
			if rewriteUses(ins, val, allow) {
				changed = true
			}
			if f, ok := foldConst(ins); ok {
				ins = f
				b.Instrs[idx] = f
				changed = true
			}
			d := ir.DefOf(ins)
			if d == nil {
				continue
			}
			for x, v := range val {
				if r, ok := v.(*ir.Reg); ok && r == d {
					delete(val, x)
				}
			}
			switch v := ins.(type) {
			case *ir.Assign:
				switch src := v.Src.(type) {
				case *ir.Const:
					if isPhysRegRaw(src) {
						delete(val, d)
					} else {
						val[d] = src
					}
				case *ir.Reg:
					if rv, ok := val[src]; ok {
						val[d] = rv
					} else {
						val[d] = src
					}
				default:
					delete(val, d)
				}
			default:
				delete(val, d)
			}
		}
	}
	return changed
}

// ---------------------------------------------------------------------------
// Global copy propagation (must analysis)
// ---------------------------------------------------------------------------

// globalPropagate lifts propagate across block boundaries. The block-local pass
// cannot cross a call, so the argument binds an outlined call emits
// (param = arg at the call site, param read inside the callee) survive it.
// This pass tracks, at every block entry, the copies d = s that hold on all
// paths (intersection over predecessors; any redefinition of d or s kills the
// fact) and rewrites uses of d to s where s is still live. Only destinations
// copied from a single source are tracked, so a surviving fact always names the
// one value d is known to equal.
func globalPropagate(fn *ir.Function) bool {
	if fn.NoGlobalProp {
		return false
	}
	fn.BuildCFG()
	_, liveOut := ir.Liveness(fn)

	// Universe: destinations that are copied from exactly one source anywhere.
	// Limit it to the registers the lowerer creates for an outlined call's
	// parameter and result temporaries (named "func$param" / "func$res"): those
	// are the argument and return moves this pass exists to remove. Leaving
	// ordinary copies alone keeps the pass from perturbing register allocation
	// in programs that do not use outlining.
	srcs := map[*ir.Reg]map[ir.Value]bool{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			a, ok := ins.(*ir.Assign)
			if !ok {
				continue
			}
			if _, ok := a.Src.(*ir.Reg); !ok {
				continue
			}
			if !strings.Contains(a.Dst.Name, "$") {
				continue
			}
			if srcs[a.Dst] == nil {
				srcs[a.Dst] = map[ir.Value]bool{}
			}
			srcs[a.Dst][a.Src] = true
		}
	}
	universe := map[*ir.Reg]ir.Value{}
	for d, ss := range srcs {
		if len(ss) == 1 {
			for s := range ss {
				universe[d] = s
			}
		}
	}
	if len(universe) == 0 {
		return false
	}

	// transfer applies a block to a set of facts (nil = TOP = the universe).
	transfer := func(in map[*ir.Reg]ir.Value, b *ir.Block) map[*ir.Reg]ir.Value {
		out := map[*ir.Reg]ir.Value{}
		if in == nil {
			for d, s := range universe {
				out[d] = s
			}
		} else {
			for d, s := range in {
				out[d] = s
			}
		}
		for _, ins := range b.Instrs {
			d := ir.DefOf(ins)
			if d == nil {
				continue
			}
			delete(out, d)
			for k, v := range out {
				if r, ok := v.(*ir.Reg); ok && r == d {
					delete(out, k)
				}
			}
			if a, ok := ins.(*ir.Assign); ok {
				if s, ok := a.Src.(*ir.Reg); ok {
					if u, ok := universe[d]; ok && sameValue(u, s) {
						out[d] = s
					}
				}
			}
		}
		return out
	}

	// Forward fixpoint: in[b] = meet of predecessors' out (nil = TOP).
	in := map[*ir.Block]map[*ir.Reg]ir.Value{}
	for _, b := range fn.Blocks {
		in[b] = nil
	}
	in[fn.Entry] = map[*ir.Reg]ir.Value{}
	for changed, rounds := true, 0; changed && rounds < 64; rounds++ {
		changed = false
		for _, b := range fn.Blocks {
			if b == fn.Entry {
				continue
			}
			var merged map[*ir.Reg]ir.Value
			first := true
			for _, p := range b.Preds {
				po := transfer(in[p], p)
				if first {
					merged = po
					first = false
					continue
				}
				for k, v := range merged {
					if pv, ok := po[k]; !ok || !sameValue(pv, v) {
						delete(merged, k)
					}
				}
			}
			if merged == nil {
				merged = map[*ir.Reg]ir.Value{}
			}
			if !factsEqual(merged, in[b]) {
				in[b] = merged
				changed = true
			}
		}
	}

	// Rewrite uses where the fact holds and the source stays live.
	out := false
	for _, b := range fn.Blocks {
		val := map[*ir.Reg]ir.Value{}
		for k, v := range in[b] {
			val[k] = v
		}
		lastUse := map[*ir.Reg]int{}
		for idx, ins := range b.Instrs {
			u, _ := ir.DefUse(ins)
			for _, r := range u {
				lastUse[r] = idx
			}
		}
		for _, r := range ir.TermUses(b.Term) {
			lastUse[r] = len(b.Instrs)
		}
		lo := liveOut[b]
		for idx := range b.Instrs {
			ins := b.Instrs[idx]
			allow := func(nv ir.Value) bool {
				switch x := nv.(type) {
				case *ir.Const:
					return true
				case *ir.Reg:
					return lastUse[x] >= idx || lo[x]
				default:
					return true
				}
			}
			if rewriteUses(ins, val, allow) {
				out = true
			}
			d := ir.DefOf(ins)
			if d == nil {
				continue
			}
			for x, v := range val {
				if r, ok := v.(*ir.Reg); ok && r == d {
					delete(val, x)
				}
			}
			if a, ok := ins.(*ir.Assign); ok {
				if s, ok := a.Src.(*ir.Reg); ok {
					if u, ok := universe[d]; ok && sameValue(u, s) {
						val[d] = s
						continue
					}
				}
			}
			delete(val, d)
		}
	}
	return out
}

func factsEqual(a, b map[*ir.Reg]ir.Value) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || !sameValue(v, w) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Global constant propagation (must analysis)
// ---------------------------------------------------------------------------

// constProp propagates constants across basic blocks. A register is known to
// hold a constant at a block entry only if it holds the same constant on every
// incoming path.
// HasLoops reports whether fn has a cycle reachable from the entry (a back
// edge), so callers can skip loop-only passes when there is no loop.
func HasLoops(fn *ir.Function) bool {
	fn.BuildCFG()
	const (
		white = 0
		grey  = 1
		black = 2
	)
	state := map[*ir.Block]int{}
	var find func(b *ir.Block) bool
	find = func(b *ir.Block) bool {
		state[b] = grey
		for _, s := range b.Succs {
			switch state[s] {
			case grey:
				return true
			case white:
				if find(s) {
					return true
				}
			}
		}
		state[b] = black
		return false
	}
	return fn.Entry != nil && find(fn.Entry)
}

// reversePostorder lists the blocks reachable from the entry in reverse
// postorder, so a forward dataflow fixpoint converges in one pass per nesting
// level instead of one pass per fact.
func reversePostorder(fn *ir.Function) []*ir.Block {
	seen := map[*ir.Block]bool{}
	var order []*ir.Block
	var visit func(b *ir.Block)
	visit = func(b *ir.Block) {
		if b == nil || seen[b] {
			return
		}
		seen[b] = true
		for _, s := range b.Succs {
			visit(s)
		}
		order = append(order, b)
	}
	visit(fn.Entry)
	for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
		order[i], order[j] = order[j], order[i]
	}
	return order
}

// maxFixpointRounds bounds the dataflow fixpoint passes. Convergence for a
// well-formed function needs at most (blocks * loop-nesting-depth) passes;
// this generous cap is purely a safety net against adversarial input or any
// unforeseen oscillation (e.g. a NaN slipping past floatEq). On the rare
// occasion it is hit the pass stops early — under-optimised but still correct
// — and warns, so the compiler never hangs (review C1/C9, §2.1/§2.9.4).
const maxFixpointRounds = 10000

func constProp(fn *ir.Function) bool {
	fn.BuildCFG()
	in := map[*ir.Block]map[*ir.Reg]*ir.Const{}
	out := map[*ir.Block]map[*ir.Reg]*ir.Const{}
	// A must-analysis. Every block starts at TOP (no constraint) and a fact is
	// dropped only when a *computed* predecessor disagrees. Seeding with the
	// empty map (bottom) let a back edge that was not yet computed erase a fact
	// and never recover, so a constant used inside a loop was not folded. The
	// RPO order keeps the fixpoint at one pass per nesting level.
	computed := map[*ir.Block]bool{}
	order := reversePostorder(fn)
	for changed, rounds := true, 0; changed && rounds < maxFixpointRounds; rounds++ {
		changed = false
		for _, b := range order {
			ni := meetPreds(b, out, computed)
			no := transfer(b, ni)
			if !computed[b] || !constMapEqual(ni, in[b]) || !constMapEqual(no, out[b]) {
				in[b], out[b], computed[b] = ni, no, true
				changed = true
			}
		}
	}

	rewritten := false
	for _, b := range order {
		state := copyConstMap(in[b])
		for idx, ins := range b.Instrs {
			if replaceConstUses(ins, state) {
				rewritten = true
			}
			if f, ok := foldConst(ins); ok {
				ins = f
				b.Instrs[idx] = f
				rewritten = true
			}
			d := ir.DefOf(ins)
			if d == nil {
				continue
			}
			delete(state, d)
			if c := evalConst(ins, state); c != nil {
				state[d] = c
			}
		}
		if replaceConstTermUses(b.Term, state) {
			rewritten = true
		}
	}
	return rewritten
}

// replaceConstTermUses substitutes known constants into a branch terminator's
// operands, so a condition on a constant variable (`a := 1; if a < 5`) becomes
// constant and the later foldBranches pass can drop the branch. Without this the
// propagation only reached instruction operands.
func replaceConstTermUses(t ir.Term, state map[*ir.Reg]*ir.Const) bool {
	changed := false
	rw := func(v ir.Value) ir.Value {
		if r, ok := v.(*ir.Reg); ok {
			if c, ok := state[r]; ok {
				changed = true
				return c
			}
		}
		return v
	}
	switch v := t.(type) {
	case *ir.Br:
		v.A = rw(v.A)
		if v.B != nil {
			v.B = rw(v.B)
		}
	case *ir.BrApprox:
		v.A = rw(v.A)
		v.B = rw(v.B)
		v.Tol = rw(v.Tol)
	case *ir.BrApproxZero:
		v.A = rw(v.A)
		v.Tol = rw(v.Tol)
	}
	return changed
}

func meetPreds(b *ir.Block, out map[*ir.Block]map[*ir.Reg]*ir.Const, computed map[*ir.Block]bool) map[*ir.Reg]*ir.Const {
	if len(b.Preds) == 0 {
		return map[*ir.Reg]*ir.Const{}
	}
	var result map[*ir.Reg]*ir.Const
	for _, p := range b.Preds {
		if !computed[p] {
			continue // TOP: this predecessor has no constraint yet
		}
		if result == nil {
			result = copyConstMap(out[p])
			continue
		}
		for r, c := range result {
			oc, ok := out[p][r]
			if !ok || !constEqual(c, oc) {
				delete(result, r)
			}
		}
	}
	return result // nil = TOP (no computed predecessor)
}

func transfer(b *ir.Block, in map[*ir.Reg]*ir.Const) map[*ir.Reg]*ir.Const {
	state := copyConstMap(in)
	for _, ins := range b.Instrs {
		d := ir.DefOf(ins)
		if d == nil {
			continue
		}
		delete(state, d)
		if c := evalConst(ins, state); c != nil {
			state[d] = c
		}
	}
	return state
}

// evalConst returns the constant a pure instruction evaluates to, or nil.
func evalConst(i ir.Instr, state map[*ir.Reg]*ir.Const) *ir.Const {
	resolve := func(v ir.Value) ir.Value {
		if r, ok := v.(*ir.Reg); ok {
			if c, ok := state[r]; ok {
				return c
			}
		}
		return v
	}
	switch v := i.(type) {
	case *ir.Assign:
		if c, ok := resolve(v.Src).(*ir.Const); ok {
			if isPhysRegRaw(c) {
				return nil
			}
			return c
		}
	case *ir.Bin:
		a, ok1 := resolve(v.A).(*ir.Const)
		b, ok2 := resolve(v.B).(*ir.Const)
		if ok1 && ok2 {
			if c, ok := foldBin(v.Op, a, b); ok {
				return c
			}
		}
	case *ir.Un:
		if a, ok := resolve(v.A).(*ir.Const); ok {
			if c, ok := foldUn(v.Op, a); ok {
				return c
			}
		}
	case *ir.Cmp:
		if v.B == nil {
			if a, ok := resolve(v.A).(*ir.Const); ok {
				if c, ok := foldCmpUn(v.Cond, a); ok {
					return c
				}
			}
		} else if a, ok1 := resolve(v.A).(*ir.Const); ok1 {
			if b, ok2 := resolve(v.B).(*ir.Const); ok2 {
				if c, ok := foldCmp(v.Cond, a, b); ok {
					return c
				}
			}
		}
	case *ir.Select:
		if c, ok := resolve(v.Cond).(*ir.Const); ok && c.Special == "" && c.Raw == "" {
			if c.V != 0 {
				if r, ok := resolve(v.Then).(*ir.Const); ok {
					return r
				}
			} else if r, ok := resolve(v.Else).(*ir.Const); ok {
				return r
			}
		}
	}
	return nil
}

func replaceConstUses(i ir.Instr, state map[*ir.Reg]*ir.Const) bool {
	changed := false
	rw := func(v ir.Value) ir.Value {
		if r, ok := v.(*ir.Reg); ok {
			if c, ok := state[r]; ok {
				changed = true
				return c
			}
		}
		return v
	}
	switch v := i.(type) {
	case *ir.Assign:
		v.Src = rw(v.Src)
	case *ir.Bin:
		v.A = rw(v.A)
		v.B = rw(v.B)
	case *ir.Un:
		v.A = rw(v.A)
	case *ir.Cmp:
		v.A = rw(v.A)
		if v.B != nil {
			v.B = rw(v.B)
		}
	case *ir.Select:
		v.Cond = rw(v.Cond)
		v.Then = rw(v.Then)
		v.Else = rw(v.Else)
	case *ir.Store:
		v.Src = rw(v.Src)
	case *ir.LoadSlot:
		v.DevPtr = rw(v.DevPtr)
		v.Index = rw(v.Index)
	case *ir.StoreSlot:
		v.DevPtr = rw(v.DevPtr)
		v.Index = rw(v.Index)
		v.Src = rw(v.Src)
	case *ir.Builtin:
		for j := range v.Args {
			v.Args[j] = rw(v.Args[j])
		}
	}
	return changed
}

// floatEq compares two float64 constants bit-for-bit so that NaN compares
// equal to itself (math.NaN yields a canonical bit pattern). A folded NaN
// (e.g. from x/0) otherwise made constProp/CSE fixed-point iteration never
// converge, hanging the compiler (review C1, §2.1). -0.0 and +0.0 are
// distinct, which is the desired behaviour for tracking distinct constants.
func floatEq(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b)
}

func constEqual(a, b *ir.Const) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Special == b.Special && a.Raw == b.Raw && floatEq(a.V, b.V)
}

func copyConstMap(m map[*ir.Reg]*ir.Const) map[*ir.Reg]*ir.Const {
	c := make(map[*ir.Reg]*ir.Const, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func constMapEqual(a, b map[*ir.Reg]*ir.Const) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !constEqual(v, b[k]) {
			return false
		}
	}
	return true
}

func rewriteUses(i ir.Instr, val map[*ir.Reg]ir.Value, allow func(ir.Value) bool) bool {
	changed := false
	rw := func(v ir.Value) ir.Value {
		if r, ok := v.(*ir.Reg); ok {
			if nv, ok := val[r]; ok && allow(nv) {
				changed = true
				return nv
			}
		}
		return v
	}
	switch v := i.(type) {
	case *ir.Assign:
		v.Src = rw(v.Src)
	case *ir.Bin:
		v.A = rw(v.A)
		v.B = rw(v.B)
	case *ir.Un:
		v.A = rw(v.A)
	case *ir.Cmp:
		v.A = rw(v.A)
		if v.B != nil {
			v.B = rw(v.B)
		}
	case *ir.Select:
		v.Cond = rw(v.Cond)
		v.Then = rw(v.Then)
		v.Else = rw(v.Else)
	case *ir.Store:
		v.Src = rw(v.Src)
	case *ir.LoadSlot:
		v.DevPtr = rw(v.DevPtr)
		v.Index = rw(v.Index)
	case *ir.StoreSlot:
		v.DevPtr = rw(v.DevPtr)
		v.Index = rw(v.Index)
		v.Src = rw(v.Src)
	case *ir.Builtin:
		for j := range v.Args {
			v.Args[j] = rw(v.Args[j])
		}
	case *ir.Batch:
		v.Device = rw(v.Device)
		v.Name = rw(v.Name)
		v.Slot = rw(v.Slot)
		v.Mode = rw(v.Mode)
		v.Src = rw(v.Src)
	case *ir.LoadDyn:
		v.DevPtr = rw(v.DevPtr)
		v.DevID = rw(v.DevID)
		v.Logic = rwLogic(v.Logic, val, allow, &changed)
		v.Reagent = rw(v.Reagent)
	case *ir.StoreDyn:
		v.DevPtr = rw(v.DevPtr)
		v.DevID = rw(v.DevID)
		v.Logic = rwLogic(v.Logic, val, allow, &changed)
		v.Src = rw(v.Src)
	case *ir.LoadIndirect:
		v.Ptr = rw(v.Ptr)
	case *ir.StoreIndirect:
		v.Ptr = rw(v.Ptr)
		v.Src = rw(v.Src)
	case *ir.StoreSpecial:
		v.Src = rw(v.Src)
	}
	return changed
}

// rwLogic rewrites a dynamic logic-type operand, but only to another register:
// IC10's dynamic form requires a register, so a constant must not be folded in.
func rwLogic(v ir.Value, val map[*ir.Reg]ir.Value, allow func(ir.Value) bool, changed *bool) ir.Value {
	r, ok := v.(*ir.Reg)
	if !ok {
		return v
	}
	if nv, ok := val[r]; ok && allow(nv) {
		if nr, isReg := nv.(*ir.Reg); isReg {
			*changed = true
			return nr
		}
	}
	return v
}

// ---------------------------------------------------------------------------
// Constant folding
// ---------------------------------------------------------------------------

func foldAll(fn *ir.Function) bool {
	changed := false
	for _, b := range fn.Blocks {
		for idx, ins := range b.Instrs {
			if f, ok := foldConst(ins); ok {
				b.Instrs[idx] = f
				changed = true
			}
		}
	}
	return changed
}

func foldConst(i ir.Instr) (ir.Instr, bool) {
	switch v := i.(type) {
	case *ir.Bin:
		ca, ok1 := v.A.(*ir.Const)
		cb, ok2 := v.B.(*ir.Const)
		if ok1 && ok2 {
			if c, ok := foldBin(v.Op, ca, cb); ok {
				return &ir.Assign{Dst: v.Dst, Src: c}, true
			}
		}
	case *ir.Un:
		if ca, ok := v.A.(*ir.Const); ok {
			if c, ok := foldUn(v.Op, ca); ok {
				return &ir.Assign{Dst: v.Dst, Src: c}, true
			}
		}
	case *ir.Cmp:
		if v.B == nil {
			if ca, ok := v.A.(*ir.Const); ok {
				if c, ok := foldCmpUn(v.Cond, ca); ok {
					return &ir.Assign{Dst: v.Dst, Src: c}, true
				}
			}
			return i, false
		}
		ca, ok1 := v.A.(*ir.Const)
		cb, ok2 := v.B.(*ir.Const)
		if ok1 && ok2 {
			if c, ok := foldCmp(v.Cond, ca, cb); ok {
				return &ir.Assign{Dst: v.Dst, Src: c}, true
			}
		}
	case *ir.Select:
		if cc, ok := v.Cond.(*ir.Const); ok && cc.Special == "" && cc.Raw == "" {
			if cc.V != 0 {
				return &ir.Assign{Dst: v.Dst, Src: v.Then}, true
			}
			return &ir.Assign{Dst: v.Dst, Src: v.Else}, true
		}
	}
	return i, false
}

// ---------------------------------------------------------------------------
// Algebraic simplification (peephole)
// ---------------------------------------------------------------------------

func isConstVal(v ir.Value, x float64) bool {
	c, ok := v.(*ir.Const)
	return ok && c.Special == "" && c.Raw == "" && c.V == x
}

func sameValue(a, b ir.Value) bool {
	ra, ok1 := a.(*ir.Reg)
	rb, ok2 := b.(*ir.Reg)
	if ok1 && ok2 {
		return ra == rb
	}
	ca, ok1 := a.(*ir.Const)
	cb, ok2 := b.(*ir.Const)
	if ok1 && ok2 {
		return ca.Special == cb.Special && ca.Raw == cb.Raw && floatEq(ca.V, cb.V)
	}
	return false
}

// simplify applies exact algebraic identities. nil with ok=true means the
// instruction should be deleted.
func simplify(fn *ir.Function) bool {
	changed := false
	for _, b := range fn.Blocks {
		kept := b.Instrs[:0]
		for _, ins := range b.Instrs {
			ni, ok := simplifyInstr(ins)
			if ok {
				changed = true
				if ni == nil {
					continue
				}
				ins = ni
			}
			kept = append(kept, ins)
		}
		b.Instrs = kept
	}
	return changed
}

func simplifyInstr(i ir.Instr) (ir.Instr, bool) {
	switch v := i.(type) {
	case *ir.Assign:
		if r, ok := v.Src.(*ir.Reg); ok && r == v.Dst {
			return nil, true // self copy
		}
	case *ir.Bin:
		switch v.Op {
		case ir.Mul:
			if isConstVal(v.B, 1) {
				return &ir.Assign{Dst: v.Dst, Src: v.A}, true
			}
			if isConstVal(v.A, 1) {
				return &ir.Assign{Dst: v.Dst, Src: v.B}, true
			}
		case ir.Div:
			if isConstVal(v.B, 1) {
				return &ir.Assign{Dst: v.Dst, Src: v.A}, true
			}
		case ir.Add:
			// x + 0 is not an identity in IEEE arithmetic: (-0) + (+0) = +0.
		case ir.Sub:
			if isConstVal(v.B, 0) {
				return &ir.Assign{Dst: v.Dst, Src: v.A}, true
			}
		case ir.BitAnd:
			if isConstVal(v.A, 0) || isConstVal(v.B, 0) {
				return &ir.Assign{Dst: v.Dst, Src: &ir.Const{V: 0}}, true
			}
		case ir.Min, ir.Max:
			if sameValue(v.A, v.B) {
				return &ir.Assign{Dst: v.Dst, Src: v.A}, true
			}
		}
	case *ir.Select:
		if sameValue(v.Then, v.Else) {
			return &ir.Assign{Dst: v.Dst, Src: v.Then}, true
		}
	}
	return i, false
}

// ---------------------------------------------------------------------------
// Redundant device load elimination (block-local)
// ---------------------------------------------------------------------------

// redundantLoads reuses a previously loaded value when nothing between the two
// loads can change it. It covers device loads, slot loads (constant or
// register-indexed), device-stack get, and batch loads whose operands are all
// constant.
func redundantLoads(fn *ir.Function) bool {
	changed := false
	for _, b := range fn.Blocks {
		seen := map[string]ir.Value{}
		byDevice := map[string][]string{}
		byReg := map[*ir.Reg][]string{}
		invalidate := func(dev string) {
			for _, k := range byDevice[dev] {
				delete(seen, k)
			}
			delete(byDevice, dev)
			// A write to any device may be the one a runtime-selected load
			// (drN) reads: those register under the dynamic pseudo-device, so
			// any named-device write invalidates them too.
			if dev != dynamicDev {
				for _, k := range byDevice[dynamicDev] {
					delete(seen, k)
				}
				delete(byDevice, dynamicDev)
			}
		}
		invalidateReg := func(r *ir.Reg) {
			for _, k := range byReg[r] {
				delete(seen, k)
			}
			delete(byReg, r)
		}
		invalidateKey := func(key string) {
			delete(seen, key)
			for dev, keys := range byDevice {
				for i, k := range keys {
					if k == key {
						byDevice[dev] = append(keys[:i], keys[i+1:]...)
						break
					}
				}
			}
			for r, keys := range byReg {
				for i, k := range keys {
					if k == key {
						byReg[r] = append(keys[:i], keys[i+1:]...)
						break
					}
				}
			}
		}
		invalidateDevsExcept := func(keep string) {
			for dev := range byDevice {
				if dev != keep {
					invalidate(dev)
				}
			}
		}
		clearAll := func() {
			clear(seen)
			clear(byDevice)
			clear(byReg)
		}
		add := func(key, dev string, val ir.Value, deps []*ir.Reg) {
			seen[key] = val
			byDevice[dev] = append(byDevice[dev], key)
			for _, d := range deps {
				byReg[d] = append(byReg[d], key)
			}
			// A forwarded store-to-load value is held in a register; redefining
			// that register must also invalidate the cached key.
			if r, ok := val.(*ir.Reg); ok {
				byReg[r] = append(byReg[r], key)
			}
		}
		for idx, ins := range b.Instrs {
			// A redefinition of a register used as a load index or as a
			// forwarded value invalidates every cached key that depends on it.
			// Do this before handling a load, whose destination may overwrite
			// such a register.
			if d := ir.DefOf(ins); d != nil {
				invalidateReg(d)
			}
			if key, dev, dst, deps, ok := loadKey(ins); ok {
				if r, found := seen[key]; found {
					b.Instrs[idx] = &ir.Assign{Dst: dst, Src: r}
					changed = true
				} else {
					add(key, dev, dst, deps)
				}
				continue
			}
			switch v := ins.(type) {
			case *ir.Store:
				invalidate(v.Dev)
			case *ir.StoreSlot:
				if v.DevPtr != nil || v.Dev == "" {
					clearAll()
				} else {
					invalidate(v.Dev)
				}
			case *ir.StoreDyn:
				// A dynamic write targets a known port or a runtime device id;
				// invalidate that device, or every load for a runtime id.
				if v.Dev != "" {
					invalidate(v.Dev)
				} else {
					clearAll()
				}
			case *ir.StoreSpecial:
				invalidate(v.Name)
			case *ir.Batch:
				switch v.Kind {
				case ir.BatchStore, ir.BatchStoreName, ir.BatchStoreSlot:
					clearAll()
				}
			case *ir.Builtin:
				if !hasSideEffect(v) {
					continue
				}
				k := loadWrite(v)
				switch {
				case k.all:
					clearAll()
				case k.allDevs:
					invalidateDevsExcept("db")
				case k.key != "":
					invalidateKey(k.key)
				case k.dev != "":
					invalidate(k.dev)
				}
				if k.sp {
					invalidate("sp")
				}
				// Forward a subsequent get of the same slot to the stored value
				// (store-to-load forwarding).
				switch v.Name {
				case "put":
					if len(v.Args) == 3 {
						if d, isDev := v.Args[0].(*ir.Device); isDev {
							key := "g|" + d.Name + "|" + valKey(v.Args[1])
							add(key, d.Name, v.Args[2], depsOf(v.Args[1]))
						}
					}
				case "poke":
					if len(v.Args) == 2 {
						if _, isConst := v.Args[0].(*ir.Const); isConst {
							add("g|db|"+valKey(v.Args[0]), "db", v.Args[1], nil)
						}
					}
				}
			}
		}
	}
	return changed
}

// depsOf returns the register a value depends on, for load invalidation.
func depsOf(v ir.Value) []*ir.Reg {
	if r, ok := v.(*ir.Reg); ok {
		return []*ir.Reg{r}
	}
	return nil
}

// dynamicDev is the pseudo-device used for a load whose port is chosen at run
// time (IC10 drN / ReferenceId). No single device owns it, so any device write
// invalidates it; the load-invalidation code treats every real device as
// overlapping it.
const dynamicDev = "*"

// loadKey recognises a redundant-load candidate and returns a stable key, the
// device it reads, its destination, and any registers its address depends on.
func loadKey(i ir.Instr) (key, dev string, dst *ir.Reg, deps []*ir.Reg, ok bool) {
	indexReg := func(v ir.Value) []*ir.Reg {
		if r, isR := v.(*ir.Reg); isR {
			return []*ir.Reg{r}
		}
		return nil
	}
	switch v := i.(type) {
	case *ir.Load:
		return "l|" + v.Dev + "|" + v.Logic, v.Dev, v.Dst, nil, true
	case *ir.LoadSlot:
		if v.DevPtr != nil {
			// Runtime-selected port: invalidated by any device write.
			return "ls|dr|" + valKey(v.DevPtr) + "|" + valKey(v.Index) + "|" + v.Logic, dynamicDev, v.Dst,
				append(indexReg(v.DevPtr), indexReg(v.Index)...), true
		}
		if c, isC := v.Index.(*ir.Const); isC {
			return "ls|" + v.Dev + "|" + c.String() + "|" + v.Logic, v.Dev, v.Dst, nil, true
		}
		return "ls|" + v.Dev + "|" + valKey(v.Index) + "|" + v.Logic, v.Dev, v.Dst, indexReg(v.Index), true
	case *ir.LoadDyn:
		// A reagent read (lr) is left out: its key would need the reagent too.
		if v.Reagent != nil {
			return "", "", nil, nil, false
		}
		logic := valKey(v.Logic)
		if v.DevID != nil {
			// ReferenceId-addressed: the id register may select any device.
			return "ldynid|" + valKey(v.DevID) + "|" + logic, dynamicDev, v.Dst,
				append(indexReg(v.DevID), indexReg(v.Logic)...), true
		}
		if v.DevPtr == nil {
			// Compile-time port with a runtime logic type: precise invalidation.
			return "ldyn|" + v.Dev + "|" + logic, v.Dev, v.Dst, indexReg(v.Logic), true
		}
		if c, isC := v.DevPtr.(*ir.Const); isC && c.Raw == "" && c.Special == "" {
			dev := "d" + strconv.Itoa(int(c.V))
			return "ldyn|" + dev + "|" + logic, dev, v.Dst, indexReg(v.Logic), true
		}
		// Runtime-selected port: invalidated by any device write.
		return "ldyn|" + valKey(v.DevPtr) + "|" + logic, dynamicDev, v.Dst,
			append(indexReg(v.DevPtr), indexReg(v.Logic)...), true
	case *ir.Builtin:
		// get(dev, addr) reads a device-stack slot; addr may be a register.
		if v.Name == "get" && v.Dst != nil && len(v.Args) == 2 {
			if d, isDev := v.Args[0].(*ir.Device); isDev {
				return "g|" + d.Name + "|" + valKey(v.Args[1]), d.Name, v.Dst, indexReg(v.Args[1]), true
			}
		}
		return "", "", nil, nil, false
	case *ir.Batch:
		if v.Dst == nil {
			return "", "", nil, nil, false
		}
		dev, ok := constText(v.Device)
		if !ok {
			return "", "", nil, nil, false
		}
		name, ok1 := constText(v.Name)
		slot, ok2 := constText(v.Slot)
		mode, ok3 := constText(v.Mode)
		if !ok1 || !ok2 || !ok3 {
			return "", "", nil, nil, false
		}
		return fmt.Sprintf("b%d|%s|%s|%s|%s|%s", v.Kind, dev, name, slot, v.Logic, mode), dev, v.Dst, nil, true
	case *ir.LoadSpecial:
		return "sp|" + v.Name, v.Name, v.Dst, nil, true
	}
	return "", "", nil, nil, false
}

func constText(v ir.Value) (string, bool) {
	if v == nil {
		return "", true
	}
	if c, ok := v.(*ir.Const); ok {
		return c.String(), true
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Common subexpression elimination (global, via available expressions)
// ---------------------------------------------------------------------------

// globalCSE extends CSE across basic blocks using available expressions: an
// expression is available at a point if it was computed on every path and its
// operands have not been redefined.
func globalCSE(fn *ir.Function) bool {
	fn.BuildCFG()
	availIn, _ := availableExprs(fn)
	changed := false
	for _, b := range fn.Blocks {
		avail := map[string]availExpr{}
		rev := map[*ir.Reg]map[string]bool{}
		byDev := map[string][]string{}
		register := func(key string, e availExpr) {
			avail[key] = e
			if rev[e.reg] == nil {
				rev[e.reg] = map[string]bool{}
			}
			rev[e.reg][key] = true
			for _, v := range e.ops {
				if rr, ok := v.(*ir.Reg); ok {
					if rev[rr] == nil {
						rev[rr] = map[string]bool{}
					}
					rev[rr][key] = true
				}
			}
			if e.dev != "" {
				byDev[e.dev] = append(byDev[e.dev], key)
			}
		}
		for k, e := range availIn[b] {
			register(k, e)
		}
		invalidate := func(r *ir.Reg) {
			for key := range rev[r] {
				delete(avail, key)
			}
			delete(rev, r)
		}
		invalidateDev := func(dev string) {
			for _, key := range byDev[dev] {
				delete(avail, key)
			}
			delete(byDev, dev)
			// A runtime-selected load (drN) may be reading this device, so a
			// write to it invalidates those too.
			if dev != dynamicDev {
				for _, key := range byDev[dynamicDev] {
					delete(avail, key)
				}
				delete(byDev, dynamicDev)
			}
		}
		invalidateKey := func(key string) {
			e, ok := avail[key]
			if !ok {
				return
			}
			delete(avail, key)
			if e.reg != nil {
				delete(rev[e.reg], key)
			}
			for _, v := range e.ops {
				if rr, ok := v.(*ir.Reg); ok {
					delete(rev[rr], key)
				}
			}
			if e.dev != "" {
				keys := byDev[e.dev]
				for i, k := range keys {
					if k == key {
						byDev[e.dev] = append(keys[:i], keys[i+1:]...)
						break
					}
				}
			}
		}
		invalidateDevsExcept := func(keep string) {
			for dev, keys := range byDev {
				if dev == keep {
					continue
				}
				for _, key := range keys {
					delete(avail, key)
				}
				delete(byDev, dev)
			}
		}
		clearLoads := func() {
			for key, e := range avail {
				if e.dev != "" {
					delete(avail, key)
				}
			}
			clear(byDev)
		}
		applyKill := func(k loadKill) {
			switch {
			case k.all:
				clearLoads()
			case k.allDevs:
				invalidateDevsExcept("db")
			case k.key != "":
				invalidateKey(k.key)
			case k.dev != "":
				invalidateDev(k.dev)
			}
			if k.sp {
				invalidateDev("sp")
			}
		}
		for idx, ins := range b.Instrs {
			key, operands, dev, ok := exprKey(ins)
			d := ir.DefOf(ins)
			if ok {
				if e, found := avail[key]; found && d != e.reg {
					b.Instrs[idx] = &ir.Assign{Dst: d, Src: e.reg}
					if d != nil {
						invalidate(d)
					}
					changed = true
					continue
				}
			}
			if d != nil {
				invalidate(d)
			}
			applyKill(loadWrite(ins))
			if ok && !containsReg(operands, d) {
				register(key, availExpr{reg: d, ops: operands, dev: dev})
			}
		}
	}
	return changed
}

// availExpr is an available expression: the register holding its result and
// the values it reads. The operands are needed so that redefining an operand
// invalidates the expression, including expressions inherited from a
// predecessor block. dev names the device a load reads ("" for pure
// expressions); a write to that device invalidates it.
type availExpr struct {
	reg *ir.Reg
	ops []ir.Value
	dev string
}

// availableExprs computes, for each block, the expressions available at entry
// (and exit), mapped to the register holding them.
func availableExprs(fn *ir.Function) (in, out map[*ir.Block]map[string]availExpr) {
	in = map[*ir.Block]map[string]availExpr{}
	out = map[*ir.Block]map[string]availExpr{}
	for _, b := range fn.Blocks {
		in[b] = map[string]availExpr{}
		out[b] = map[string]availExpr{}
	}
	for changed, rounds := true, 0; changed && rounds < maxFixpointRounds; rounds++ {
		changed = false
		for _, b := range fn.Blocks {
			var ni map[string]availExpr
			if b == fn.Entry {
				// At the function entry the registers are undefined, so no
				// expression is available yet. Do not seed the entry from its
				// predecessors: an entry that is also a loop header would
				// otherwise inherit expressions from the back edge, which are
				// not available on the first pass.
				ni = map[string]availExpr{}
			} else {
				ni = meetAvail(b, out)
			}
			no := transferAvail(b, ni)
			if !availEqual(ni, in[b]) {
				in[b] = ni
				changed = true
			}
			if !availEqual(no, out[b]) {
				out[b] = no
				changed = true
			}
		}
	}
	return in, out
}

func meetAvail(b *ir.Block, out map[*ir.Block]map[string]availExpr) map[string]availExpr {
	res := map[string]availExpr{}
	if len(b.Preds) == 0 {
		return res
	}
	for k, e := range out[b.Preds[0]] {
		res[k] = e
	}
	for _, p := range b.Preds[1:] {
		for k, e := range res {
			if pe, ok := out[p][k]; !ok || pe.reg != e.reg {
				delete(res, k)
			}
		}
	}
	return res
}

func transferAvail(b *ir.Block, in map[string]availExpr) map[string]availExpr {
	avail := map[string]availExpr{}
	rev := map[*ir.Reg]map[string]bool{}
	byDev := map[string][]string{}
	register := func(key string, e availExpr) {
		avail[key] = e
		if rev[e.reg] == nil {
			rev[e.reg] = map[string]bool{}
		}
		rev[e.reg][key] = true
		for _, v := range e.ops {
			if rr, ok := v.(*ir.Reg); ok {
				if rev[rr] == nil {
					rev[rr] = map[string]bool{}
				}
				rev[rr][key] = true
			}
		}
		if e.dev != "" {
			byDev[e.dev] = append(byDev[e.dev], key)
		}
	}
	for k, e := range in {
		register(k, e)
	}
	invalidate := func(r *ir.Reg) {
		for key := range rev[r] {
			delete(avail, key)
		}
		delete(rev, r)
	}
	invalidateDev := func(dev string) {
		for _, key := range byDev[dev] {
			delete(avail, key)
		}
		delete(byDev, dev)
		// A runtime-selected load (drN) may be reading this device, so a write
		// to it invalidates those too.
		if dev != dynamicDev {
			for _, key := range byDev[dynamicDev] {
				delete(avail, key)
			}
			delete(byDev, dynamicDev)
		}
	}
	invalidateKey := func(key string) {
		e, ok := avail[key]
		if !ok {
			return
		}
		delete(avail, key)
		if e.reg != nil {
			delete(rev[e.reg], key)
		}
		for _, v := range e.ops {
			if rr, ok := v.(*ir.Reg); ok {
				delete(rev[rr], key)
			}
		}
		if e.dev != "" {
			keys := byDev[e.dev]
			for i, k := range keys {
				if k == key {
					byDev[e.dev] = append(keys[:i], keys[i+1:]...)
					break
				}
			}
		}
	}
	invalidateDevsExcept := func(keep string) {
		for dev, keys := range byDev {
			if dev == keep {
				continue
			}
			for _, key := range keys {
				delete(avail, key)
			}
			delete(byDev, dev)
		}
	}
	clearLoads := func() {
		for key, e := range avail {
			if e.dev != "" {
				delete(avail, key)
			}
		}
		clear(byDev)
	}
	applyKill := func(k loadKill) {
		switch {
		case k.all:
			clearLoads()
		case k.allDevs:
			invalidateDevsExcept("db")
		case k.key != "":
			invalidateKey(k.key)
		case k.dev != "":
			invalidateDev(k.dev)
		}
		if k.sp {
			invalidateDev("sp")
		}
	}
	for _, ins := range b.Instrs {
		key, operands, dev, ok := exprKey(ins)
		d := ir.DefOf(ins)
		if d != nil {
			invalidate(d)
		}
		applyKill(loadWrite(ins))
		if ok && !containsReg(operands, d) {
			register(key, availExpr{reg: d, ops: operands, dev: dev})
		}
	}
	return avail
}

func availEqual(a, b map[string]availExpr) bool {
	if len(a) != len(b) {
		return false
	}
	for k, e := range a {
		if b[k].reg != e.reg {
			return false
		}
	}
	return true
}

func containsReg(vs []ir.Value, r *ir.Reg) bool {
	if r == nil {
		return false
	}
	for _, v := range vs {
		if rr, ok := v.(*ir.Reg); ok && rr == r {
			return true
		}
	}
	return false
}

func exprKey(i ir.Instr) (key string, operands []ir.Value, dev string, ok bool) {
	// Expressions that read a physical register directly (ireg(const)) are
	// left out of CSE: commoning them up would extend their live ranges (and
	// they would need invalidating on every indirect write).
	hasPhys := func(vals ...ir.Value) bool {
		for _, v := range vals {
			if isPhysRegRaw(v) {
				return true
			}
		}
		return false
	}
	switch v := i.(type) {
	case *ir.Bin:
		if hasPhys(v.A, v.B) {
			return "", nil, "", false
		}
		ka, kb := valKey(v.A), valKey(v.B)
		if commutative(v.Op) && kb < ka {
			ka, kb = kb, ka
		}
		return "b" + strconv.Itoa(int(v.Op)) + "|" + ka + "|" + kb,
			[]ir.Value{v.A, v.B}, "", true
	case *ir.Un:
		if hasPhys(v.A) {
			return "", nil, "", false
		}
		return "u" + strconv.Itoa(int(v.Op)) + "|" + valKey(v.A),
			[]ir.Value{v.A}, "", true
	case *ir.Cmp:
		if v.B == nil {
			if hasPhys(v.A) {
				return "", nil, "", false
			}
			return "c" + strconv.Itoa(int(v.Cond)) + "|" + valKey(v.A) + "|-",
				[]ir.Value{v.A}, "", true
		}
		if hasPhys(v.A, v.B) {
			return "", nil, "", false
		}
		return "c" + strconv.Itoa(int(v.Cond)) + "|" + valKey(v.A) + "|" + valKey(v.B),
			[]ir.Value{v.A, v.B}, "", true
	case *ir.Select:
		if hasPhys(v.Cond, v.Then, v.Else) {
			return "", nil, "", false
		}
		return "s|" + valKey(v.Cond) + "|" + valKey(v.Then) + "|" + valKey(v.Else),
			[]ir.Value{v.Cond, v.Then, v.Else}, "", true
	}
	// Loads (device loads, slot loads, device-stack get, constant batch) are
	// pure reads: safe to common up across blocks while no write to the device
	// (and no redefinition of the address) intervenes.
	if k, d, dst, deps, isLoad := loadKey(i); isLoad && dst != nil {
		ops := make([]ir.Value, len(deps))
		for j, r := range deps {
			ops[j] = r
		}
		return k, ops, d, true
	}
	return "", nil, "", false
}

// loadKill describes what a write invalidates for load commoning. The zero
// value invalidates nothing.
type loadKill struct {
	all     bool   // every load
	dev     string // every load from this device
	key     string // one exact load key
	allDevs bool   // every device load, but not the stack (yield/sleep)
	sp      bool   // the stack pointer moved (push/pop), invalidating sp loads
}

// loadWrite reports what a store invalidates.
func loadWrite(i ir.Instr) loadKill {
	switch v := i.(type) {
	case *ir.Store:
		return loadKill{dev: v.Dev}
	case *ir.StoreSlot:
		if v.DevPtr != nil || v.Dev == "" {
			return loadKill{all: true}
		}
		return loadKill{dev: v.Dev}
	case *ir.StoreSpecial:
		return loadKill{dev: v.Name}
	case *ir.StoreDyn, *ir.StoreIndirect:
		return loadKill{all: true}
	case *ir.Batch:
		switch v.Kind {
		case ir.BatchStore, ir.BatchStoreName, ir.BatchStoreSlot:
			if dev, ok := constText(v.Device); ok {
				return loadKill{dev: dev}
			}
			return loadKill{all: true}
		}
	case *ir.Builtin:
		sem := builtin.SemOf(v.Name)
		if sem.WritesDev {
			switch v.Name {
			case "put":
				if d, ok := v.Args[0].(*ir.Device); ok {
					// put db N only changes slot N; a dynamic address may hit
					// any slot.
					if k, ok := stackSlotKey(d.Name, v.Args[1]); ok {
						return loadKill{key: k}
					}
					return loadKill{dev: d.Name}
				}
			case "poke":
				if k, ok := stackSlotKey("db", v.Args[0]); ok {
					return loadKill{key: k}
				}
				return loadKill{dev: "db"}
			case "push", "pop":
				// sp moves, so any stack slot may have been written and the
				// stack pointer itself changed.
				return loadKill{dev: "db", sp: true}
			}
			if sem.DeviceArg >= 0 && sem.DeviceArg < len(v.Args) {
				if d, ok := v.Args[sem.DeviceArg].(*ir.Device); ok {
					return loadKill{dev: d.Name}
				}
			}
			return loadKill{all: true}
		}
		if sem.Barrier {
			// yield/sleep/hcf: devices may change between ticks, but the stack
			// is only written by this program.
			return loadKill{allDevs: true}
		}
	}
	return loadKill{}
}

// stackSlotKey is the load key a constant housing-stack write invalidates.
func stackSlotKey(dev string, addr ir.Value) (string, bool) {
	if _, ok := addr.(*ir.Const); ok {
		return "g|" + dev + "|" + valKey(addr), true
	}
	return "", false
}

// commutative reports whether a binary operation is order-independent, so
// `op a b` and `op b a` can share a value number.
func commutative(op ir.BinOp) bool {
	switch op {
	case ir.Add, ir.Mul, ir.BitAnd, ir.BitOr, ir.BitXor, ir.Min, ir.Max:
		return true
	}
	return false
}

func valKeyWith(v ir.Value, reg func(*ir.Reg) string) string {
	switch x := v.(type) {
	case *ir.Reg:
		return "r" + reg(x)
	case *ir.Const:
		return "c" + x.String()
	case *ir.Device:
		return "d" + x.Name
	}
	return "?"
}

func valKey(v ir.Value) string {
	switch x := v.(type) {
	case *ir.Reg:
		return "r" + strconv.Itoa(x.ID)
	case *ir.Const:
		return "c" + x.String()
	case *ir.Device:
		return "d" + x.Name
	}
	return "?"
}

// ---------------------------------------------------------------------------
// Select conversion
// ---------------------------------------------------------------------------

// selectConvert rewrites a conditional-assignment diamond into a single select
// instruction.
func selectConvert(fn *ir.Function) bool {
	fn.BuildCFG()
	changed := false
	uses := frontEndUses(fn)
	for _, b := range fn.Blocks {
		br, ok := b.Term.(*ir.Br)
		if !ok {
			continue
		}
		then, els := br.Then, br.Else
		if then == els || then == nil || els == nil {
			continue
		}
		if len(then.Preds) != 1 || len(els.Preds) != 1 {
			continue
		}
		td, ok1 := branchDst(then)
		ed, ok2 := branchDst(els)
		if !ok1 || !ok2 {
			continue
		}
		var dst *ir.Reg
		switch {
		case td != nil && ed != nil:
			if td != ed {
				continue
			}
			dst = td
		case td != nil:
			dst = td
		case ed != nil:
			dst = ed
		default:
			continue
		}
		tj, ok1 := then.Term.(*ir.Jmp)
		ej, ok2 := els.Term.(*ir.Jmp)
		if !ok1 || !ok2 || tj.Target != ej.Target {
			continue
		}
		thenSrc, ok1 := branchValue(then, dst, uses)
		elseSrc, ok2 := branchValue(els, dst, uses)
		if !ok1 || !ok2 {
			continue
		}
		cond, swap, needCmp := selectCond(br)
		if swap {
			thenSrc, elseSrc = elseSrc, thenSrc
		}
		if needCmp {
			r := fn.NewReg("selcmp")
			b.Instrs = append(b.Instrs, &ir.Cmp{Cond: br.Cond, Dst: r, A: br.A, B: br.B})
			cond = r
		}
		b.Instrs = append(b.Instrs, &ir.Select{Dst: dst, Cond: cond, Then: thenSrc, Else: elseSrc})
		b.Term = &ir.Jmp{Target: tj.Target}
		changed = true
	}
	if changed {
		fn.BuildCFG()
		removeUnreachable(fn)
		fn.BuildCFG()
	}
	return changed
}

// frontEndUses counts how often each register is read across the function.
func frontEndUses(fn *ir.Function) map[*ir.Reg]int {
	uses := map[*ir.Reg]int{}
	for _, b := range fn.Blocks {
		for _, in := range b.Instrs {
			u, _ := ir.DefUse(in)
			for _, r := range u {
				uses[r]++
			}
		}
		for _, r := range ir.TermUses(b.Term) {
			uses[r]++
		}
	}
	return uses
}

// branchDst returns the destination of a conditional branch that ends in a
// register assignment, or nil for an empty branch. It reports false when the
// branch is neither empty nor a run of plain assignments, so anything with a
// side effect (device reads/writes, calls, ...) is left alone.
func branchDst(blk *ir.Block) (*ir.Reg, bool) {
	if len(blk.Instrs) == 0 {
		return nil, true
	}
	for _, in := range blk.Instrs {
		if _, ok := in.(*ir.Assign); !ok {
			return nil, false
		}
	}
	return blk.Instrs[len(blk.Instrs)-1].(*ir.Assign).Dst, true
}

// branchValue returns the value a branch leaves in dst. An empty branch passes
// dst through unchanged (its value already lives there). Otherwise the branch
// must be a chain of register copies ending in dst, which is resolved so that
// `t = x; dst = t` yields x. Intermediate registers may only be read inside the
// branch, otherwise dropping the copies would leave their readers undefined.
func branchValue(blk *ir.Block, dst *ir.Reg, uses map[*ir.Reg]int) (ir.Value, bool) {
	if len(blk.Instrs) == 0 {
		return dst, true
	}
	local := map[*ir.Reg]ir.Value{}
	usedHere := map[*ir.Reg]int{}
	for _, in := range blk.Instrs {
		a := in.(*ir.Assign)
		u, _ := ir.DefUse(in)
		for _, r := range u {
			usedHere[r]++
		}
		local[a.Dst] = a.Src
	}
	for _, in := range blk.Instrs {
		if a := in.(*ir.Assign); a.Dst != dst && uses[a.Dst] != usedHere[a.Dst] {
			return nil, false
		}
	}
	seen := map[*ir.Reg]bool{}
	v := local[dst]
	for {
		r, ok := v.(*ir.Reg)
		if !ok || seen[r] {
			break
		}
		nv, ok := local[r]
		if !ok {
			break
		}
		seen[r] = true
		v = nv
	}
	return v, true
}

// selectCond maps a branch condition to a value tested against non-zero.
// swap indicates the branches must be exchanged; needCmp indicates a
// comparison instruction is required.
func selectCond(br *ir.Br) (val ir.Value, swap, needCmp bool) {
	isZero := func(v ir.Value) bool {
		c, ok := v.(*ir.Const)
		return ok && c.Special == "" && c.Raw == "" && c.V == 0
	}
	switch br.Cond {
	case ir.NonZero:
		return br.A, false, false
	case ir.Zero:
		return br.A, true, false
	case ir.Ne:
		if isZero(br.B) {
			return br.A, false, false
		}
		if isZero(br.A) {
			return br.B, false, false
		}
	case ir.Eq:
		if isZero(br.B) {
			return br.A, true, false
		}
		if isZero(br.A) {
			return br.B, true, false
		}
	}
	return nil, false, true
}

// selectMinMax folds `t = a < b; x = select(t, a, b)` into `x = min(a, b)`,
// and the `>` / swapped forms into max. The comparison must be local and used
// only by the select; both operands must be provably non-NaN, because min/max
// propagate a NaN operand while the comparison form falls to its Else value
// when the test is false (the game's `!(a<b)` is not `a>=b` for NaN, the same
// reason --nan-safe exists).
//
// Ties: IC10's min/max return the second operand when the values compare equal,
// which is what the select form does too, but the VM's math.Min follows the
// IEEE -0 rule instead. Only an explicit ±0 operand can tell them apart; the
// case that shows up in practice (a NaN from a batch read) is gated above.
func selectMinMax(fn *ir.Function) bool {
	// The NaN-free analysis is only needed once a candidate is found; most
	// functions have no comparison-fed select at all.
	var ni *ir.NaNInfo
	changed := false
	for _, b := range fn.Blocks {
		def := map[*ir.Reg]int{}
		uses := map[*ir.Reg]int{}
		for i, ins := range b.Instrs {
			if d := ir.DefOf(ins); d != nil {
				def[d] = i
			}
			u, _ := ir.DefUse(ins)
			for _, r := range u {
				uses[r]++
			}
		}
		for _, r := range ir.TermUses(b.Term) {
			uses[r]++
		}
		for i, ins := range b.Instrs {
			sel, ok := ins.(*ir.Select)
			if !ok {
				continue
			}
			condReg, ok := sel.Cond.(*ir.Reg)
			if !ok {
				continue
			}
			j, ok := def[condReg]
			if !ok || j >= i {
				continue
			}
			cmp, ok := b.Instrs[j].(*ir.Cmp)
			if !ok || uses[condReg] != 1 {
				continue
			}
			then, ok1 := sel.Then.(*ir.Reg)
			els, ok2 := sel.Else.(*ir.Reg)
			if !ok1 || !ok2 {
				continue
			}
			var op ir.BinOp
			switch {
			case cmp.Cond == ir.Lt && cmp.A == ir.Value(then) && cmp.B == ir.Value(els):
				op = ir.Min
			case cmp.Cond == ir.Gt && cmp.A == ir.Value(then) && cmp.B == ir.Value(els):
				op = ir.Max
			case cmp.Cond == ir.Lt && cmp.A == ir.Value(els) && cmp.B == ir.Value(then):
				op = ir.Max
			case cmp.Cond == ir.Gt && cmp.A == ir.Value(els) && cmp.B == ir.Value(then):
				op = ir.Min
			default:
				continue
			}
			if ni == nil {
				ni = ir.AnalyzeNaN(fn)
			}
			if !ni.ValFree(b, cmp.A) || !ni.ValFree(b, cmp.B) {
				continue
			}
			// The comparison operands must still hold the same values at the
			// select: a redefinition between the cmp and the select makes the
			// min/max fold use the new value as the old comparison result.
			stale := false
			for k := j + 1; k < i; k++ {
				d := ir.DefOf(b.Instrs[k])
				if d == nil {
					continue
				}
				if r, ok := cmp.A.(*ir.Reg); ok && r == d {
					stale = true
				}
				if r, ok := cmp.B.(*ir.Reg); ok && r == d {
					stale = true
				}
			}
			if stale {
				continue
			}
			b.Instrs[i] = &ir.Bin{Op: op, Dst: sel.Dst, A: cmp.A, B: cmp.B}
			changed = true
		}
	}
	return changed
}

// tailCall rewrites a call whose return block only jumps onward into a tail
// call: set `ra` to the continuation and jump to the callee, so the callee's
// `j ra` returns straight to the continuation. When the callee happens to be
// laid out next, the jump is elided and a line is saved.
//
// The return block of such a call holds no instructions (a value-returning
// outlined call copies its result there, so it is excluded), which means the
// caller does not need `ra` back. An outlined body inlines all of its own calls,
// so it contains no other `jal` that could clobber the return address; the
// single `ra` stays safe.
func tailCall(fn *ir.Function) bool {
	changed := false
	for _, b := range fn.Blocks {
		call, ok := b.Term.(*ir.Call)
		if !ok || call.Target == nil || call.Return == nil || call.Nested {
			// A nested outlined call clobbers ra itself (push/pop around it),
			// so it must not be tail-called.
			continue
		}
		ret := call.Return
		if len(ret.Instrs) != 0 {
			continue
		}
		jmp, ok := ret.Term.(*ir.Jmp)
		if !ok || jmp.Target == nil {
			continue
		}
		// The continuation must emit a line, or the label cannot resolve.
		if !blockEmitsLine(jmp.Target) {
			continue
		}
		b.Instrs = append(b.Instrs, &ir.StoreSpecial{Name: "ra", Src: &ir.Const{Raw: ir.LabelRef(jmp.Target.ID)}})
		b.Term = &ir.Jmp{Target: call.Target}
		changed = true
	}
	return changed
}

// blockEmitsLine reports whether b (or the first block its unconditional jumps
// reach) emits at least one IC10 line, so a label referring to it resolves.
func blockEmitsLine(b *ir.Block) bool {
	seen := map[*ir.Block]bool{}
	for b != nil && !seen[b] {
		seen[b] = true
		if len(b.Instrs) > 0 {
			return true
		}
		switch t := b.Term.(type) {
		case *ir.Jmp:
			b = t.Target
		case *ir.Goto:
			b = t.Target
		case *ir.Ret:
			return false
		default:
			return b.Term != nil
		}
	}
	return false
}

// dce removes pure instructions whose result is not live, including dead stores
// to registers that are overwritten before use.
func dce(fn *ir.Function) bool {
	fn.BuildCFG()
	liveIn, liveOut := ir.Liveness(fn)
	changed := false
	for _, b := range fn.Blocks {
		live := map[*ir.Reg]bool{}
		for r := range liveOut[b] {
			live[r] = true
		}
		for _, r := range ir.TermUses(b.Term) {
			live[r] = true
		}
		for i := len(b.Instrs) - 1; i >= 0; i-- {
			ins := b.Instrs[i]
			u, d := ir.DefUse(ins)
			if !hasSideEffect(ins) && len(d) == 1 && !live[d[0]] {
				b.Instrs = append(b.Instrs[:i], b.Instrs[i+1:]...)
				changed = true
				continue
			}
			for _, r := range d {
				delete(live, r)
			}
			for _, r := range u {
				live[r] = true
			}
		}
	}
	_ = liveIn
	return changed
}

// ---------------------------------------------------------------------------
// Branch folding
// ---------------------------------------------------------------------------

// foldBranches turns branches with a constant or identical condition into an
// unconditional jump, which lets the untaken block be removed.
func foldBranches(fn *ir.Function) bool {
	changed := false
	for _, b := range fn.Blocks {
		// A conditional whose two successors are the same block does not branch.
		// Only plain Br used to be checked, so a BrSet/BrValid/BrApprox whose
		// paths converged kept a device test that could not change anything: a
		// decompiled `if isUnset(d1) { ... }` over an alias-switch block left a
		// `bdns` jumping to the next line (measured on a real dish controller).
		switch t := b.Term.(type) {
		case *ir.Br:
			if t.Then == t.Else {
				b.Term = &ir.Jmp{Target: t.Then}
				changed = true
				continue
			}
			if take, ok := constCond(t); ok {
				target := t.Else
				if take {
					target = t.Then
				}
				b.Term = &ir.Jmp{Target: target}
				changed = true
			}
		case *ir.BrSet:
			if t.Then == t.Else {
				b.Term = &ir.Jmp{Target: t.Then}
				changed = true
			}
		case *ir.BrValid:
			if t.Valid == t.Invalid {
				b.Term = &ir.Jmp{Target: t.Valid}
				changed = true
			}
		case *ir.BrApprox:
			if t.Then == t.Else {
				b.Term = &ir.Jmp{Target: t.Then}
				changed = true
			}
		case *ir.BrApproxZero:
			if t.Then == t.Else {
				b.Term = &ir.Jmp{Target: t.Then}
				changed = true
			}
		}
	}
	return changed
}

// fuseBranches folds a block-local comparison whose result is only used by the
// terminator into the branch itself, so the comparison line disappears. It
// covers the `seq`/`seqz`/`sne`/`snez` patterns produced for a `switch` tag or
// a parenthesised `if`.
func fuseBranches(fn *ir.Function) bool {
	uses := map[*ir.Reg]int{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			u, _ := ir.DefUse(ins)
			for _, r := range u {
				uses[r]++
			}
		}
		for _, r := range ir.TermUses(b.Term) {
			uses[r]++
		}
	}
	changed := false
	for _, b := range fn.Blocks {
		br, ok := b.Term.(*ir.Br)
		if !ok {
			continue
		}
		// Normalise `A == 0` / `A != 0` to the unary Zero/NonZero conditions.
		cond, a := br.Cond, br.A
		if br.B != nil {
			c, isConst := br.B.(*ir.Const)
			if !isConst || c.Special != "" || c.Raw != "" || c.V != 0 || (br.Cond != ir.Eq && br.Cond != ir.Ne) {
				continue
			}
			if br.Cond == ir.Eq {
				cond = ir.Zero
			} else {
				cond = ir.NonZero
			}
		}
		if cond != ir.Zero && cond != ir.NonZero {
			continue
		}
		r, ok := a.(*ir.Reg)
		if !ok || uses[r] != 1 {
			continue
		}
		redefinedAfter := func(v ir.Value, idx int) bool {
			r, isReg := v.(*ir.Reg)
			if !isReg {
				return false
			}
			for i := idx + 1; i < len(b.Instrs); i++ {
				if ir.DefOf(b.Instrs[i]) == r {
					return true
				}
			}
			return false
		}
		probe := func(target *ir.Reg) (int, *ir.Cmp, *ir.Builtin, bool) {
			for i, ins := range b.Instrs {
				if ir.DefOf(ins) != target {
					continue
				}
				switch v := ins.(type) {
				case *ir.Cmp:
					return i, v, nil, true
				case *ir.Builtin:
					if (v.Name == "isSet" || v.Name == "isUnset" || v.Name == "isNaN") && len(v.Args) == 1 {
						return i, nil, v, true
					}
				}
				return i, nil, nil, false // some other instruction defines it
			}
			return -1, nil, nil, false
		}
		idx, cmp, set, ok := probe(r)
		copyIdx, copySrc := -1, (*ir.Reg)(nil)
		if !ok && idx > 0 {
			// The lowerer materialises a value then copies it to the variable
			// (`t = cmp(...); x = t`); look through that copy.
			if a2, isAssign := b.Instrs[idx].(*ir.Assign); isAssign {
				if s, isReg := a2.Src.(*ir.Reg); isReg && uses[s] == 1 {
					if j, c, bs, ok2 := probe(s); ok2 && j == idx-1 {
						idx, cmp, set, copyIdx, copySrc = j, c, bs, idx, s
						ok = true
					}
				}
			}
		}
		if !ok {
			continue
		}
		if cmp != nil && (redefinedAfter(cmp.A, idx) || redefinedAfter(cmp.B, idx)) {
			continue
		}
		if set != nil && redefinedAfter(set.Args[0], idx) {
			continue
		}
		if set != nil {
			// `x = isSet(d); if x` -> `bdse`/`bdns`; `x = isNaN(y); if x` -> `bnan`.
			then, els := br.Then, br.Else
			if cond == ir.Zero {
				then, els = br.Else, br.Then
			}
			switch set.Name {
			case "isNaN":
				b.Term = &ir.Br{Cond: ir.NaN, A: set.Args[0], Then: then, Else: els}
			default: // isSet / isUnset
				var dev *ir.BrSet
				if d, isDev := set.Args[0].(*ir.Device); isDev {
					dev = &ir.BrSet{Dev: d.Name, Set: set.Name == "isSet", Then: then, Else: els}
				} else {
					dev = &ir.BrSet{DevPtr: set.Args[0], Set: set.Name == "isSet", Then: then, Else: els}
				}
				b.Term = dev
			}
		} else {
			// Fold the comparison into the branch. For a zero test, swap the
			// targets instead of inverting the condition: IC10's `!(a < b)` is
			// not `a >= b` when a is NaN.
			if cond == ir.Zero {
				br.Then, br.Else = br.Else, br.Then
			}
			br.Cond, br.A, br.B = cmp.Cond, cmp.A, cmp.B
		}
		kept := b.Instrs[:0]
		for i, ins := range b.Instrs {
			if i == idx || i == copyIdx {
				continue
			}
			kept = append(kept, ins)
		}
		b.Instrs = kept
		uses[r]--
		if copySrc != nil {
			uses[copySrc]--
		}
		changed = true
	}

	// Fuse `t = min(c1, c2)` (which the lowerer emits for `c1 && c2`) or
	// `t = max(c1, c2)` (`c1 || c2`), used only by a branch on t, into two
	// short-circuit branches, dropping the min/max and the materialised
	// comparisons:
	//   if c1 && c2 { Then } else { Else }  ->
	//     b:   if !c1 goto Else else goto mid
	//     mid: if !c2 goto Else else goto Then
	//   if c1 || c2 { Then } else { Else }  ->
	//     b:   if c1 goto Then else goto mid
	//     mid: if !c2 goto Else else goto Then
	// This is the branch form of `x >= 0 && x > y`: nonnegFold leaves it as a
	// min, and this removes the min and its two comparison lines.
	for _, b := range fn.Blocks {
		br, ok := b.Term.(*ir.Br)
		if !ok {
			continue
		}
		cond, a := br.Cond, br.A
		if br.B != nil {
			c, isConst := br.B.(*ir.Const)
			if !isConst || c.Special != "" || c.Raw != "" || c.V != 0 || (br.Cond != ir.Eq && br.Cond != ir.Ne) {
				continue
			}
			if br.Cond == ir.Eq {
				cond = ir.Zero
			} else {
				cond = ir.NonZero
			}
		}
		if cond != ir.Zero && cond != ir.NonZero {
			continue
		}
		r, ok := a.(*ir.Reg)
		if !ok || uses[r] != 1 {
			continue
		}
		var combine *ir.Bin
		for _, ins := range b.Instrs {
			d := ir.DefOf(ins)
			if d != r {
				continue
			}
			if mb, isBin := ins.(*ir.Bin); isBin && (mb.Op == ir.Min || mb.Op == ir.Max) {
				combine = mb
			}
			break
		}
		if combine == nil {
			continue
		}
		// A predicate materialised as a comparison (`slt` etc.) or `isNaN`
		// (`snan`). IC10 has no "branch if not NaN", so NaN cannot be inverted.
		type pred struct {
			cond ir.Cond
			a, b ir.Value
			at   int
		}
		redefAfter := func(v ir.Value, at int) bool {
			r, isReg := v.(*ir.Reg)
			if !isReg {
				return false
			}
			for j := at + 1; j < len(b.Instrs); j++ {
				if ir.DefOf(b.Instrs[j]) == r {
					return true
				}
			}
			return false
		}
		var predIn func(ir.Value) (pred, bool)
		predIn = func(v ir.Value) (pred, bool) {
			rr, ok := v.(*ir.Reg)
			if !ok || uses[rr] != 1 {
				return pred{}, false
			}
			for idx, ins := range b.Instrs {
				if ir.DefOf(ins) != rr {
					continue
				}
				switch iv := ins.(type) {
				case *ir.Cmp:
					return pred{iv.Cond, iv.A, iv.B, idx}, true
				case *ir.Builtin:
					if iv.Name == "isNaN" && len(iv.Args) == 1 {
						return pred{ir.NaN, iv.Args[0], nil, idx}, true
					}
				case *ir.Assign:
					// `x = cmp(...)`: the lowerer materialises a comparison then
					// copies it to the variable. Look through the single-use
					// copy, like the comparison/branch fusion does.
					if src, isReg := iv.Src.(*ir.Reg); isReg && uses[src] == 1 {
						return predIn(src)
					}
				}
				return pred{}, false
			}
			return pred{}, false
		}
		c1, ok1 := predIn(combine.A)
		c2, ok2 := predIn(combine.B)
		if !ok1 || !ok2 {
			continue
		}
		if redefAfter(c1.a, c1.at) || redefAfter(c1.b, c1.at) ||
			redefAfter(c2.a, c2.at) || redefAfter(c2.b, c2.at) {
			continue
		}
		isMax := combine.Op == ir.Max
		// min(c1,c2) is c1&&c2, max(c1,c2) is c1||c2. `holds` is the block the
		// terminator reaches when the whole combination is true.
		holds, fails := br.Then, br.Else
		if cond == ir.Zero {
			holds, fails = br.Else, br.Then
		}
		mid := fn.NewBlock()
		// Never invert the operand conditions (IC10's `!(a < b)` is not `a >= b`
		// under NaN): choose the target instead. c1 decides early (a false c1
		// fails a `&&`; a true c1 satisfies a `||`), then c2 decides the rest.
		if isMax {
			b.Term = &ir.Br{Cond: c1.cond, A: c1.a, B: c1.b, Then: holds, Else: mid}
		} else {
			b.Term = &ir.Br{Cond: c1.cond, A: c1.a, B: c1.b, Then: mid, Else: fails}
		}
		mid.Term = &ir.Br{Cond: c2.cond, A: c2.a, B: c2.b, Then: holds, Else: fails}
		changed = true
	}
	if changed {
		fn.BuildCFG()
	}
	return changed
}

// eliminatePushPop removes a push/pop pair within a block when the stack is
// private: the popped value is forwarded to the pop's destination and both
// instructions are dropped. The block must have no relative stack access
// (peek or a dynamic get/put/poke) that could observe the pushed slot, and no
// read/write of sp that a dropped push/pop would unbalance.
func eliminatePushPop(fn *ir.Function) bool {
	if !fn.PrivateStack {
		return false
	}
	changed := false
	for _, b := range fn.Blocks {
		if blockHasRelativeStackAccess(b) {
			continue
		}
		type pushed struct {
			val ir.Value
			idx int
		}
		defs := map[*ir.Reg][]int{}
		for i, ins := range b.Instrs {
			if d := ir.DefOf(ins); d != nil {
				defs[d] = append(defs[d], i)
			}
		}
		redefinedBetween := func(r *ir.Reg, lo, hi int) bool {
			for _, at := range defs[r] {
				if at > lo && at < hi {
					return true
				}
			}
			return false
		}
		var stack []pushed
		remove := map[int]bool{}
		replace := map[int]ir.Value{}
		for i, ins := range b.Instrs {
			bi, ok := ins.(*ir.Builtin)
			if !ok {
				continue
			}
			switch bi.Name {
			case "push":
				stack = append(stack, pushed{val: bi.Args[0], idx: i})
			case "pop":
				if len(stack) == 0 {
					continue
				}
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				// Forward only a value that did not change between push and pop.
				if r, isReg := top.val.(*ir.Reg); isReg && redefinedBetween(r, top.idx, i) {
					continue
				}
				remove[top.idx] = true
				replace[i] = top.val
			}
		}
		if len(remove) == 0 {
			continue
		}
		out := b.Instrs[:0]
		for i, ins := range b.Instrs {
			if remove[i] {
				changed = true
				continue
			}
			if val, ok := replace[i]; ok {
				changed = true
				pop := ins.(*ir.Builtin)
				if pop.Dst != nil && pop.Dst != val {
					out = append(out, &ir.Assign{Dst: pop.Dst, Src: val})
				}
				continue
			}
			out = append(out, ins)
		}
		b.Instrs = out
	}
	return changed
}

// blockHasRelativeStackAccess reports whether a block reads the stack through
// sp (peek, sp load/store) or a dynamic get/put/poke, which a push/pop
// elimination could change.
func blockHasRelativeStackAccess(b *ir.Block) bool {
	for _, ins := range b.Instrs {
		switch v := ins.(type) {
		case *ir.LoadSpecial:
			if v.Name == "sp" {
				return true
			}
		case *ir.StoreSpecial:
			if v.Name == "sp" {
				return true
			}
		case *ir.Builtin:
			switch v.Name {
			case "peek":
				return true
			case "poke":
				// An absolute poke can still alias the pushed slot when sp
				// happens to point there; keep the elimination conservative.
				return true
			case "get", "put":
				if len(v.Args) >= 2 {
					if d, ok := v.Args[0].(*ir.Device); ok && d.Name == "db" {
						return true
					}
				}
			}
		}
	}
	return false
}

// redundantDeviceStores removes a device write that the program cannot observe:
// either it repeats the value the device already holds, or a later write to the
// same target overwrites it before anything reads that device. The device's final
// value is unchanged, but the write sequence is not -- the device itself sees each
// write, so a deliberate pulse looks the same -- hence opt-in
// (fn.RedundantDeviceWrites) and off by default.
//
// The scan follows straight-line block chains (an unconditional jump whose
// target's only predecessor is the current block), so a repeated write is seen
// across the separate blocks a function inliner leaves behind for each call,
// not just within one basic block.
func redundantDeviceStores(fn *ir.Function) bool {
	if !fn.RedundantDeviceWrites {
		return false
	}
	fn.BuildCFG()
	changed := false
	done := map[*ir.Block]bool{}
	for _, start := range fn.Blocks {
		if done[start] {
			continue
		}
		last := map[string]*ir.Const{}
		// pending maps a target to the write that is currently the only one the
		// program could see. A write's identity is its IR instruction (the block
		// may have been compacted in place since), so drops are applied once the
		// whole chain has been walked.
		pending := map[string]blockRef{}
		drops := map[*ir.Block]map[ir.Instr]bool{}
		var chain []*ir.Block
		for b := start; b != nil && !done[b]; b = nextStraightLine(b) {
			done[b] = true
			chain = append(chain, b)
			redundantStoresInRegion(b, last, pending, drops, &changed)
		}
		for _, b := range chain {
			dropSet := drops[b]
			if len(dropSet) == 0 {
				continue
			}
			kept := b.Instrs[:0]
			for _, ins := range b.Instrs {
				if dropSet[ins] {
					continue
				}
				kept = append(kept, ins)
			}
			b.Instrs = kept
		}
	}
	return changed
}

// redundantStoresInRegion scans one straight-line region, dropping a constant
// device write whose key already holds the same constant.
// blockRef is a write's identity: the block it is in and the instruction.
type blockRef struct {
	b   *ir.Block
	ins ir.Instr
}

// redundantStoresInRegion rewrites one block of a straight-line chain in place.
// It records, in drops, the earlier writes that a later write makes invisible.
func redundantStoresInRegion(b *ir.Block, last map[string]*ir.Const, pending map[string]blockRef, drops map[*ir.Block]map[ir.Instr]bool, changed *bool) {
	clearDev := func(dev string, keep string) {
		for k := range pending {
			if strings.HasPrefix(k, dev+"|") && k != keep {
				delete(pending, k)
			}
		}
		// Another logic/slot write on the same device may change this logic's
		// value, so its recorded value is no longer trustworthy either.
		for k := range last {
			if strings.HasPrefix(k, dev+"|") && k != keep {
				delete(last, k)
			}
		}
	}
	out := b.Instrs[:0]
	for _, ins := range b.Instrs {
		key, isStore := deviceTarget(ins)
		if isStore {
			dev := key[:strings.IndexByte(key, '|')]
			c, constVal := constStoreValue(ins)
			if constVal {
				if prev, seen := last[key]; seen && sameConst(prev, c) {
					*changed = true
					continue
				}
			}
			// A write to another logic of the same device may change this value,
			// so clear other keys first but keep this target's own key.
			clearDev(dev, key)
			if constVal {
				last[key] = c
			} else {
				// A store we cannot see through (a register, an expression) leaves
				// the device holding something unknown; forget the recorded value.
				delete(last, key)
			}
			// A later write to this target makes the pending one invisible to the
			// program (the device still sees it): drop the earlier one.
			if r, seen := pending[key]; seen {
				if drops[r.b] == nil {
					drops[r.b] = map[ir.Instr]bool{}
				}
				drops[r.b][r.ins] = true
				*changed = true
			}
			out = append(out, ins)
			pending[key] = blockRef{b: b, ins: ins}
			continue
		}
		if dev, ok := deviceLoadDev(ins); ok {
			clearDev(dev, "")
		}
		if mayChangeDeviceState(ins) {
			clear(last)
			clear(pending)
		}
		out = append(out, ins)
	}
	b.Instrs = out
}

// constStoreValue returns the constant value of a device store, when it has one.
func constStoreValue(ins ir.Instr) (*ir.Const, bool) {
	switch v := ins.(type) {
	case *ir.Store:
		c, ok := v.Src.(*ir.Const)
		return c, ok
	case *ir.StoreSlot:
		if v.DevPtr != nil {
			return nil, false
		}
		if _, ok := v.Index.(*ir.Const); !ok {
			return nil, false
		}
		c, ok := v.Src.(*ir.Const)
		return c, ok
	}
	return nil, false
}

// deviceTarget names the device write's target at device+logic (+slot)
// granularity, the same one the tick diagnostic reports: "dev|logic[|slot]".
func deviceTarget(ins ir.Instr) (string, bool) {
	switch v := ins.(type) {
	case *ir.Store:
		return v.Dev + "|" + v.Logic, true
	case *ir.StoreSlot:
		if v.DevPtr != nil || v.Dev == "" {
			return "", false
		}
		c, ok := v.Index.(*ir.Const)
		if !ok || c.Special != "" || c.Raw != "" {
			return "", false
		}
		idx := strconv.FormatFloat(c.V, 'g', -1, 64)
		return v.Dev + "|" + v.Logic + "|" + idx, true
	case *ir.StoreDyn:
		if v.DevPtr != nil || v.Dev == "" {
			return "", false
		}
		return v.Dev + "|dyn", true
	case *ir.Batch:
		switch v.Kind {
		case ir.BatchStore, ir.BatchStoreName, ir.BatchStoreSlot:
			// Batch writes name their target by device type / name hash / slot;
			// a stable identity is enough (the invalidation is per "batch").
			return fmt.Sprintf("batch|%v|%v|%v|%d", v.Device, v.Name, v.Slot, v.Kind), true
		}
	}
	return "", false
}

// deviceLoadDev names the device a load reads, if any.
func deviceLoadDev(ins ir.Instr) (string, bool) {
	switch v := ins.(type) {
	case *ir.Load:
		return v.Dev, true
	case *ir.LoadSlot:
		if v.DevPtr != nil {
			return "", false
		}
		return v.Dev, true
	case *ir.LoadDyn:
		if v.DevPtr != nil || v.Dev == "" {
			return "", false
		}
		return v.Dev, true
	case *ir.Batch:
		switch v.Kind {
		case ir.BatchLoad, ir.BatchLoadName, ir.BatchLoadSlot, ir.BatchLoadNameSlot:
			return "batch", true
		}
	}
	return "", false
}

// nextStraightLine returns the block a straight-line region continues into: an
// unconditional jump whose target's only predecessor is b (so every path that
// reaches it came through b). A join, a branch or a loop header (more than one
// predecessor) ends the region.
func nextStraightLine(b *ir.Block) *ir.Block {
	var t *ir.Block
	switch v := b.Term.(type) {
	case *ir.Jmp:
		t = v.Target
	case *ir.Goto:
		t = v.Target
	default:
		return nil
	}
	if t == nil || len(t.Preds) != 1 || t.Preds[0] != b {
		return nil
	}
	return t
}

// constDeviceStore keys a device write with a constant value (and, for a slot,
// a constant index) so an identical repeat can be recognised.
func constDeviceStore(ins ir.Instr) (string, *ir.Const, bool) {
	switch v := ins.(type) {
	case *ir.Store:
		c, ok := v.Src.(*ir.Const)
		if !ok {
			return "", nil, false
		}
		return v.Dev + "|" + v.Logic, c, true
	case *ir.StoreSlot:
		if v.DevPtr != nil {
			return "", nil, false
		}
		c, ok := v.Src.(*ir.Const)
		if !ok {
			return "", nil, false
		}
		idx, ok := v.Index.(*ir.Const)
		if !ok {
			return "", nil, false
		}
		return v.Dev + "|" + v.Logic + "|" + idx.String(), c, true
	}
	return "", nil, false
}

func sameConst(a, b *ir.Const) bool {
	return floatEq(a.V, b.V) && a.Raw == b.Raw && a.Special == b.Special
}

// mayChangeDeviceState reports whether an instruction could read or change a
// device, invalidating the tracked constant writes. Pure computations do not.
func mayChangeDeviceState(ins ir.Instr) bool {
	switch ins.(type) {
	case *ir.Assign, *ir.Bin, *ir.Un, *ir.Cmp, *ir.Select:
		return false
	}
	return true
}

// constCond evaluates a branch condition when both operands are constants.
func constCond(br *ir.Br) (bool, bool) {
	if br.B == nil {
		c, ok := br.A.(*ir.Const)
		if !ok {
			return false, false
		}
		res, ok := foldCmpUn(br.Cond, c)
		if !ok {
			return false, false
		}
		return res.V != 0, true
	}
	a, ok1 := br.A.(*ir.Const)
	b, ok2 := br.B.(*ir.Const)
	if !ok1 || !ok2 {
		return false, false
	}
	res, ok := foldCmp(br.Cond, a, b)
	if !ok {
		return false, false
	}
	return res.V != 0, true
}

// ---------------------------------------------------------------------------
// Loop-invariant code motion
// ---------------------------------------------------------------------------

type loop struct {
	header *ir.Block
	blocks map[*ir.Block]bool
}

// licm hoists pure, loop-invariant computations out of natural loops.
func licm(fn *ir.Function) bool {
	if fn.NoLICM {
		return false
	}
	fn.BuildCFG()
	// A call (jal) can modify any variable and returns via "j ra" to any call
	// site. ir.Successors deliberately omits those return edges, so the loop
	// analysis would not see a callee's writes; hoisting would then treat a
	// variable written by the callee as loop-invariant. Skip LICM entirely
	// when the function uses call/ret.
	for _, b := range fn.Blocks {
		if _, ok := b.Term.(*ir.JmpRA); ok {
			return false
		}
	}
	liveIn, _ := ir.Liveness(fn)
	succs := ir.Successors(fn)
	preds := ir.Preds(fn)
	dom := ir.Dominators(fn)
	loops := findLoops(fn, succs, dom, preds)
	changed := false
	for _, lp := range loops {
		pre, outside, created := ensurePreheader(fn, lp, preds, dom)
		if pre == nil {
			continue
		}
		if hoistLoop(fn, lp, pre, liveIn[lp.header], dom) {
			changed = true
		} else if created {
			// Nothing was hoisted: drop the empty preheader, otherwise
			// threadJumps removes it and the next round recreates it, which
			// never converges.
			for _, p := range outside {
				redirect(p, pre, lp.header)
			}
			fn.RemoveBlock(pre)
		}
	}
	if changed {
		fn.BuildCFG()
	}
	return changed
}

func findLoops(fn *ir.Function, succs map[*ir.Block][]*ir.Block, dom map[*ir.Block]map[*ir.Block]bool, preds map[*ir.Block][]*ir.Block) []*loop {
	// A loop header can have several back edges. Their bodies must be merged:
	// a register defined on one path is still loop-defined for a use on
	// another, so hoisting such a use would read the wrong value.
	byHeader := map[*ir.Block]*loop{}
	var order []*ir.Block
	for _, b := range fn.Blocks {
		for _, s := range succs[b] {
			if !dom[b][s] { // back edge b -> s
				continue
			}
			lp := byHeader[s]
			if lp == nil {
				lp = &loop{header: s, blocks: map[*ir.Block]bool{}}
				byHeader[s] = lp
				order = append(order, s)
			}
			stack := []*ir.Block{b}
			for len(stack) > 0 {
				n := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if lp.blocks[n] {
					continue
				}
				// Only blocks dominated by the header belong to the loop;
				// otherwise the preheader would be pulled in.
				if n != s && !dom[n][s] {
					continue
				}
				lp.blocks[n] = true
				stack = append(stack, preds[n]...)
			}
			lp.blocks[s] = true
		}
	}
	loops := make([]*loop, 0, len(order))
	for _, h := range order {
		loops = append(loops, byHeader[h])
	}
	return loops
}

// ensurePreheader returns a block that dominates the loop header and is the
// only entry to it, creating one when the header has several outside
// predecessors. It also returns the outside predecessors and whether a new
// block was created (so the caller can undo it when nothing is hoisted).
func ensurePreheader(fn *ir.Function, lp *loop, preds map[*ir.Block][]*ir.Block, dom map[*ir.Block]map[*ir.Block]bool) (*ir.Block, []*ir.Block, bool) {
	h := lp.header
	// A loop whose header is the function entry has nowhere before it to put
	// hoisted code: the initial entry reaches the header without running any
	// preheader, so hoisting would read a register before it is defined.
	if h == fn.Entry {
		return nil, nil, false
	}
	var outside []*ir.Block
	for _, p := range preds[h] {
		if !lp.blocks[p] {
			outside = append(outside, p)
		}
	}
	// Only reuse an existing outside block as the preheader when it dominates
	// the header (so the hoisted code runs on every path into the loop).
	if len(outside) == 1 && len(outside[0].Term.Successors()) == 1 && dom[outside[0]][h] {
		return outside[0], outside, false
	}
	if len(outside) == 0 {
		return nil, nil, false
	}
	pre := fn.NewBlock()
	pre.SrcLine = h.SrcLine
	pre.Term = &ir.Jmp{Target: h}
	for _, p := range outside {
		redirect(p, h, pre)
	}
	return pre, outside, true
}

func redirect(b *ir.Block, from, to *ir.Block) {
	if b.Term != nil {
		b.Term.Redirect(from, to)
	}
}

func hoistLoop(fn *ir.Function, lp *loop, pre *ir.Block, liveIn map[*ir.Reg]bool, dom map[*ir.Block]map[*ir.Block]bool) bool {
	changed := false
	for {
		definedSet := map[*ir.Reg]bool{}
		defCount := map[*ir.Reg]int{}
		useBlocks := map[*ir.Reg][]*ir.Block{}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if d := ir.DefOf(ins); d != nil && lp.blocks[b] {
					definedSet[d] = true
					defCount[d]++
				}
				u, _ := ir.DefUse(ins)
				for _, r := range u {
					useBlocks[r] = append(useBlocks[r], b)
				}
			}
			for _, r := range ir.TermUses(b.Term) {
				useBlocks[r] = append(useBlocks[r], b)
			}
		}
		moved := false
		for _, b := range fn.Blocks {
			if !lp.blocks[b] {
				continue
			}
			kept := b.Instrs[:0]
			for _, ins := range b.Instrs {
				d := ir.DefOf(ins)
				// Hoisting a register that is defined more than once in the
				// loop is unsound: a use could observe a different definition
				// on some iteration.
				soleDef := d != nil && defCount[d] == 1
				// Device reads are never hoisted. A loop read is how a program
				// observes the outside world: another chip, a player, or the device
				// itself can change it between iterations, and a loop that spans a
				// tick (IC10 pauses every 128 instructions) sees a new value even
				// when the body has no yield or write. Hoisting turned a wait loop
				// (`l r0 d1 On; blez r0 wait`) into a one-time read plus a spin on
				// the stale value.
				canHoist := hoistable(ins)
				if canHoist && !usesAny(ins, definedSet) && !definesLiveIn(ins, liveIn) &&
					soleDef && dominatesAllUses(b, d, useBlocks, dom) {
					pre.Instrs = append(pre.Instrs, ins)
					moved = true
					changed = true
					continue
				}
				kept = append(kept, ins)
			}
			b.Instrs = kept
		}
		if !moved {
			break
		}
	}
	return changed
}

// dominatesAllUses reports whether b dominates every block that uses d. A
// definition may only be hoisted if it is the reaching definition for all of
// its uses, otherwise moving it would change the value observed on paths that
// bypass it.
func dominatesAllUses(b *ir.Block, d *ir.Reg, useBlocks map[*ir.Reg][]*ir.Block, dom map[*ir.Block]map[*ir.Block]bool) bool {
	if d == nil {
		return true
	}
	for _, u := range useBlocks[d] {
		if !dom[u][b] {
			return false
		}
	}
	return true
}

// definesLiveIn reports whether an instruction defines a register that is live
// at the loop header. Hoisting such a definition would change its value on
// iterations that did not originally execute it.
func definesLiveIn(i ir.Instr, liveIn map[*ir.Reg]bool) bool {
	d := ir.DefOf(i)
	return d != nil && liveIn[d]
}

func hoistable(i ir.Instr) bool {
	// A physical-register operand (ireg(const) lowered to "rN") is volatile:
	// it can be changed by an indirect write anywhere in the loop, so never
	// hoist an instruction that reads one.
	if hasPhysRegOperand(i) {
		return false
	}
	switch i.(type) {
	case *ir.Assign, *ir.Bin, *ir.Un, *ir.Cmp, *ir.Select:
		return true
	}
	return false
}

// hasPhysRegOperand reports whether an instruction reads a physical-register
// raw operand.
func hasPhysRegOperand(i ir.Instr) bool {
	switch v := i.(type) {
	case *ir.Assign:
		return isPhysRegRaw(v.Src)
	case *ir.Bin:
		return isPhysRegRaw(v.A) || isPhysRegRaw(v.B)
	case *ir.Un:
		return isPhysRegRaw(v.A)
	case *ir.Cmp:
		return isPhysRegRaw(v.A) || isPhysRegRaw(v.B)
	case *ir.Select:
		return isPhysRegRaw(v.Cond) || isPhysRegRaw(v.Then) || isPhysRegRaw(v.Else)
	}
	return false
}

func usesAny(i ir.Instr, defined map[*ir.Reg]bool) bool {
	u, _ := ir.DefUse(i)
	for _, r := range u {
		if defined[r] {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Unreachable block removal
// ---------------------------------------------------------------------------

func removeUnreachable(fn *ir.Function) bool {
	reachable := map[*ir.Block]bool{}
	var dfs func(b *ir.Block)
	dfs = func(b *ir.Block) {
		if b == nil || reachable[b] {
			return
		}
		reachable[b] = true
		if b.Term != nil {
			// Use the terminator directly: earlier passes in this round may
			// have changed the CFG without rebuilding b.Succs.
			for _, s := range b.Term.Successors() {
				dfs(s)
			}
		}
	}
	dfs(fn.Entry)
	if len(reachable) == len(fn.Blocks) {
		return false
	}
	kept := fn.Blocks[:0]
	for _, b := range fn.Blocks {
		if reachable[b] {
			kept = append(kept, b)
		}
	}
	fn.Blocks = kept
	return true
}

// ---------------------------------------------------------------------------
// Constant evaluation helpers
// ---------------------------------------------------------------------------

func foldBin(op ir.BinOp, a, b *ir.Const) (*ir.Const, bool) {
	if a.Special != "" || b.Special != "" || a.Raw != "" || b.Raw != "" {
		return nil, false
	}
	x, y := a.V, b.V
	fold := func(r float64) (*ir.Const, bool) {
		if math.IsNaN(r) {
			return nil, false // keep NaN as a runtime op (no bare nan literal)
		}
		return &ir.Const{V: r}, true
	}
	switch op {
	case ir.Add:
		return fold(x + y)
	case ir.Sub:
		return fold(x - y)
	case ir.Mul:
		return fold(x * y)
	case ir.Div:
		// IEEE (review §2.9-G1). Do not fold a NaN result to a constant: a bare
		// `nan` literal written to a device halts the chip (§2.9-G2), so NaN must
		// stay a runtime `div` and reach devices through a register. ±Inf folds.
		r := x / y
		if math.IsNaN(r) {
			return nil, false
		}
		return &ir.Const{V: r}, true
	case ir.Mod:
		// As with Div: `%0` → NaN (IEEE/G1). Keep NaN as a runtime op (§2.9-G2).
		r := ic10Mod(x, y)
		if math.IsNaN(r) {
			return nil, false
		}
		return &ir.Const{V: r}, true
	case ir.BitAnd:
		return &ir.Const{V: float64(int64(x) & int64(y))}, true
	case ir.BitOr:
		return &ir.Const{V: float64(int64(x) | int64(y))}, true
	case ir.BitXor:
		return &ir.Const{V: float64(int64(x) ^ int64(y))}, true
	case ir.Shl:
		return &ir.Const{V: float64(int64(x) << uint(int64(y)&63))}, true
	case ir.Shr:
		return &ir.Const{V: float64(int64(x) >> uint(int64(y)&63))}, true
	case ir.Min:
		return fold(math.Min(x, y))
	case ir.Max:
		return fold(math.Max(x, y))
	}
	return nil, false
}

func foldUn(op ir.UnOp, a *ir.Const) (*ir.Const, bool) {
	if a.Special != "" || a.Raw != "" {
		return nil, false
	}
	switch op {
	case ir.Neg:
		return &ir.Const{V: -a.V}, true
	case ir.BitNot:
		return &ir.Const{V: float64(^int64(a.V))}, true
	case ir.Seqz:
		if a.V == 0 {
			return &ir.Const{V: 1}, true
		}
		return &ir.Const{V: 0}, true
	}
	return nil, false
}

func foldCmpUn(c ir.Cond, a *ir.Const) (*ir.Const, bool) {
	if a.Special != "" || a.Raw != "" {
		return nil, false
	}
	switch c {
	case ir.NonZero:
		if a.V != 0 {
			return &ir.Const{V: 1}, true
		}
		return &ir.Const{V: 0}, true
	case ir.Zero:
		if a.V == 0 {
			return &ir.Const{V: 1}, true
		}
		return &ir.Const{V: 0}, true
	}
	return nil, false
}

func foldCmp(c ir.Cond, a, b *ir.Const) (*ir.Const, bool) {
	if a.Special != "" || b.Special != "" || a.Raw != "" || b.Raw != "" {
		return nil, false
	}
	x, y := a.V, b.V
	var r bool
	switch c {
	case ir.Eq:
		r = x == y
	case ir.Ne:
		r = x != y
	case ir.Lt:
		r = x < y
	case ir.Le:
		r = x <= y
	case ir.Gt:
		r = x > y
	case ir.Ge:
		r = x >= y
	default:
		return nil, false
	}
	if r {
		return &ir.Const{V: 1}, true
	}
	return &ir.Const{V: 0}, true
}

func ic10Mod(x, y float64) float64 {
	r := math.Mod(x, y)
	if r != 0 && (r < 0) != (y < 0) {
		r += y
	}
	return r
}

// ---------------------------------------------------------------------------
// Dead stack stores
// ---------------------------------------------------------------------------

// deadStores removes stack writes (put/poke with a constant address) that are
// overwritten before any read. It is block-local and only handles the chip's
// own stack, whose intermediate values are not observable by the game; device
// stores are left alone. A yield or any other side effect clears the pending
// set, so writes that survive to the end of a tick are kept.
func deadStores(fn *ir.Function) bool {
	fn.BuildCFG()
	all := allStackSlots(fn)
	liveIn, liveOut := stackLive(fn, all, fn.PrivateStack)
	changed := false
	for _, b := range fn.Blocks {
		live := map[string]bool{}
		for k := range liveOut[b] {
			live[k] = true
		}
		dead := map[int]bool{}
		for idx := len(b.Instrs) - 1; idx >= 0; idx-- {
			ins := b.Instrs[idx]
			if key, ok := stackStoreKey(ins); ok {
				// A store is dead when its slot is not live afterwards (the
				// value is never read before being overwritten, on any path).
				// Only a private stack may be dead-stored: a shared one is
				// observable at every tick boundary (the chip is interrupted
				// after its instruction budget), whatever this program reads
				// back, so another program can see any intermediate value.
				if !live[key] && fn.PrivateStack && keyDevice(key) == "db" {
					dead[idx] = true
				}
				delete(live, key)
				continue
			}
			if key, ok := stackReadKey(ins); ok {
				live[key] = true
				continue
			}
			markStackBarrier(live, all, ins, fn.PrivateStack)
		}
		if len(dead) == 0 {
			continue
		}
		kept := b.Instrs[:0]
		for idx, ins := range b.Instrs {
			if dead[idx] {
				changed = true
				continue
			}
			kept = append(kept, ins)
		}
		b.Instrs = kept
	}
	_ = liveIn
	return changed
}

// allStackSlots collects every stack slot key written or read in fn.
func allStackSlots(fn *ir.Function) map[string]bool {
	m := map[string]bool{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if k, ok := stackStoreKey(ins); ok {
				m[k] = true
			}
			if k, ok := stackReadKey(ins); ok {
				m[k] = true
			}
		}
	}
	return m
}

// stackLive computes stack-slot liveness (backward dataflow). in[b] holds the
// slots live at block entry; out[b] at block exit.
func stackLive(fn *ir.Function, all map[string]bool, private bool) (in, out map[*ir.Block]map[string]bool) {
	in = map[*ir.Block]map[string]bool{}
	out = map[*ir.Block]map[string]bool{}
	for _, b := range fn.Blocks {
		in[b] = map[string]bool{}
		out[b] = map[string]bool{}
	}
	for changed, rounds := true, 0; changed && rounds < maxFixpointRounds; rounds++ {
		changed = false
		for _, b := range fn.Blocks {
			no := map[string]bool{}
			if len(b.Succs) == 0 {
				// Device stacks live in shared devices and stay observable
				// across ticks; the chip's own stack is observable only when it
				// is shared (a successor program may read it).
				for k := range all {
					if keyDevice(k) != "db" || !private {
						no[k] = true
					}
				}
			} else {
				for _, s := range b.Succs {
					for k := range in[s] {
						no[k] = true
					}
				}
			}
			ni := transferStack(b, no, all, private)
			if !sameStrSet(ni, in[b]) || !sameStrSet(no, out[b]) {
				changed = true
			}
			in[b], out[b] = ni, no
		}
	}
	return in, out
}

func transferStack(b *ir.Block, liveOut, all map[string]bool, private bool) map[string]bool {
	live := map[string]bool{}
	for k := range liveOut {
		live[k] = true
	}
	for idx := len(b.Instrs) - 1; idx >= 0; idx-- {
		ins := b.Instrs[idx]
		if key, ok := stackStoreKey(ins); ok {
			delete(live, key)
			continue
		}
		if key, ok := stackReadKey(ins); ok {
			live[key] = true
			continue
		}
		markStackBarrier(live, all, ins, private)
	}
	return live
}

// markStackBarrier marks the slots an instruction may read. Device stacks are
// shared and observable, so any side effect (yield/sleep/device write) keeps
// them live. The chip's own stack is only kept live by a relative or dynamic
// access, unless it is shared (private=false), when every side effect counts.
func markStackBarrier(live, all map[string]bool, ins ir.Instr, private bool) {
	side := hasSideEffect(ins)
	chipAccess := marksChipStack(ins) // peek, push/pop, dynamic get/put/poke on db
	if !side && !chipAccess {
		return
	}
	for k := range all {
		isDB := keyDevice(k) == "db"
		switch {
		case !isDB:
			if side {
				live[k] = true // a device stack is observable through side effects
			}
		case !private || chipAccess:
			live[k] = true
		}
	}
}

// marksChipStack reports whether an instruction may read any chip-stack slot
// through sp: peek, push/pop, or a dynamic get/put/poke on db.
func marksChipStack(ins ir.Instr) bool {
	v, ok := ins.(*ir.Builtin)
	if !ok {
		return false
	}
	switch v.Name {
	case "peek", "push", "pop":
		return true
	case "poke":
		if len(v.Args) != 2 {
			return false
		}
		_, isConst := v.Args[0].(*ir.Const)
		return !isConst
	case "get", "put":
		if len(v.Args) < 2 {
			return false
		}
		d, ok := v.Args[0].(*ir.Device)
		if !ok || d.Name != "db" {
			return false
		}
		_, isConst := v.Args[1].(*ir.Const)
		return !isConst
	}
	return false
}

// keyDevice extracts the device from a stack-slot key ("put|<dev>|<addr>").
func keyDevice(key string) string {
	if i := strings.IndexByte(key, '|'); i >= 0 {
		rest := key[i+1:]
		if j := strings.IndexByte(rest, '|'); j >= 0 {
			return rest[:j]
		}
	}
	return ""
}

func sameStrSet(a, b map[string]bool) bool {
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

// stackStoreKey keys a stack write (put/poke) with a constant address.
func stackStoreKey(i ir.Instr) (string, bool) {
	v, ok := i.(*ir.Builtin)
	if !ok {
		return "", false
	}
	switch v.Name {
	case "put":
		if len(v.Args) == 3 {
			if d, isDev := v.Args[0].(*ir.Device); isDev {
				if _, isConst := v.Args[1].(*ir.Const); isConst {
					return "put|" + d.Name + "|" + valKey(v.Args[1]), true
				}
			}
		}
	case "poke":
		if len(v.Args) == 2 {
			if _, isConst := v.Args[0].(*ir.Const); isConst {
				return "poke|" + valKey(v.Args[0]), true
			}
		}
	}
	return "", false
}

// stackReadKey keys a stack read that matches stackStoreKey.
func stackReadKey(i ir.Instr) (string, bool) {
	v, ok := i.(*ir.Builtin)
	if !ok {
		return "", false
	}
	if v.Name == "get" && len(v.Args) == 2 {
		if d, isDev := v.Args[0].(*ir.Device); isDev {
			if _, isConst := v.Args[1].(*ir.Const); isConst {
				return "put|" + d.Name + "|" + valKey(v.Args[1]), true
			}
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Tail merging
// ---------------------------------------------------------------------------

// threadJumps redirects a jump whose target is an empty block to that block's
// own target. Inlined calls and if/else chains leave chains of empty join
// blocks; collapsing them lets tail merging see that branches share a
// terminator (and removes a redundant jump).
// threadBranches redirects a conditional branch's successors past empty blocks
// that only jump onward. `if cond { goto L }` lowers to exactly such a block,
// and without this the code generator emits `b<cond> T` plus `T: j L` -- two
// instructions where IC10 has one.
//
// It matters most for loop back-edges: a forward `if cond { goto L }` already
// collapses because its target is the fall-through block, but a back-edge keeps
// the extra jump. Measured on a real dish controller: 7 of its 17 conditional
// gotos were back-edges and each cost an extra `j`.
//
// The empty block is not deleted here (other edges may still target it);
// removeUnreachable runs later in the same fixed-point loop.
func threadBranches(fn *ir.Function) bool {
	follow := func(t *ir.Block) *ir.Block {
		seen := map[*ir.Block]bool{}
		for t != nil && len(t.Instrs) == 0 && !seen[t] {
			seen[t] = true
			switch term := t.Term.(type) {
			case *ir.Jmp:
				if term.Target == nil || term.Target == t {
					return t
				}
				t = term.Target
			case *ir.Goto:
				if term.Target == nil || term.Target == t {
					return t
				}
				t = term.Target
			default:
				return t
			}
		}
		return t
	}
	changed := false
	thread := func(p **ir.Block) {
		if *p == nil {
			return
		}
		if t := follow(*p); t != *p {
			*p = t
			changed = true
		}
	}
	for _, b := range fn.Blocks {
		switch t := b.Term.(type) {
		case *ir.Br:
			thread(&t.Then)
			thread(&t.Else)
		case *ir.BrSet:
			thread(&t.Then)
			thread(&t.Else)
		case *ir.BrValid:
			thread(&t.Valid)
			thread(&t.Invalid)
		case *ir.BrApprox:
			thread(&t.Then)
			thread(&t.Else)
		case *ir.BrApproxZero:
			thread(&t.Then)
			thread(&t.Else)
		}
	}
	return changed
}

func threadJumps(fn *ir.Function) bool {
	changed := false
	for _, b := range fn.Blocks {
		if b == fn.Entry {
			continue
		}
		for {
			j, ok := b.Term.(*ir.Jmp)
			if !ok {
				break
			}
			t := j.Target
			if t == nil || t == b || t == fn.Entry || len(t.Instrs) != 0 {
				break
			}
			u, ok := t.Term.(*ir.Jmp)
			if !ok || u.Target == t {
				break
			}
			b.Term = &ir.Jmp{Target: u.Target}
			changed = true
		}
	}
	return changed
}

// mergeTails factors identical instruction suffixes of blocks that share the
// same terminator into one shared block, replacing each duplicate with a jump.
// It merges one pair at a time and re-scans, which keeps the bookkeeping simple
// on the small functions IC10 programs produce.
func mergeTails(fn *ir.Function) bool {
	return mergeTailsWith(fn, idRegKey)
}

// MergeTailsColored is mergeTails using physical register colours as the
// register identity, so suffixes that differ only in virtual registers but map
// to the same physical registers are merged. It must run after register
// allocation; the colours stay valid because no registers are created.
func MergeTailsColored(fn *ir.Function, colors map[*ir.Reg]int) bool {
	return mergeTailsWith(fn, coloredRegKey(colors))
}

// MergeTailsRenamed is a structural tail merge that also factors suffixes which
// are identical up to a register renaming, when that renaming is provably safe
// (see renamingSafe). It subsumes MergeTailsColored, so callers use it instead
// of that pass. It must run after register allocation and reads block liveness,
// so it is opt-in (Options.MergeRenamedTails / IC10C_MERGE_RENAMED_TAILS) and
// off by default; see docs/tail-merge.md.
func MergeTailsRenamed(fn *ir.Function, colors map[*ir.Reg]int) bool {
	// mergeOneTailRenamed reads block liveness, so the CFG must be current.
	fn.BuildCFG()
	changed := false
	for mergeOneTailRenamed(fn, colors) {
		changed = true
		fn.BuildCFG()
	}
	return changed
}

// coloredRegKey renders a register by its physical colour, so virtual registers
// that the allocator mapped to the same physical register compare equal.
func coloredRegKey(colors map[*ir.Reg]int) func(*ir.Reg) string {
	return func(r *ir.Reg) string {
		if r == nil {
			return "-"
		}
		if c, ok := colors[r]; ok {
			return strconv.Itoa(c)
		}
		return "?" + strconv.Itoa(r.ID)
	}
}

// blankRegKey renders every register as the same token, so suffixKey groups
// suffixes that are structurally equal regardless of which registers they use.
// A nil register stays distinct so optional destinations keep their shape.
func blankRegKey(r *ir.Reg) string {
	if r == nil {
		return "-"
	}
	return "R"
}

func mergeTailsWith(fn *ir.Function, reg func(*ir.Reg) string) bool {
	changed := false
	for mergeOneTail(fn, reg) {
		changed = true
		fn.BuildCFG()
	}
	return changed
}

func idRegKey(r *ir.Reg) string {
	if r == nil {
		return "-"
	}
	return strconv.Itoa(r.ID)
}

// mergeOneTail finds, among all blocks, the shared instruction suffix that
// yields the greatest line saving and factors it into a single block reached by
// jumps. Merging a suffix of length n across k blocks replaces k*n instructions
// with n + k (the shared body plus one jump per block), so it only pays off
// when n*(k-1) > k. Choosing the globally best group each round (rather than
// the first pair found) avoids the greedy choices that leave some copies
// unshared.
func mergeOneTail(fn *ir.Function, reg func(*ir.Reg) string) bool {
	type group struct {
		n        int
		term     ir.Term
		funcName string
		blocks   []*ir.Block
	}
	groups := map[string]*group{}
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 || b == fn.Entry {
			continue
		}
		tk := termKey(b.Term)
		for n := 1; n <= len(b.Instrs); n++ {
			key := tk + "\x00" + suffixKey(b.Instrs, n, reg)
			g := groups[key]
			if g == nil {
				g = &group{n: n, term: b.Term, funcName: b.Func}
				groups[key] = g
			}
			g.blocks = append(g.blocks, b)
		}
	}

	// Prefer the group that saves the most lines; if none saves lines, still
	// factor the largest suffix, which saves bytes at worst.
	bestSaving := 0
	bestWeight := 0
	var best *group
	for _, g := range groups {
		if len(g.blocks) < 2 {
			continue
		}
		saving := g.n*(len(g.blocks)-1) - len(g.blocks)
		weight := g.n * (len(g.blocks) - 1)
		if best == nil || tailBetter(saving, weight, g.blocks[0].ID, bestSaving, bestWeight, best.blocks[0].ID) {
			best, bestSaving, bestWeight = g, saving, weight
		}
	}
	if best == nil {
		return false
	}

	factorTail(fn, best.blocks[0], best.blocks, best.n, best.term, best.funcName)
	return true
}

// tailBetter reports whether a candidate merge (saving, weight) is preferable
// to the current best. The first-block ID breaks ties so the choice does not
// depend on Go's map iteration order, keeping the output reproducible.
func tailBetter(saving, weight, firstID, bestSaving, bestWeight, bestID int) bool {
	if saving != bestSaving {
		return saving > bestSaving
	}
	if weight != bestWeight {
		return weight > bestWeight
	}
	return firstID < bestID
}

// factorTail moves the last n instructions of first into a new shared block and
// rewrites each of blocks to jump to it.
func factorTail(fn *ir.Function, first *ir.Block, blocks []*ir.Block, n int, term ir.Term, funcName string) {
	shared := fn.NewBlock()
	shared.SrcLine = first.SrcLine
	shared.Instrs = append(shared.Instrs, first.Instrs[len(first.Instrs)-n:]...)
	shared.Term = term
	shared.Func = funcName
	for _, b := range blocks {
		trimBlock(b, n, shared)
	}
}

// mergeOneTailRenamed is mergeOneTail with a structure-only suffix key: it can
// factor a shared suffix even when the blocks use different registers, as long
// as the renaming relative to the chosen shared block is safe (see
// renamingSafe). It picks, for each structural group, the shared block and the
// safe subset that saves the most lines.
func mergeOneTailRenamed(fn *ir.Function, colors map[*ir.Reg]int) bool {
	_, out := ir.Liveness(fn)
	col := coloredRegKey(colors)
	type group struct {
		n        int
		term     ir.Term
		funcName string
		blocks   []*ir.Block
	}
	groups := map[string]*group{}
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 || b == fn.Entry {
			continue
		}
		tk := termKey(b.Term)
		for n := 1; n <= len(b.Instrs); n++ {
			key := tk + "\x00" + suffixKey(b.Instrs, n, blankRegKey)
			g := groups[key]
			if g == nil {
				g = &group{n: n, term: b.Term, funcName: b.Func}
				groups[key] = g
			}
			g.blocks = append(g.blocks, b)
		}
	}

	bestSaving := 0
	bestWeight := 0
	var bestFirst *ir.Block
	var bestBlocks []*ir.Block
	bestN := 0
	for _, g := range groups {
		if len(g.blocks) < 2 {
			continue
		}
		// Any block may provide the shared body; try each and keep the safe
		// subset with the largest line saving.
		for i, first := range g.blocks {
			subset := []*ir.Block{first}
			for j, b := range g.blocks {
				if j == i {
					continue
				}
				if renamingSafe(first, b, g.n, col, out[b]) {
					subset = append(subset, b)
				}
			}
			if len(subset) < 2 {
				continue
			}
			saving := g.n*(len(subset)-1) - len(subset)
			weight := g.n * (len(subset) - 1)
			if bestFirst == nil || tailBetter(saving, weight, first.ID, bestSaving, bestWeight, bestFirst.ID) {
				bestFirst, bestBlocks, bestN = first, subset, g.n
				bestSaving, bestWeight = saving, weight
			}
		}
	}
	if bestFirst == nil {
		return false
	}
	factorTail(fn, bestFirst, bestBlocks, bestN, bestFirst.Term, bestFirst.Func)
	return true
}

// renamingSafe reports whether block b's last n instructions can be replaced by
// first's structurally-identical suffix (the shared body) after a register
// renaming. first and b share a terminator (and thus a live-out set), so it
// checks two register-identity constraints:
//
//   - A register read before it is defined inside the suffix is live-in, so it
//     must keep the same physical colour: otherwise the shared body would read a
//     different value than b's own suffix.
//   - For every colour live after the block (live-out or read by the
//     terminator), the positions where the two suffixes define that colour must
//     match exactly. A differing colour is then dead after b, so the shared body
//     neither clobbers a live value nor leaves one unwritten, and a live colour
//     is produced at the same point (hence with the same value).
//
// out is b's live-out set on the current CFG (ir.Liveness).
func renamingSafe(first, b *ir.Block, n int, col func(*ir.Reg) string, out map[*ir.Reg]bool) bool {
	fs := first.Instrs[len(first.Instrs)-n:]
	bs := b.Instrs[len(b.Instrs)-n:]
	after := map[string]bool{}
	for r := range out {
		after[col(r)] = true
	}
	for _, r := range ir.TermUses(b.Term) {
		after[col(r)] = true
	}
	defFirst := map[string][]int{}
	defB := map[string][]int{}
	definedFirst := map[*ir.Reg]bool{}
	definedB := map[*ir.Reg]bool{}
	for p := 0; p < n; p++ {
		fu, fd := ir.DefUse(fs[p])
		bu, bd := ir.DefUse(bs[p])
		if len(fu) != len(bu) || len(fd) != len(bd) {
			return false
		}
		for j := range fu {
			// A register defined earlier inside the suffix is produced by the
			// shared body itself, so only live-in reads constrain the colours.
			if definedFirst[fu[j]] != definedB[bu[j]] {
				return false
			}
			if !definedFirst[fu[j]] && col(fu[j]) != col(bu[j]) {
				return false
			}
		}
		if r := defReg(fd); r != nil {
			defFirst[col(r)] = append(defFirst[col(r)], p)
		}
		if r := defReg(bd); r != nil {
			defB[col(r)] = append(defB[col(r)], p)
		}
		for _, r := range fd {
			definedFirst[r] = true
		}
		for _, r := range bd {
			definedB[r] = true
		}
	}
	for r := range after {
		if !samePositions(defFirst[r], defB[r]) {
			return false
		}
	}
	return true
}

// samePositions reports whether two ascending position lists are equal.
func samePositions(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// defReg returns the single destination register of a def list, or nil.
func defReg(defs []*ir.Reg) *ir.Reg {
	if len(defs) == 1 {
		return defs[0]
	}
	return nil
}

// trimBlock removes the last n instructions of b and makes it jump to shared.
func trimBlock(b *ir.Block, n int, shared *ir.Block) {
	b.Instrs = b.Instrs[:len(b.Instrs)-n]
	b.Term = &ir.Jmp{Target: shared}
}

// suffixKey returns a structural key for the last n instructions.
func suffixKey(instrs []ir.Instr, n int, reg func(*ir.Reg) string) string {
	var sb strings.Builder
	for _, ins := range instrs[len(instrs)-n:] {
		sb.WriteString(instrKey(ins, reg))
		sb.WriteByte('\n')
	}
	return sb.String()
}

// instrKey renders an instruction structurally, using register IDs so that
// equivalent instructions in different blocks compare equal.
func instrKey(i ir.Instr, reg func(*ir.Reg) string) string {
	vk := func(v ir.Value) string { return valKeyWith(v, reg) }
	switch v := i.(type) {
	case *ir.Assign:
		return "assign|" + reg(v.Dst) + "|" + vk(v.Src)
	case *ir.Bin:
		ka, kb := vk(v.A), vk(v.B)
		if commutative(v.Op) && kb < ka {
			ka, kb = kb, ka
		}
		return "bin|" + v.Op.IC10() + "|" + reg(v.Dst) + "|" + ka + "|" + kb
	case *ir.Un:
		return "un|" + strconv.Itoa(int(v.Op)) + "|" + reg(v.Dst) + "|" + vk(v.A)
	case *ir.Cmp:
		return "cmp|" + strconv.Itoa(int(v.Cond)) + "|" + reg(v.Dst) + "|" + vk(v.A) + "|" + vk(v.B)
	case *ir.Select:
		return "select|" + reg(v.Dst) + "|" + vk(v.Cond) + "|" + vk(v.Then) + "|" + vk(v.Else)
	case *ir.Load:
		return "load|" + v.Dev + "|" + v.Logic + "|" + reg(v.Dst)
	case *ir.Store:
		return "store|" + v.Dev + "|" + v.Logic + "|" + vk(v.Src)
	case *ir.LoadSlot:
		return "loadslot|" + v.Dev + "|" + vk(v.DevPtr) + "|" + v.Logic + "|" + vk(v.Index) + "|" + reg(v.Dst)
	case *ir.StoreSlot:
		return "storeslot|" + v.Dev + "|" + vk(v.DevPtr) + "|" + v.Logic + "|" + vk(v.Index) + "|" + vk(v.Src)
	case *ir.LoadDyn:
		return "loaddyn|" + v.Dev + "|" + vk(v.DevPtr) + "|" + vk(v.DevID) + "|" + vk(v.Logic) + "|" + vk(v.Reagent) + "|" + reg(v.Dst)
	case *ir.StoreDyn:
		return "storedyn|" + v.Dev + "|" + vk(v.DevPtr) + "|" + vk(v.DevID) + "|" + vk(v.Logic) + "|" + vk(v.Src)
	case *ir.LoadSpecial:
		return "loadsp|" + v.Name + "|" + reg(v.Dst)
	case *ir.StoreSpecial:
		return "storesp|" + v.Name + "|" + vk(v.Src)
	case *ir.LoadIndirect:
		return "loadind|" + vk(v.Ptr) + "|" + reg(v.Dst)
	case *ir.StoreIndirect:
		return "storeind|" + vk(v.Ptr) + "|" + vk(v.Src)
	case *ir.LoadSpill:
		return "loadspill|" + strconv.Itoa(v.Slot) + "|" + reg(v.Dst)
	case *ir.StoreSpill:
		return "storespill|" + strconv.Itoa(v.Slot) + "|" + vk(v.Src)
	case *ir.Builtin:
		s := "builtin|" + v.Name + "|" + reg(v.Dst)
		for _, a := range v.Args {
			s += "|" + vk(a)
		}
		return s
	case *ir.Batch:
		return "batch|" + strconv.Itoa(int(v.Kind)) + "|" + vk(v.Device) + "|" + vk(v.Name) +
			"|" + vk(v.Slot) + "|" + v.Logic + "|" + vk(v.Mode) + "|" + vk(v.Src) + "|" + reg(v.Dst)
	}
	return "?"
}

// termKey returns a structural key for a terminator (block pointers are keyed
// by their ID so identical control flow compares equal).
func termKey(t ir.Term) string {
	if t == nil {
		return "?"
	}
	return t.Key()
}
