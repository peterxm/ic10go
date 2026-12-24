package opt

import (
	"sort"

	"ic10go/internal/ir"
)

// promoteUserStack promotes constant user-stack slots to virtual registers
// (mem2reg), removing their get/put/poke instructions. It is only sound when
// fn.PrivateStack is set: the slots are then private to this program, and IC10
// registers persist across ticks exactly like the stack, so a slot's value can
// live in a register instead. A slot read before any write gets an explicit
// zero definition in a one-time entry prologue, because registers persist and
// must not inherit stale values from a previous program/tick.
//
// Merge points use a dedicated register written by a copy at the end of each
// predecessor. Only slots that are written somewhere are promoted, so a
// read-only slot does not leave a lone access for the next round to re-promote.
func promoteUserStack(fn *ir.Function) bool {
	if !fn.PrivateStack || fn.NoMem2Reg || fn.UserLimit <= 0 || fn.UserStackDynamic {
		return false
	}
	fn.BuildCFG()
	tracked := spTracker(fn)
	slots, ok := promotableSlots(fn, tracked)
	if !ok || len(slots) == 0 {
		return false
	}
	// Promote in slot order for deterministic register/block numbering.
	slotList := make([]int, 0, len(slots))
	for slot := range slots {
		slotList = append(slotList, slot)
	}
	sort.Ints(slotList)
	changed := false
	var prologue *ir.Block
	for _, slot := range slotList {
		if promoteSlot(fn, slot, tracked, &prologue) {
			changed = true
		}
	}
	if prologue != nil {
		fn.Entry = prologue
		fn.BuildCFG()
	}
	return changed
}

// spTracker returns the value of sp before each instruction, or -1 when it is
// not a known constant. The IC10 stack pointer starts at 0; `sp = N` sets it,
// push/pop move it by one, and other instructions leave it alone. A pop/peek
// reads the stack at sp-1, so without this the promotion pass cannot tell which
// absolute user slot a stack access touches.
func spTracker(fn *ir.Function) map[ir.Instr]int {
	fn.BuildCFG()
	const bottom = -2 // not computed yet (lattice: bottom < constant < unknown)
	in := map[*ir.Block]int{}
	out := map[*ir.Block]int{}
	for _, b := range fn.Blocks {
		in[b], out[b] = bottom, bottom
	}
	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			v := bottom
			if b == fn.Entry {
				v = 0
			} else {
				for _, p := range b.Preds {
					pv := out[p]
					if pv == bottom {
						continue
					}
					if v == bottom {
						v = pv
					} else if pv != v {
						v = -1
						break
					}
				}
			}
			if v != in[b] {
				in[b] = v
				changed = true
			}
			o := v
			for _, ins := range b.Instrs {
				o = spAfter(o, ins)
			}
			if o != out[b] {
				out[b] = o
				changed = true
			}
		}
	}
	res := make(map[ir.Instr]int)
	for _, b := range fn.Blocks {
		v := in[b]
		for _, ins := range b.Instrs {
			if v == bottom {
				v = -1
			}
			res[ins] = v
			v = spAfter(v, ins)
		}
	}
	return res
}

func spAfter(sp int, ins ir.Instr) int {
	if sp < 0 {
		return sp // bottom stays bottom; unknown stays unknown
	}
	switch t := ins.(type) {
	case *ir.StoreSpecial:
		if t.Name == "sp" {
			if c, ok := t.Src.(*ir.Const); ok && c.Raw == "" && c.Special == "" && c.V >= 0 {
				return int(c.V)
			}
			return -1
		}
	case *ir.Builtin:
		switch t.Name {
		case "push":
			return sp + 1
		case "pop":
			return sp - 1
		}
	}
	return sp
}

// spAt returns the tracked sp before ins, or -1 when unknown.
func spAt(tracked map[ir.Instr]int, ins ir.Instr) int {
	if v, ok := tracked[ins]; ok {
		return v
	}
	return -1
}

// popReadSlot returns the stack slot a pop/peek reads (sp-1), or -1 when the
// instruction is neither or the slot is below 0.
func popReadSlot(ins ir.Instr, sp int) int {
	v, ok := ins.(*ir.Builtin)
	if !ok || (v.Name != "pop" && v.Name != "peek") || sp < 1 {
		return -1
	}
	return sp - 1
}

// promotableSlots collects the constant user slots written by fn. It reports
// ok=false when the function has an access it cannot reason about: a dynamic
// get/put/poke, or a push/pop/peek whose sp is not a known constant (their
// sp-relative addressing could touch any absolute slot). A slot written by a
// push is never promoted, since the push keeps writing it in memory.
func promotableSlots(fn *ir.Function, tracked map[ir.Instr]int) (map[int]bool, bool) {
	slots := map[int]bool{}
	pushed := map[int]bool{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			v, isB := ins.(*ir.Builtin)
			if !isB {
				continue
			}
			switch v.Name {
			case "peek":
				// Kept conservative (the documented behaviour): a peek reads
				// sp-1 like pop, but unlike pop it leaves sp alone, and the
				// original pass already refused to promote when it appeared.
				return nil, false
			case "push":
				s := spAt(tracked, ins)
				if s < 0 {
					return nil, false
				}
				pushed[s] = true
			case "pop":
				// A pop reads sp-1 directly; spTracker resolves which absolute
				// slot that is. A dynamic sp means any slot could be read.
				if spAt(tracked, ins) < 0 {
					return nil, false
				}
			case "get", "put":
				if len(v.Args) < 2 {
					continue
				}
				if d, isDev := v.Args[0].(*ir.Device); !isDev || d.Name != "db" {
					continue
				}
				n, isConst := constSlot(v.Args[1])
				if !isConst {
					return nil, false // dynamic housing-stack address
				}
				if n < fn.UserLimit && v.Name == "put" {
					slots[n] = true
				}
			case "poke":
				if len(v.Args) < 1 {
					continue
				}
				n, isConst := constSlot(v.Args[0])
				if !isConst {
					return nil, false
				}
				if n < fn.UserLimit {
					slots[n] = true
				}
			}
		}
	}
	for s := range pushed {
		delete(slots, s)
	}
	return slots, true
}

func constSlot(v ir.Value) (int, bool) {
	c, ok := v.(*ir.Const)
	if !ok || c.Raw != "" || c.Special != "" {
		return 0, false
	}
	n := int(c.V)
	if float64(n) != c.V || n < 0 {
		return 0, false
	}
	return n, true
}

// slotAccess classifies an instruction as an access to slot. For a use it
// returns the get's destination; for a def it returns the stored value.
func slotAccess(ins ir.Instr, slot int) (use bool, def bool, dst *ir.Reg, val ir.Value) {
	v, ok := ins.(*ir.Builtin)
	if !ok {
		return false, false, nil, nil
	}
	switch v.Name {
	case "get":
		if len(v.Args) != 2 || v.Dst == nil {
			return false, false, nil, nil
		}
		if d, isDev := v.Args[0].(*ir.Device); !isDev || d.Name != "db" {
			return false, false, nil, nil
		}
		if n, ok := constSlot(v.Args[1]); ok && n == slot {
			return true, false, v.Dst, nil
		}
	case "put":
		if len(v.Args) != 3 {
			return false, false, nil, nil
		}
		if d, isDev := v.Args[0].(*ir.Device); !isDev || d.Name != "db" {
			return false, false, nil, nil
		}
		if n, ok := constSlot(v.Args[1]); ok && n == slot {
			return false, true, nil, v.Args[2]
		}
	case "poke":
		if len(v.Args) != 2 {
			return false, false, nil, nil
		}
		if n, ok := constSlot(v.Args[0]); ok && n == slot {
			return false, true, nil, v.Args[1]
		}
	}
	return false, false, nil, nil
}

func promoteSlot(fn *ir.Function, slot int, tracked map[ir.Instr]int, prologue **ir.Block) bool {
	entry := fn.Entry
	// Must analysis: is the slot defined on every path to a block's entry?
	definedIn := map[*ir.Block]bool{}
	definedOut := map[*ir.Block]bool{}
	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			in := false
			if b != entry && len(b.Preds) > 0 {
				in = true
				for _, p := range b.Preds {
					if !definedOut[p] {
						in = false
						break
					}
				}
			}
			out := in || blockDefines(b, slot)
			if in != definedIn[b] || out != definedOut[b] {
				definedIn[b], definedOut[b] = in, out
				changed = true
			}
		}
	}

	// A pop/peek reads the stack at sp-1 directly. If it can read `slot` after a
	// promoted write to it, the value in memory is stale (the write lives in a
	// register), so the slot must stay in memory. A pop before any write reads
	// the initial value (the stack starts zero), so it is fine.
	// Use may-definedness here: a write on only one predecessor path is still
	// enough to make the memory copy stale on that path.
	maybeIn := map[*ir.Block]bool{}
	maybeOut := map[*ir.Block]bool{}
	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			in := false
			for _, p := range b.Preds {
				if maybeOut[p] {
					in = true
					break
				}
			}
			out := in || blockDefines(b, slot)
			if in != maybeIn[b] || out != maybeOut[b] {
				maybeIn[b], maybeOut[b] = in, out
				changed = true
			}
		}
	}
	for _, b := range fn.Blocks {
		def := maybeIn[b]
		for _, ins := range b.Instrs {
			if popReadSlot(ins, spAt(tracked, ins)) == slot && def {
				return false
			}
			if _, isDef, _, _ := slotAccess(ins, slot); isDef {
				def = true
			}
		}
	}

	// Read-before-def on some path means the value must start at 0 like the
	// stack slot; emit an explicit zero definition in an entry prologue.
	needsInit := false
	for _, b := range fn.Blocks {
		def := definedIn[b]
		for _, ins := range b.Instrs {
			use, isDef, _, _ := slotAccess(ins, slot)
			if use && !def {
				needsInit = true
			}
			if isDef {
				def = true
			}
		}
	}

	// Give every def its own register so the value flow is stable while the
	// merge registers are resolved.
	defReg := map[ir.Instr]*ir.Reg{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if _, def, _, _ := slotAccess(ins, slot); def {
				defReg[ins] = fn.NewReg("slot")
			}
		}
	}
	outReg := func(b *ir.Block, in *ir.Reg) *ir.Reg {
		cur := in
		for _, ins := range b.Instrs {
			if r, ok := defReg[ins]; ok {
				cur = r
			}
		}
		return cur
	}

	regIn := map[*ir.Block]*ir.Reg{}
	regOut := map[*ir.Block]*ir.Reg{}
	merge := map[*ir.Block]*ir.Reg{}
	if needsInit {
		// A promoted slot read before any write must not inherit stale register
		// contents (registers persist across ticks/programs). Define it to 0 in
		// a fresh prologue block executed once on program entry, so a loop back
		// to the original entry does not re-zero it.
		initReg := fn.NewReg("slotinit")
		if *prologue == nil {
			nb := fn.NewBlock()
			nb.Term = &ir.Jmp{Target: entry}
			*prologue = nb
		}
		(*prologue).Instrs = append((*prologue).Instrs, &ir.Assign{Dst: initReg, Src: &ir.Const{V: 0}})
		regIn[entry] = initReg
	}
	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			var in *ir.Reg
			switch {
			case b == entry:
				in = regIn[b]
			case len(b.Preds) == 0:
				in = nil
			default:
				first, same := regOut[b.Preds[0]], true
				for _, p := range b.Preds[1:] {
					if regOut[p] != first {
						same = false
						break
					}
				}
				if same {
					in = first
				} else if merge[b] != nil {
					in = merge[b]
				} else {
					in = fn.NewReg("slot")
					merge[b] = in
					changed = true
				}
			}
			if in != regIn[b] {
				regIn[b] = in
				changed = true
			}
			out := outReg(b, in)
			if out != regOut[b] {
				regOut[b] = out
				changed = true
			}
		}
	}

	// Rewrite accesses to use/define registers.
	for _, b := range fn.Blocks {
		cur := regIn[b]
		out := make([]ir.Instr, 0, len(b.Instrs))
		for _, ins := range b.Instrs {
			use, def, dst, val := slotAccess(ins, slot)
			switch {
			case use && cur != nil:
				if cur != dst {
					out = append(out, &ir.Assign{Dst: dst, Src: cur})
				}
			case use:
				// No reaching definition (should not happen with the must
				// analysis); keep the load so the IR stays valid.
				out = append(out, ins)
				cur = dst
			case def:
				out = append(out, &ir.Assign{Dst: defReg[ins], Src: val})
				cur = defReg[ins]
			default:
				out = append(out, ins)
			}
		}
		b.Instrs = out
	}

	// Write each merge register from its predecessors.
	for _, b := range fn.Blocks {
		rm := merge[b]
		if rm == nil {
			continue
		}
		for _, p := range b.Preds {
			if src := regOut[p]; src != nil && src != rm {
				p.Instrs = append(p.Instrs, &ir.Assign{Dst: rm, Src: src})
			}
		}
	}
	return true
}

// blockDefines reports whether b writes slot at least once (a straight-line
// block then has the slot defined at its exit).
func blockDefines(b *ir.Block, slot int) bool {
	for _, ins := range b.Instrs {
		if _, def, _, _ := slotAccess(ins, slot); def {
			return true
		}
	}
	return false
}
