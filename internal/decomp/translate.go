package decomp

import (
	"fmt"
	"strconv"
	"strings"

	"ic10go/internal/ic10asm"
)

var binOps = map[string]string{
	"add": "+", "sub": "-", "mul": "*", "div": "/", "mod": "%",
	"and": "&", "or": "|", "xor": "^", "sll": "<<", "sra": ">>",
}

var cmpOps = map[string]string{
	"seq": "==", "sne": "!=", "slt": "<", "sle": "<=", "sgt": ">", "sge": ">=",
}

var branchCmpOps = map[string]string{
	"eq": "==", "ne": "!=", "lt": "<", "le": "<=", "gt": ">", "ge": ">=",
}

var unCmpZero = map[string]string{
	"seqz": "== 0", "snez": "!= 0", "sltz": "< 0",
	"slez": "<= 0", "sgtz": "> 0", "sgez": ">= 0",
}

var branchUnCmpZero = map[string]string{
	"eqz": "== 0", "nez": "!= 0", "ltz": "< 0",
	"lez": "<= 0", "gtz": "> 0", "gez": ">= 0",
}

var mathFuncs = map[string]bool{
	"abs": true, "sgn": true, "sqrt": true, "exp": true, "log": true,
	"floor": true, "ceil": true, "round": true, "trunc": true,
	"sin": true, "cos": true, "tan": true, "asin": true, "acos": true, "atan": true,
	"pow": true, "atan2": true, "min": true, "max": true,
	"sla": true, "srl": true, "rol": true, "ror": true,
	"clamp": true, "lerp": true, "ext": true, "ins": true,
}

var modeNames = []string{"Average", "Sum", "Minimum", "Maximum", "Count"}

func (d *decompiler) a(l icLine, i int) string { return d.operand(l.args[i]) }

func (d *decompiler) assignDst(dstArg, expr string) string {
	dst := d.resolve(dstArg)
	if derefs, base, ok := ic10asm.IndirectParts(dst); ok {
		// `setIreg` takes an expression whose value is the target index, so the
		// pointer chain nests one level less than the read form: `rrN` is
		// setIreg(rN, v), `rrrN` is setIreg(ireg(rN), v).
		tmp := d.newTmp()
		ptr := base
		for j := 1; j < derefs; j++ {
			ptr = "ireg(" + ptr + ")"
		}
		return fmt.Sprintf("%s := %s; setIreg(%s, %s)", tmp, expr, ptr, tmp)
	}
	if d.bankReg(dst) {
		// A register the program also writes through a runtime pointer must
		// stay physical, or the two views would diverge.
		i, _ := bankRegIndex(dst)
		return fmt.Sprintf("setIreg(%d, %s)", i, expr)
	}
	op := " = "
	if isDirectReg(dst) && !d.declared[dst] {
		op = " := "
		d.declared[dst] = true
	}
	return dst + op + expr
}

func (d *decompiler) translate(l icLine) []string {
	// Reject instructions whose operand count does not match the native
	// signature before any case indexes l.args, so a malformed line becomes a
	// warning instead of a panic.
	if n, ok := arity(l.op); ok && len(l.args) != n {
		return d.malformed(l)
	}
	if !d.validOperands(l) {
		return d.invalid(l)
	}
	// A value operand the compiler does not know is emitted through raw(); warn
	// so a typo is still visible.
	for range d.unknownValueOperands(l) {
		d.warnings = append(d.warnings, Warning{Line: l.num, Text: "unknown operand (emitted via raw): " + l.raw})
	}
	switch l.op {
	case "move":
		// A constant stored into the return-address register is a manual
		// subroutine return target, so reference the label (the code generator
		// resolves it to the recompiled line) instead of the original line
		// number.
		if d.resolve(l.args[0]) == "ra" {
			if t, ok := d.absolute(l, 1); ok {
				if _, hasLabel := d.labelAt[t]; hasLabel {
					return []string{"ra = " + d.labelOf(t)}
				}
			}
		}
		return []string{d.assignDst(l.args[0], d.a(l, 1))}
	case "l":
		if d.isDynLogic(l.args[2]) {
			if reg, ok := d.deviceRegArg(l.args[1]); ok {
				return []string{d.assignDst(l.args[0], fmt.Sprintf("readDev(%s, %s)", reg, d.a(l, 2)))}
			}
			if reg, ok := d.deviceIDArg(l.args[1]); ok {
				return []string{d.assignDst(l.args[0], fmt.Sprintf("readById(%s, %s)", reg, d.a(l, 2)))}
			}
			return []string{d.assignDst(l.args[0], fmt.Sprintf("read(%s, %s)", d.resolve(l.args[1]), d.a(l, 2)))}
		}
		return []string{d.assignDst(l.args[0], d.deviceRead(l.args[1], l.args[2]))}
	case "lr":
		if reg, ok := d.deviceRegArg(l.args[1]); ok {
			return []string{d.assignDst(l.args[0], fmt.Sprintf("readReagent(%s, %s, %s)",
				reg, reagentMode(l.args[2]), d.a(l, 3)))}
		}
		if reg, ok := d.deviceIDArg(l.args[1]); ok {
			return []string{d.assignDst(l.args[0], fmt.Sprintf("readReagentById(%s, %s, %s)",
				reg, reagentMode(l.args[2]), d.a(l, 3)))}
		}
		return []string{d.assignDst(l.args[0], fmt.Sprintf("readReagent(%s, %s, %s)",
			d.resolve(l.args[1]), reagentMode(l.args[2]), d.a(l, 3)))}
	case "s":
		if d.isDynLogic(l.args[1]) {
			if reg, ok := d.deviceRegArg(l.args[0]); ok {
				return []string{fmt.Sprintf("writeDev(%s, %s, %s)", reg, d.a(l, 1), d.a(l, 2))}
			}
			if reg, ok := d.deviceIDArg(l.args[0]); ok {
				return []string{fmt.Sprintf("writeById(%s, %s, %s)", reg, d.a(l, 1), d.a(l, 2))}
			}
			return []string{fmt.Sprintf("write(%s, %s, %s)", d.resolve(l.args[0]), d.a(l, 1), d.a(l, 2))}
		}
		return []string{d.deviceWrite(l.args[0], l.args[1], d.a(l, 2))}
	case "ld":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("readById(%s, %s)", d.a(l, 1), d.logicArg(l, 2)))}
	case "sd":
		return []string{fmt.Sprintf("writeById(%s, %s, %s)", d.a(l, 0), d.logicArg(l, 1), d.a(l, 2))}
	case "ls":
		if reg, ok := d.deviceRegArg(l.args[1]); ok {
			return []string{d.assignDst(l.args[0], fmt.Sprintf("readDevSlot(%s, %s, %s)", reg, d.a(l, 2), l.args[3]))}
		}
		if _, ok := d.deviceIDArg(l.args[1]); ok {
			// `ls r? rN i slt` (slot by ReferenceId).
			return []string{d.assignDst(l.args[0], fmt.Sprintf("readByIdSlot(%s, %s, %s)", d.a(l, 1), d.a(l, 2), l.args[3]))}
		}
		dst := d.assignDst(l.args[0], fmt.Sprintf("%s.slot[%s].%s", d.resolve(l.args[1]), d.a(l, 2), l.args[3]))
		return []string{dst}
	case "ss":
		if reg, ok := d.deviceRegArg(l.args[0]); ok {
			return []string{fmt.Sprintf("writeDevSlot(%s, %s, %s, %s)", reg, d.a(l, 1), l.args[2], d.a(l, 3))}
		}
		if _, ok := d.deviceIDArg(l.args[0]); ok {
			// `ss rN i slt r?` (slot by ReferenceId).
			return []string{fmt.Sprintf("writeByIdSlot(%s, %s, %s, %s)", d.a(l, 0), d.a(l, 1), l.args[2], d.a(l, 3))}
		}
		return []string{fmt.Sprintf("%s.slot[%s].%s = %s", d.resolve(l.args[0]), d.a(l, 1), l.args[2], d.a(l, 3))}
	case "lb", "lbn", "lbs", "lbns":
		return []string{d.assignDst(l.args[0], d.batchLoad(l))}
	case "sb", "sbn", "sbs":
		return []string{d.batchStore(l)}
	case "yield":
		return []string{"yield()"}
	case "sleep":
		return []string{"sleep(" + d.a(l, 0) + ")"}
	case "hcf":
		return []string{"hcf()"}
	case "push":
		return []string{"push(" + d.a(l, 0) + ")"}
	case "pop":
		return []string{d.assignDst(l.args[0], "pop()")}
	case "peek":
		return []string{d.assignDst(l.args[0], "peek()")}
	case "poke":
		return []string{fmt.Sprintf("poke(%s, %s)", d.a(l, 0), d.a(l, 1))}
	case "sdse":
		dev, ok := d.deviceArgExpr(l.args[1])
		if !ok {
			return d.unsupported(l)
		}
		return []string{d.assignDst(l.args[0], "isSet("+dev+")")}
	case "sdns":
		dev, ok := d.deviceArgExpr(l.args[1])
		if !ok {
			return d.unsupported(l)
		}
		return []string{d.assignDst(l.args[0], "isUnset("+dev+")")}
	case "rmap":
		dev, ok := d.deviceArgExpr(l.args[1])
		if !ok {
			return d.unsupported(l)
		}
		return []string{d.assignDst(l.args[0], fmt.Sprintf("rmap(%s, %s)", dev, d.a(l, 2)))}
	case "get":
		if isPortOperand(d.resolve(l.args[1])) {
			return []string{d.assignDst(l.args[0], fmt.Sprintf("get(%s, %s)", d.resolve(l.args[1]), d.a(l, 2)))}
		}
		return []string{d.assignDst(l.args[0], fmt.Sprintf("getd(%s, %s)", d.a(l, 1), d.a(l, 2)))}
	case "put":
		if isPortOperand(d.resolve(l.args[0])) {
			return []string{fmt.Sprintf("put(%s, %s, %s)", d.resolve(l.args[0]), d.a(l, 1), d.a(l, 2))}
		}
		return []string{fmt.Sprintf("putd(%s, %s, %s)", d.a(l, 0), d.a(l, 1), d.a(l, 2))}
	case "getd":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("getd(%s, %s)", d.a(l, 1), d.a(l, 2)))}
	case "putd":
		return []string{fmt.Sprintf("putd(%s, %s, %s)", d.a(l, 0), d.a(l, 1), d.a(l, 2))}
	case "clr":
		dev, ok := d.deviceArgExpr(l.args[0])
		if !ok {
			return d.unsupported(l)
		}
		return []string{"clr(" + dev + ")"}
	case "clrd":
		return []string{"clrById(" + d.a(l, 0) + ")"}
	case "select":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("(%s != 0 ? %s : %s)", d.a(l, 1), d.a(l, 2), d.a(l, 3)))}
	case "not":
		return []string{d.assignDst(l.args[0], "~"+d.a(l, 1))}
	case "nor":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("logicalNor(%s, %s)", d.a(l, 1), d.a(l, 2)))}
	}

	if op, ok := binOps[l.op]; ok {
		return []string{d.assignDst(l.args[0], fmt.Sprintf("(%s %s %s)", d.a(l, 1), op, d.a(l, 2)))}
	}
	if op, ok := cmpOps[l.op]; ok {
		return []string{d.assignDst(l.args[0], fmt.Sprintf("(%s %s %s)", d.a(l, 1), op, d.a(l, 2)))}
	}
	if op, ok := unCmpZero[l.op]; ok {
		return []string{d.assignDst(l.args[0], fmt.Sprintf("(%s %s)", d.a(l, 1), op))}
	}
	switch l.op {
	case "snan":
		return []string{d.assignDst(l.args[0], "isNaN("+d.a(l, 1)+")")}
	case "snanz":
		return []string{d.assignDst(l.args[0], "!isNaN("+d.a(l, 1)+")")}
	case "sap":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("approx(%s, %s, %s)", d.a(l, 1), d.a(l, 2), d.a(l, 3)))}
	case "sna":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("!approx(%s, %s, %s)", d.a(l, 1), d.a(l, 2), d.a(l, 3)))}
	case "sapz":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("approxZero(%s, %s)", d.a(l, 1), d.a(l, 2)))}
	case "snaz":
		return []string{d.assignDst(l.args[0], fmt.Sprintf("!approxZero(%s, %s)", d.a(l, 1), d.a(l, 2)))}
	case "rand":
		return []string{d.assignDst(l.args[0], "rand()")}
	}
	if mathFuncs[l.op] {
		return []string{d.assignDst(l.args[0], l.op+"("+d.argList(l, 1)+")")}
	}

	// Control flow.
	switch l.op {
	case "j":
		if d.resolve(l.args[0]) == "ra" {
			return []string{"ret"}
		}
		if !d.jumpTargetOK(l) {
			return d.unsupported(l)
		}
		return []string{d.jumpStatement(l, 0, false)}
	case "jal":
		// A computed call (jal rX) has no .icg form: jump(expr) drops the link.
		if _, ok := d.jumpTarget(l); !ok {
			return d.unsupported(l)
		}
		return []string{d.jumpStatement(l, 0, true)}
	case "jr":
		// Constant offsets are plain relative gotos; a register offset becomes
		// jumpRel(expr), preserving the relative form instead of using the
		// absolute jump(expr).
		return []string{d.jumpStatement(l, 0, false)}
	}

	if cond, relative, withRA, ok := ic10asm.BranchInfo(l.op); ok {
		if !d.jumpTargetOK(l) {
			return d.unsupported(l)
		}
		// A computed relative branch is rendered by jumpStatement with jumpRel;
		// a relative computed call still has no representation that keeps ra.
		if relative && withRA {
			if _, ok := d.jumpTarget(l); !ok {
				return d.unsupported(l)
			}
		}
		// A computed `-al` branch (b<cond>al ... rX) is a computed call, which
		// .icg cannot express without dropping the link.
		if withRA {
			if _, ok := d.jumpTarget(l); !ok {
				return d.unsupported(l)
			}
		}
		expr, ok := d.branchExpr(cond, l)
		if !ok {
			return d.unsupported(l)
		}
		stmt := d.jumpStatement(l, ic10asm.TargetIndex(cond), withRA)
		return []string{fmt.Sprintf("if %s { %s }", expr, stmt)}
	}

	return d.unsupported(l)
}

// jumpStatement renders the jump performed by an instruction: a label goto/call
// for constant targets, or a computed jump(expr) for register targets.
func (d *decompiler) jumpStatement(l icLine, idx int, withRA bool) string {
	_, relative, _, _ := ic10asm.BranchInfo(l.op)
	if l.op == "jr" {
		relative = true
	}
	if relative {
		if off, err := strconv.Atoi(d.resolve(l.args[idx])); err == nil {
			line := l.num + off
			if withRA {
				return "call " + d.labelOf(line)
			}
			return "goto " + d.labelOf(line)
		}
		if withRA {
			return "jump(" + d.operand(l.args[idx]) + ")"
		}
		return "jumpRel(" + d.operand(l.args[idx]) + ")"
	} else if t, ok := d.absolute(l, idx); ok {
		if withRA {
			return "call " + d.labelOf(t)
		}
		return "goto " + d.labelOf(t)
	}
	return "jump(" + d.operand(l.args[idx]) + ")"
}

func (d *decompiler) argList(l icLine, start int) string {
	parts := make([]string, 0, len(l.args)-start)
	for i := start; i < len(l.args); i++ {
		parts = append(parts, d.operand(l.args[i]))
	}
	return strings.Join(parts, ", ")
}

func (d *decompiler) targetLabel(l icLine, idx int) string {
	if t, ok := d.jumpTarget(l); ok {
		return d.labelOf(t)
	}
	if len(l.args) > idx {
		return d.resolve(l.args[idx])
	}
	return "?"
}

func (d *decompiler) branchExpr(cond string, l icLine) (string, bool) {
	if !d.validOperands(l) {
		return "", false
	}
	argc := len(l.args)
	if op, ok := branchCmpOps[cond]; ok {
		if argc < 2 {
			return "", false
		}
		return fmt.Sprintf("%s %s %s", d.a(l, 0), op, d.a(l, 1)), true
	}
	if op, ok := branchUnCmpZero[cond]; ok {
		if argc < 1 {
			return "", false
		}
		return fmt.Sprintf("%s %s", d.a(l, 0), op), true
	}
	switch cond {
	case "nan":
		if argc < 1 {
			return "", false
		}
		return "isNaN(" + d.a(l, 0) + ")", true
	case "ap":
		if argc < 3 {
			return "", false
		}
		return fmt.Sprintf("approx(%s, %s, %s)", d.a(l, 0), d.a(l, 1), d.a(l, 2)), true
	case "na":
		if argc < 3 {
			return "", false
		}
		return fmt.Sprintf("!approx(%s, %s, %s)", d.a(l, 0), d.a(l, 1), d.a(l, 2)), true
	case "apz":
		if argc < 2 {
			return "", false
		}
		return fmt.Sprintf("approxZero(%s, %s)", d.a(l, 0), d.a(l, 1)), true
	case "naz":
		if argc < 2 {
			return "", false
		}
		return fmt.Sprintf("!approxZero(%s, %s)", d.a(l, 0), d.a(l, 1)), true
	case "dns":
		if argc < 1 {
			return "", false
		}
		dev, ok := d.deviceArgExpr(l.args[0])
		if !ok {
			return "", false
		}
		return "isUnset(" + dev + ")", true
	case "dse":
		if argc < 1 {
			return "", false
		}
		dev, ok := d.deviceArgExpr(l.args[0])
		if !ok {
			return "", false
		}
		return "isSet(" + dev + ")", true
	case "dnvl":
		if argc < 2 {
			return "", false
		}
		return fmt.Sprintf("!isLoadValid(%s, %q)", d.resolve(l.args[0]), l.args[1]), true
	case "dvl":
		if argc < 2 {
			return "", false
		}
		return fmt.Sprintf("isLoadValid(%s, %q)", d.resolve(l.args[0]), l.args[1]), true
	case "dnvs":
		if argc < 2 {
			return "", false
		}
		return fmt.Sprintf("!isStoreValid(%s, %q)", d.resolve(l.args[0]), l.args[1]), true
	case "dvs":
		if argc < 2 {
			return "", false
		}
		return fmt.Sprintf("isStoreValid(%s, %q)", d.resolve(l.args[0]), l.args[1]), true
	}
	return "", false
}

// isDynLogic reports whether a logic type operand is a runtime value (a
// register or number) rather than a logic type name.
func (d *decompiler) isDynLogic(s string) bool {
	s = d.resolve(s)
	if isReg(s) || isIndirect(s) {
		return true
	}
	_, err := strconv.Atoi(s)
	return err == nil
}

// logicArg renders an `ld`/`sd` logic operand. readById/writeById take the
// LogicType.<name> enum for a static logic type, while a register or number is
// a dynamic logic value and is passed through unchanged. The raw operand may
// already carry the LogicType. prefix (older disassembly) or be a bare name, so
// normalise both to the prefixed form.
func (d *decompiler) logicArg(l icLine, i int) string {
	if d.isDynLogic(l.args[i]) {
		return d.a(l, i)
	}
	arg := d.a(l, i)
	if strings.HasPrefix(arg, "LogicType.") {
		return arg
	}
	return "LogicType." + arg
}

// deviceRegArg recognises an IC10 device-register operand (dr15, drr0) and
// returns the .icg expression for the register that holds the port index.
func (d *decompiler) deviceRegArg(devArg string) (string, bool) {
	dev := d.resolve(devArg)
	if len(dev) >= 3 && dev[0] == 'd' && dev[1] == 'r' {
		return d.operand(dev[1:]), true
	}
	return "", false
}

// deviceIDArg recognises an IC10 device operand that is a register holding a
// ReferenceId (rN / rrN, i.e. not a d?/db port or a drN port register) and
// returns the .icg expression for that register.
func (d *decompiler) deviceIDArg(devArg string) (string, bool) {
	dev := d.resolve(devArg)
	if isReg(dev) || isIndirect(dev) {
		return d.operand(dev), true
	}
	// A bare number is a ReferenceId too: ports are always written d0..d5 / db,
	// so `l r0 704 Setting` addresses the device with ReferenceId 704. IC10's
	// `$hex` / `%bin` literals are device ids as well (a real program writes
	// `s $1CB1EA Horizontal H`); .icg spells them 0x / 0b.
	if isNumberOperand(dev) && dev != "nan" && dev != "pinf" && dev != "ninf" {
		return normalizeNumber(dev), true
	}
	return "", false
}

// deviceArgExpr renders a device operand for builtins whose device operand is
// `d?|r?|id` (isSet/isUnset/rmap/clr): a d?/db/named device is returned as-is,
// an id register becomes the register expression. A port register (drN) has no
// .icg form for these builtins, so it reports false.
func (d *decompiler) deviceArgExpr(devArg string) (string, bool) {
	if _, ok := d.deviceRegArg(devArg); ok {
		return "", false
	}
	if reg, ok := d.deviceIDArg(devArg); ok {
		return reg, true
	}
	return d.resolve(devArg), true
}

func (d *decompiler) deviceRead(devArg, logic string) string {
	dev := d.resolve(devArg)
	if ch, ok := channelAccess(dev, logic); ok {
		return ch
	}
	if reg, ok := d.deviceRegArg(devArg); ok {
		return fmt.Sprintf("readDev(%s, LogicType.%s)", reg, logic)
	}
	if reg, ok := d.deviceIDArg(devArg); ok {
		return fmt.Sprintf("readById(%s, LogicType.%s)", reg, logic)
	}
	return dev + "." + logic
}

func (d *decompiler) deviceWrite(devArg, logic, val string) string {
	dev := d.resolve(devArg)
	if ch, ok := channelAccess(dev, logic); ok {
		return ch + " = " + val
	}
	if reg, ok := d.deviceRegArg(devArg); ok {
		return fmt.Sprintf("writeDev(%s, LogicType.%s, %s)", reg, logic, val)
	}
	if reg, ok := d.deviceIDArg(devArg); ok {
		return fmt.Sprintf("writeById(%s, LogicType.%s, %s)", reg, logic, val)
	}
	return dev + "." + logic + " = " + val
}

func (d *decompiler) batchLoad(l icLine) string {
	hash := d.a(l, 1)
	switch l.op {
	case "lb":
		return fmt.Sprintf("batch.read(%s, %q, %q)", hash, l.args[2], modeText(l.args[3]))
	case "lbn":
		return fmt.Sprintf("batch.readName(%s, %s, %q, %q)", hash, d.a(l, 2), l.args[3], modeText(l.args[4]))
	case "lbs":
		return fmt.Sprintf("batch.readSlot(%s, %s, %q, %q)", hash, d.a(l, 2), l.args[3], modeText(l.args[4]))
	case "lbns":
		return fmt.Sprintf("batch.readNameSlot(%s, %s, %s, %q, %q)", hash, d.a(l, 2), d.a(l, 3), l.args[4], modeText(l.args[5]))
	}
	return ""
}

func (d *decompiler) batchStore(l icLine) string {
	hash := d.a(l, 0)
	switch l.op {
	case "sb":
		return fmt.Sprintf("batch.write(%s, %q, %s)", hash, l.args[1], d.a(l, 2))
	case "sbn":
		return fmt.Sprintf("batch.writeName(%s, %s, %q, %s)", hash, d.a(l, 1), l.args[2], d.a(l, 3))
	case "sbs":
		return fmt.Sprintf("batch.writeSlot(%s, %s, %q, %s)", hash, d.a(l, 1), l.args[2], d.a(l, 3))
	}
	return ""
}

func (d *decompiler) unsupported(l icLine) []string {
	d.warnings = append(d.warnings, Warning{Line: l.num, Text: "unsupported instruction: " + l.raw})
	return []string{"// unsupported: " + l.raw}
}

// malformed reports an instruction whose operand count does not match the
// native signature; it is emitted as a comment rather than translated.
func (d *decompiler) malformed(l icLine) []string {
	d.warnings = append(d.warnings, Warning{Line: l.num, Text: "malformed instruction: " + l.raw})
	return []string{"// malformed: " + l.raw}
}

// invalid reports an instruction with an operand the compiler cannot express
// (an undefined device name, reagent, register, etc.), emitted as a comment.
func (d *decompiler) invalid(l icLine) []string {
	d.warnings = append(d.warnings, Warning{Line: l.num, Text: "unsupported instruction: " + l.raw})
	return []string{"// unsupported: " + l.raw}
}

func channelAccess(dev, logic string) (string, bool) {
	if !strings.HasPrefix(logic, "Channel") {
		return "", false
	}
	idx := strings.TrimPrefix(logic, "Channel")
	if _, err := strconv.Atoi(idx); err != nil {
		return "", false
	}
	parts := strings.SplitN(dev, ":", 2)
	if len(parts) != 2 {
		return "", false
	}
	return fmt.Sprintf("%s.channel[%s][%s]", parts[0], parts[1], idx), true
}

// isPortOperand reports whether a device operand is a fixed port name
// (d0..d5 / db) rather than a device id.
func isPortOperand(s string) bool {
	if s == "db" {
		return true
	}
	return len(s) == 2 && s[0] == 'd' && s[1] >= '0' && s[1] <= '5'
}

func modeText(s string) string {
	if v, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && v >= 0 && v < len(modeNames) {
		return modeNames[v]
	}
	return strings.Trim(s, "\"")
}

// reagentMode renders the IC10 lr mode operand as a ReagentMode enum name.
func reagentMode(s string) string {
	switch strings.TrimSpace(s) {
	case "0", "Contents", "ReagentMode.Contents", "LogicReagentMode.Contents":
		return "ReagentMode.Contents"
	case "1", "Required", "ReagentMode.Required", "LogicReagentMode.Required":
		return "ReagentMode.Required"
	case "2", "Recipe", "ReagentMode.Recipe", "LogicReagentMode.Recipe":
		return "ReagentMode.Recipe"
	case "3", "TotalContents", "ReagentMode.TotalContents", "LogicReagentMode.TotalContents":
		return "ReagentMode.TotalContents"
	}
	return s
}
