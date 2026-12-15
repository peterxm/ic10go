package opt

import (
	"strconv"

	"ic10go/internal/builtin"
	"ic10go/internal/ir"
)

// SplitSetup moves one-time setup instructions out of fn into a new function.
//
// A "setup" instruction is a device write whose operands are all compile-time
// constants and that runs once before the first loop (its block is not inside a
// loop and dominates a loop header). Device state persists, so such writes only
// need to run once; hoisting them into a separate loader lets the runtime stay
// inside the line budget.
//
// It also hoists a constant device write from *inside* a loop when the write runs
// on every iteration of every loop that contains it and the device has no other
// writer anywhere. Re-asserting the same constant every tick is normally
// redundant (device state persists), and those repetitions are what push state
// machines over the per-tick instruction budget. Two cases are deliberately left
// alone:
//
//   - a write in a conditional arm (a state machine's `if mode == 0 { d0.On = 1 }`):
//     leaving the loop would stop re-asserting the value when that state is
//     entered again, so only writes that run on every iteration qualify;
//   - a device that some other instruction also writes: the loader runs before
//     the runtime, so hoisting part of a device's writes would reorder them.
//
// Moving a pre-loop write is semantically a no-op (it happened once either way,
// in the same order), so the caller may do that whenever a loader exists for
// another reason. Moving an in-loop write *changes how often the device is
// written*, so it only happens when hoistInLoop is set -- the explicit
// `--extract-setup` -- because a device may deliberately act on each write.
//
// It returns the setup function, or nil when nothing is hoistable. The caller
// generates the two functions separately (the loader runs once, then the
// runtime replaces it).
func SplitSetup(fn *ir.Function, hoistInLoop bool) *ir.Function {
	fn.BuildCFG()
	succs := ir.Successors(fn)
	preds := ir.Preds(fn)
	dom := ir.Dominators(fn)
	loops := findLoops(fn, succs, dom, preds)
	inLoop := map[*ir.Block]bool{}
	for _, lp := range loops {
		inLoop[lp.header] = true
		for blk := range lp.blocks {
			inLoop[blk] = true
		}
	}

	// A block is pre-loop when it is not inside a loop and dominates a loop
	// header: every path that reaches the loop runs it exactly once.
	preLoop := map[*ir.Block]bool{}
	for _, blk := range fn.Blocks {
		if inLoop[blk] {
			continue
		}
		for _, lp := range loops {
			if dom[lp.header][blk] {
				preLoop[blk] = true
				break
			}
		}
	}

	// A block runs on every iteration of a loop when it dominates each of the
	// loop's latches (the blocks whose back edge returns to the header).
	everyIteration := map[*ir.Block]bool{}
	for _, blk := range fn.Blocks {
		if !inLoop[blk] {
			continue
		}
		ok := true
		for _, lp := range loops {
			if !lp.blocks[blk] {
				continue
			}
			latches := 0
			for _, src := range fn.Blocks {
				for _, succ := range succs[src] {
					if succ != lp.header || !dom[src][lp.header] {
						continue
					}
					latches++
					if !dom[src][blk] {
						ok = false
					}
				}
			}
			if latches == 0 {
				ok = false
			}
		}
		everyIteration[blk] = ok
	}

	// Collect every device access, including built-ins (isSet/get/put/...)
	// and runtime-selected devices, so ordering and barrier checks do not miss
	// accesses the raw IR instruction types do not name.
	type access struct {
		ins    ir.Instr
		b      *ir.Block
		idx    int
		dev    string
		read   bool
		write  bool
		known  bool
		device bool
	}
	var accesses []access
	unknownWrite := false
	unknownReadInLoop := false
	byInstr := map[ir.Instr]access{}
	for _, blk := range fn.Blocks {
		for idx, ins := range blk.Instrs {
			dev, read, write, known, device := classifyDeviceAccess(ins)
			if !device {
				continue
			}
			a := access{ins: ins, b: blk, idx: idx, dev: dev, read: read, write: write, known: known, device: device}
			accesses = append(accesses, a)
			byInstr[ins] = a
			if write && !known {
				unknownWrite = true
			}
			if read && !known && inLoop[blk] {
				unknownReadInLoop = true
			}
		}
	}

	// How each device is written across the whole function: an in-loop hoist is
	// only safe when every write of that device is hoistable too.
	writes := map[string]int{}
	for _, a := range accesses {
		if a.write && a.known {
			writes[a.dev]++
		}
	}
	preliminary := map[ir.Instr]bool{}
	for _, blk := range fn.Blocks {
		for idx, ins := range blk.Instrs {
			if !isSetupWrite(ins) {
				continue
			}
			a, ok := byInstr[ins]
			if !ok || !a.known {
				continue
			}
			if preLoop[blk] {
				preliminary[ins] = true
				continue
			}
			if everyIteration[blk] && hoistInLoop {
				preliminary[ins] = true
				_ = idx
			}
		}
	}

	// Reads inside a loop: an in-loop write must not be hoisted past them.
	readInLoop := map[string]bool{}
	for _, a := range accesses {
		if a.read && a.known && inLoop[a.b] {
			readInLoop[a.dev] = true
		}
	}

	// Group candidates by device and apply the safety rules.
	candidates := map[ir.Instr]bool{}
	byDev := map[string][]ir.Instr{}
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			if !preliminary[ins] {
				continue
			}
			a := byInstr[ins]
			byDev[a.dev] = append(byDev[a.dev], ins)
		}
	}
	for dev, list := range byDev {
		// Restrict in-loop candidates: all writes to this device must be
		// hoistable, the loop must not read it, and no runtime-selected writer
		// may target it.
		var chosen []ir.Instr
		for _, ins := range list {
			a := byInstr[ins]
			if preLoop[a.b] {
				if unknownWrite {
					continue
				}
				chosen = append(chosen, ins)
				continue
			}
			if !hoistInLoop || unknownWrite || unknownReadInLoop {
				continue
			}
			if !readInLoop[dev] && writes[dev] == len(list) {
				chosen = append(chosen, ins)
			}
		}
		if len(chosen) == 0 {
			continue
		}
		// All candidates for one device must be ordered by dominance (or within
		// one block by index); otherwise their loader order is ambiguous.
		comparable := true
		for i := 0; i < len(chosen) && comparable; i++ {
			ai := byInstr[chosen[i]]
			for j := i + 1; j < len(chosen); j++ {
				aj := byInstr[chosen[j]]
				if ai.b == aj.b {
					continue
				}
				if !dom[aj.b][ai.b] && !dom[ai.b][aj.b] {
					comparable = false
					break
				}
			}
		}
		if !comparable {
			continue
		}
		// Every non-candidate access to this device must happen after the write
		// (in the same block after it, or in a block dominated by the write's
		// block). Anything that could run before the hoisted write in the
		// original program would be reordered by the loader.
		for _, ins := range chosen {
			ai := byInstr[ins]
			safe := true
			for _, aj := range accesses {
				if aj.dev != dev || aj.ins == ins {
					continue
				}
				// Other candidates for this device are emitted in the same
				// dominance order, so they preserve their relative order.
				if byInstr[aj.ins].dev == dev && preliminary[aj.ins] && containsInstr(chosen, aj.ins) {
					continue
				}
				if aj.b == ai.b {
					if aj.idx <= ai.idx {
						safe = false
						break
					}
					continue
				}
				if !dom[aj.b][ai.b] {
					safe = false
					break
				}
			}
			if !safe {
				// Drop the whole device group if one write is not safe: a
				// partial hoist could still reorder relative to the kept one.
				chosen = nil
				break
			}
		}
		for _, ins := range chosen {
			candidates[ins] = true
		}
	}

	setup := ir.NewBuilder("__setup")
	moved := 0
	order := reversePostorder(fn)
	seenBlock := map[*ir.Block]bool{}
	for _, blk := range order {
		seenBlock[blk] = true
	}
	for _, blk := range fn.Blocks {
		if !seenBlock[blk] {
			order = append(order, blk)
		}
	}
	for _, blk := range order {
		kept := make([]ir.Instr, 0, len(blk.Instrs))
		for _, ins := range blk.Instrs {
			if candidates[ins] {
				setup.Emit(ins)
				moved++
				continue
			}
			kept = append(kept, ins)
		}
		blk.Instrs = kept
	}
	if moved == 0 {
		return nil
	}
	setup.SetTerm(&ir.Ret{})
	return setup.Fn()
}

func containsInstr(list []ir.Instr, ins ir.Instr) bool {
	for _, x := range list {
		if x == ins {
			return true
		}
	}
	return false
}

// classifyDeviceAccess reports whether ins reads or writes a device and names
// the device. The final result says whether the instruction is a device access
// at all (stack-only push/pop/peek/poke and chip housing db accesses are not).
func classifyDeviceAccess(ins ir.Instr) (dev string, read, write, known, isDevice bool) {
	switch x := ins.(type) {
	case *ir.Load:
		return "d:" + x.Dev, true, false, true, true
	case *ir.LoadSlot:
		if x.DevPtr != nil || x.Dev == "" {
			return "", true, false, false, true
		}
		return "d:" + x.Dev, true, false, true, true
	case *ir.LoadDyn:
		if x.DevPtr != nil || x.Dev == "" {
			if x.DevID != nil {
				if id, ok := constKey(x.DevID); ok {
					return "id:" + id, true, false, true, true
				}
			}
			return "", true, false, false, true
		}
		return "d:" + x.Dev, true, false, true, true
	case *ir.Store:
		return "d:" + x.Dev, false, true, true, true
	case *ir.StoreSlot:
		if x.DevPtr != nil || x.Dev == "" {
			return "", false, true, false, true
		}
		return "d:" + x.Dev, false, true, true, true
	case *ir.StoreDyn:
		if x.DevPtr != nil || x.Dev == "" {
			if x.DevID != nil {
				if id, ok := constKey(x.DevID); ok {
					return "id:" + id, false, true, true, true
				}
			}
			return "", false, true, false, true
		}
		return "d:" + x.Dev, false, true, true, true
	case *ir.Batch:
		switch x.Kind {
		case ir.BatchLoad, ir.BatchLoadName, ir.BatchLoadSlot, ir.BatchLoadNameSlot:
			if devKey, nameKey, ok := batchKeys(x); ok {
				return "b:" + devKey + "/" + nameKey, true, false, true, true
			}
			return "", true, false, false, true
		case ir.BatchStore, ir.BatchStoreName, ir.BatchStoreSlot:
			if devKey, nameKey, ok := batchKeys(x); ok {
				return "b:" + devKey + "/" + nameKey, false, true, true, true
			}
			return "", false, true, false, true
		}
	case *ir.Builtin:
		sem := builtin.SemOf(x.Name)
		if !sem.ReadsDev && !sem.WritesDev {
			return "", false, false, false, false
		}
		if x.Name == "push" || x.Name == "pop" || x.Name == "peek" || x.Name == "poke" {
			return "", false, false, false, false
		}
		if x.Name == "get" || x.Name == "put" {
			if len(x.Args) >= 1 {
				if d, ok := x.Args[0].(*ir.Device); ok {
					if d.Name == "db" {
						return "", false, false, false, false
					}
					return "d:" + d.Name, x.Name == "get", x.Name == "put", true, true
				}
			}
			return "", x.Name == "get", x.Name == "put", false, true
		}
		if sem.DeviceArg >= 0 && sem.DeviceArg < len(x.Args) {
			if d, ok := x.Args[sem.DeviceArg].(*ir.Device); ok {
				if d.Name == "db" {
					return "", sem.ReadsDev, sem.WritesDev, false, false
				}
				return "d:" + d.Name, sem.ReadsDev, sem.WritesDev, true, true
			}
		}
		return "", sem.ReadsDev, sem.WritesDev, false, true
	}
	return "", false, false, false, false
}

func batchKeys(x *ir.Batch) (dev, name string, ok bool) {
	dev, ok1 := constKey(x.Device)
	name, ok2 := constKey(x.Name)
	if !ok1 || !ok2 {
		return "", "", false
	}
	return dev, name, true
}

// isSetupWrite reports whether ins is a device write with all-constant operands.
func isSetupWrite(ins ir.Instr) bool {
	switch x := ins.(type) {
	case *ir.Store:
		return constValue(x.Src)
	case *ir.StoreSlot:
		return x.DevPtr == nil && constValue(x.Index) && constValue(x.Src)
	case *ir.StoreDyn:
		return x.DevPtr == nil && constValue(x.DevID) && constValue(x.Logic) && constValue(x.Src)
	case *ir.Batch:
		switch x.Kind {
		case ir.BatchStore, ir.BatchStoreName, ir.BatchStoreSlot:
			return constValue(x.Device) && constValue(x.Name) && constValue(x.Slot) && constValue(x.Src)
		}
	}
	return false
}

// deviceOfWrite names the device a write addresses, or reports that this is not
// a device write. The name is an identity key for "does anything else write this
// device", so two instructions addressing the same device must agree; a
// runtime-selected device (a register) is not nameable.
func deviceOfWrite(ins ir.Instr) (string, bool) {
	switch x := ins.(type) {
	case *ir.Store:
		return "d:" + x.Dev, true
	case *ir.StoreSlot:
		if x.DevPtr != nil {
			return "", false
		}
		return "d:" + x.Dev, true
	case *ir.StoreDyn:
		if x.DevPtr != nil {
			return "", false
		}
		if x.Dev != "" {
			return "d:" + x.Dev, true
		}
		if id, ok := constKey(x.DevID); ok {
			return "id:" + id, true
		}
		return "", false
	case *ir.Batch:
		switch x.Kind {
		case ir.BatchStore, ir.BatchStoreName, ir.BatchStoreSlot:
			dev, ok1 := constKey(x.Device)
			name, ok2 := constKey(x.Name)
			if !ok1 || !ok2 {
				return "", false
			}
			return "b:" + dev + "/" + name, true
		}
	}
	return "", false
}

// deviceKey is deviceOfWrite for a write we already know is one.
func deviceKey(ins ir.Instr) string {
	d, _ := deviceOfWrite(ins)
	return d
}

// deviceOfRead names the device a load addresses, using the same identity keys
// as deviceOfWrite so the two sets can be compared.
func deviceOfRead(ins ir.Instr) (string, bool) {
	switch x := ins.(type) {
	case *ir.Load:
		return "d:" + x.Dev, true
	case *ir.LoadSlot:
		if x.DevPtr != nil {
			return "", false
		}
		return "d:" + x.Dev, true
	case *ir.LoadDyn:
		if x.DevPtr != nil {
			return "", false
		}
		if x.Dev != "" {
			return "d:" + x.Dev, true
		}
		if id, ok := constKey(x.DevID); ok {
			return "id:" + id, true
		}
		return "", false
	case *ir.Batch:
		switch x.Kind {
		case ir.BatchLoad, ir.BatchLoadName, ir.BatchLoadSlot, ir.BatchLoadNameSlot:
			dev, ok1 := constKey(x.Device)
			name, ok2 := constKey(x.Name)
			if !ok1 || !ok2 {
				return "", false
			}
			return "b:" + dev + "/" + name, true
		}
	}
	return "", false
}

// constKey renders a constant operand as text, so two identical constants
// compare equal. A non-constant (nil is the "absent" operand) reports false.
func constKey(v ir.Value) (string, bool) {
	if v == nil {
		return "", false
	}
	c, ok := v.(*ir.Const)
	if !ok {
		return "", false
	}
	switch {
	case c.Raw != "":
		return "raw:" + c.Raw, true
	case c.Special != "":
		return "sp:" + c.Special, true
	default:
		return "num:" + strconv.FormatFloat(c.V, 'g', -1, 64), true
	}
}

func constValue(v ir.Value) bool {
	if v == nil {
		return true
	}
	_, ok := v.(*ir.Const)
	return ok
}
