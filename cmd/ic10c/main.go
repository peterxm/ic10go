package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"ic10go/internal/ast"
	"ic10go/internal/builtin"
	"ic10go/internal/cfg"
	"ic10go/internal/cli"
	"ic10go/internal/decomp"
	"ic10go/internal/diag"
	"ic10go/internal/disasm"
	"ic10go/internal/flow"
	"ic10go/internal/ic10asm"
	"ic10go/internal/lexer"
	"ic10go/internal/lsp"
	"ic10go/internal/minify"
	"ic10go/internal/parser"
	"ic10go/internal/source"
	"ic10go/internal/tick"
	"ic10go/internal/version"
	"ic10go/internal/vm"
	"ic10go/pkg/ic10"
)

// lang is the resolved output language for the current invocation.
var lang = cli.EN

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(argv []string) int {
	lang = cli.Detect()

	i := 0
parse:
	for i < len(argv) {
		switch a := argv[i]; {
		case a == "-L" || a == "--lang":
			if i+1 >= len(argv) {
				fmt.Fprintln(os.Stderr, missingLang())
				return 2
			}
			l, ok := cli.ParseLang(argv[i+1])
			if !ok {
				fmt.Fprintln(os.Stderr, cli.UnknownCommand(lang, argv[i+1]))
				return 2
			}
			lang = l
			i += 2
		case strings.HasPrefix(a, "--lang="):
			if l, ok := cli.ParseLang(strings.TrimPrefix(a, "--lang=")); ok {
				lang = l
			}
			i++
		case strings.HasPrefix(a, "-L="):
			if l, ok := cli.ParseLang(strings.TrimPrefix(a, "-L=")); ok {
				lang = l
			}
			i++
		default:
			break parse
		}
	}

	rest := argv[i:]
	if len(rest) == 0 {
		fmt.Fprint(os.Stderr, cli.Usage(lang))
		return 2
	}
	cmd := rest[0]
	args := rest[1:]

	switch cmd {
	case "-h", "--help", "help":
		if cmd == "help" && len(args) > 0 {
			if h, ok := cli.CommandHelp(lang, args[0]); ok {
				fmt.Print(h)
				return 0
			}
			fmt.Fprintln(os.Stderr, cli.UnknownCommand(lang, args[0]))
			fmt.Fprint(os.Stderr, cli.Usage(lang))
			return 2
		}
		fmt.Print(cli.Usage(lang))
		return 0
	case "-v", "--version":
		fmt.Println("ic10c " + version.Short())
		return 0
	case "version":
		fmt.Print(version.Details())
		return 0
	}

	if hasHelp(args) {
		if h, ok := cli.CommandHelp(lang, cmd); ok {
			fmt.Print(h)
			return 0
		}
	}

	switch cmd {
	case "build":
		return cmdBuild(args)
	case "run":
		return cmdRun(args)
	case "minify":
		return cmdMinify(args)
	case "stats":
		return cmdStats(args)
	case "tick":
		return cmdTick(args)
	case "size":
		return cmdSize(args)
	case "graph":
		return cmdGraph(args)
	case "fmt":
		return cmdFmt(args)
	case "disasm":
		return cmdDisasm(args)
	case "decompile":
		return cmdDecompile(args)
	case "lsp":
		return cmdLSP()
	case "testbench":
		return cmdTestbench(args)
	case "lex":
		return cmdLex(args)
	case "ast":
		return cmdAST(args)
	default:
		if strings.HasPrefix(cmd, "-") {
			fmt.Fprintln(os.Stderr, cli.UnknownOption(lang, cmd))
		} else {
			fmt.Fprintln(os.Stderr, cli.UnknownCommand(lang, cmd))
		}
		fmt.Fprint(os.Stderr, cli.Usage(lang))
		return 2
	}
}

func hasHelp(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

func missingLang() string {
	if lang == cli.ZH {
		return "ic10c: --lang 需要一个参数（en 或 zh）"
	}
	return "ic10c: --lang requires an argument (en or zh)"
}

// splitLibArgs extracts repeatable `--lib DIR` / `--lib=DIR` import search
// directories, leaving the remaining arguments for the command's own parser.
func splitLibArgs(args []string) ([]string, []string) {
	rest := make([]string, 0, len(args))
	var dirs []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--lib":
			if i+1 < len(args) {
				dirs = append(dirs, args[i+1])
				i++
			}
		case strings.HasPrefix(a, "--lib="):
			dirs = append(dirs, strings.TrimPrefix(a, "--lib="))
		default:
			rest = append(rest, a)
		}
	}
	return rest, dirs
}

// limitArgs are the IC10 editor limit overrides parsed from the command line.
// A zero field means "use the default / environment".
type limitArgs struct {
	lines int
	bytes int
	line  int
}

// splitLimitArgs extracts `--max-lines/--max-bytes/--max-line N` (or `=N`)
// overrides, leaving the remaining arguments. It reports malformed values.
func splitLimitArgs(args []string) ([]string, limitArgs, bool) {
	rest := make([]string, 0, len(args))
	var lim limitArgs
	set := func(name, val string) bool {
		n, err := strconv.Atoi(val)
		if err != nil || n <= 0 {
			fmt.Fprintf(os.Stderr, "ic10c: %s must be a positive integer\n", name)
			return false
		}
		switch name {
		case "--max-lines":
			lim.lines = n
		case "--max-bytes":
			lim.bytes = n
		case "--max-line":
			lim.line = n
		}
		return true
	}
	limitName := func(s string) (string, bool) {
		for _, n := range []string{"--max-lines", "--max-bytes", "--max-line"} {
			if s == n || strings.HasPrefix(s, n+"=") {
				return n, true
			}
		}
		return "", false
	}
	for i := 0; i < len(args); i++ {
		name, ok := limitName(args[i])
		if !ok {
			rest = append(rest, args[i])
			continue
		}
		if eq := strings.IndexByte(args[i], '='); eq >= 0 {
			if !set(name, args[i][eq+1:]) {
				return nil, lim, false
			}
			continue
		}
		if i+1 >= len(args) {
			fmt.Fprintf(os.Stderr, "ic10c: %s requires a positive integer\n", name)
			return nil, lim, false
		}
		if !set(name, args[i+1]) {
			return nil, lim, false
		}
		i++
	}
	return rest, lim, true
}

func cmdBuild(args []string) int {
	args, libDirs := splitLibArgs(args)
	args, lim, ok := splitLimitArgs(args)
	if !ok {
		return 2
	}
	stableIns := false
	dataOnly := false
	noDataCheck := false
	unsafe := false
	autoTable := false
	jumpTable := false
	fast := false
	relJump := false
	nanSafe := false
	tickWarn := false
	legacyByID := false
	dataAccessStack := false
	spillStack := false
	dynamicStack := false
	userStack := 0
	redundantWrites := false
	mergeRenamedTails := false
	extractSetup := false
	dataLayout := ""
	dataOut := ""
	chipName := ""
	jsonOut := false
	scoreOut := false
	var files []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--stable-ins":
			stableIns = true
		case "--jump-table":
			jumpTable = true
		case "--fast":
			fast = true
		case "--rel-jump":
			relJump = true
		case "--legacy-by-id":
			legacyByID = true
		case "--nan-safe":
			nanSafe = true
		case "--tick-warn":
			tickWarn = true
		case "--unsafe":
			unsafe = true
		case "--auto-table":
			autoTable = true
		case "--dynamic-stack":
			dynamicStack = true
		case "--redundant-device-writes":
			redundantWrites = true
		case "--merge-renamed-tails":
			mergeRenamedTails = true
		case "--extract-setup":
			extractSetup = true
		case "--user-stack":
			if i+1 < len(args) {
				n, err := strconv.Atoi(args[i+1])
				if err != nil || n <= 0 {
					fmt.Fprintln(os.Stderr, "ic10c: --user-stack must be a positive integer")
					return 2
				}
				userStack = n
				i++
			}
		case "--chip":
			if i+1 < len(args) {
				chipName = args[i+1]
				i++
			}
		case "--split-data":
			// Kept for compatibility: the one-time loader is now emitted
			// automatically whenever the program needs one (data segment
			// and/or hoisted setup writes).
		case "--data-only":
			dataOnly = true
		case "--no-data-check":
			noDataCheck = true
		case "--json":
			jsonOut = true
		case "--score":
			scoreOut = true
		case "--data-layout":
			if i+1 < len(args) {
				dataLayout = args[i+1]
				i++
			}
		case "--data-out":
			if i+1 < len(args) {
				dataOut = args[i+1]
				i++
			}
		case "--data-access":
			if i+1 < len(args) {
				switch args[i+1] {
				case "get":
					dataAccessStack = false
				case "stack":
					dataAccessStack = true
				default:
					fmt.Fprintln(os.Stderr, "ic10c: --data-access must be get or stack")
					return 2
				}
				i++
			}
		case "--spill":
			if i+1 < len(args) {
				switch args[i+1] {
				case "db":
					spillStack = false
				case "stack":
					spillStack = true
				default:
					fmt.Fprintln(os.Stderr, "ic10c: --spill must be db or stack")
					return 2
				}
				i++
			}
		default:
			files = append(files, args[i])
		}
	}
	if len(files) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "build"))
		return 2
	}

	opts := ic10.Options{
		StableInsOrder:        stableIns,
		NoDataCheck:           noDataCheck,
		Unsafe:                unsafe,
		AutoTable:             autoTable,
		JumpTable:             jumpTable,
		Fast:                  fast,
		RelJump:               relJump,
		LegacyByID:            legacyByID,
		NaNSafe:               nanSafe,
		DataAccessStack:       dataAccessStack,
		SpillStack:            spillStack,
		DataLayout:            dataLayout,
		DynamicStack:          dynamicStack,
		UserStackLimit:        userStack,
		RedundantDeviceWrites: redundantWrites,
		MergeRenamedTails:     mergeRenamedTails,
		ExtractSetup:          extractSetup,
		MaxLines:              lim.lines,
		MaxBytes:              lim.bytes,
		MaxLineLen:            lim.line,
		Imports:               true,
		LibDirs:               libDirs,
		WarnTickBudget:        tickWarn,
	}

	data, err := os.ReadFile(files[0])
	if err != nil {
		if jsonOut {
			return emitJSON(jsonIOError(files[0], err, opts), 2)
		}
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}

	if jsonOut {
		res, _ := ic10.BuildJSON(files[0], data, opts)
		if res.OK {
			return emitJSON(res, 0)
		}
		return emitJSON(res, 1)
	}

	ic10Hint(files[0])
	if unsafe {
		fmt.Fprintln(os.Stderr, cli.UnsafeHint(lang))
	}

	if dataOnly {
		compiled, cdiags, cerr := ic10.CompileResult(files[0], data, opts)
		if rc := report(source.NewFile(files[0], data), cdiags); rc != 0 {
			return rc
		}
		if cerr != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", cerr)
			return 1
		}
		multi := false
		for _, ch := range compiled.Chips {
			if ch.Name != "" {
				multi = true
			}
		}
		if multi && chipName == "" {
			fmt.Fprintln(os.Stderr, "ic10c: --data-only needs --chip NAME for a multi-chip program")
			return 2
		}
		var loaders []string
		chipPart := ""
		foundChip := false
		for _, ch := range compiled.Chips {
			if chipName == "" || ch.Name == chipName {
				loaders = ch.Loaders
				if ch.Name != "" {
					chipPart = "." + ch.Name
				}
				foundChip = true
				break
			}
		}
		if chipName != "" && !foundChip {
			fmt.Fprintf(os.Stderr, "ic10c: no chip named %q\n", chipName)
			return 1
		}
		if len(loaders) == 0 {
			fmt.Fprintln(os.Stderr, "ic10c: source has no one-time loader")
			return 1
		}
		if len(loaders) == 1 && dataOut == "" {
			fmt.Print(loaders[0])
			return 0
		}
		out := dataOut
		if out == "" {
			out = strings.TrimSuffix(files[0], ".icg") + chipPart + ".data.ic"
		}
		return writeLoaders(out, loaders)
	}

	compiled, diags, err := ic10.CompileResult(files[0], data, opts)
	file := source.NewFile(files[0], data)
	if rc := report(file, diags); rc != 0 {
		return rc
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}

	base := strings.TrimSuffix(files[0], ".icg")
	multi := false
	for _, ch := range compiled.Chips {
		if ch.Name != "" {
			multi = true
		}
	}

	// The score grades both hard limits (lines and worst per-tick instructions).
	// It goes to stderr so that stdout stays the program itself; print it when
	// asked, or whenever it is notable (a C or D grade).
	effectiveLines := ic10.LimitsFor(opts).Lines
	score := ic10.ScoreFor(compiled.Code, effectiveLines)
	if scoreOut || score.Grade == "C" || score.Grade == "D" {
		fmt.Fprintln(os.Stderr, score.String())
	}

	// Single chip: runtime to stdout, one-time loader beside it.
	if !multi {
		fmt.Print(compiled.Code)
		if compiled.Loader == "" {
			return 0
		}
		out := dataOut
		if out == "" {
			out = base + ".data.ic"
		}
		return writeLoaders(out, compiled.Loaders)
	}

	// Multi-chip with --chip NAME: that chip to stdout.
	if chipName != "" {
		for _, ch := range compiled.Chips {
			if ch.Name != chipName {
				continue
			}
			sc := ic10.ScoreFor(ch.Code, effectiveLines)
			if scoreOut || sc.Grade == "C" || sc.Grade == "D" {
				fmt.Fprintln(os.Stderr, sc.String())
			}
			fmt.Print(ch.Code)
			if ch.Loader == "" {
				return 0
			}
			out := dataOut
			if out == "" {
				out = base + "." + ch.Name + ".data.ic"
			}
			return writeLoaders(out, ch.Loaders)
		}
		fmt.Fprintf(os.Stderr, "ic10c: no chip named %q\n", chipName)
		return 1
	}

	// Multi-chip without --chip: write one runtime (and loader) per chip.
	for _, ch := range compiled.Chips {
		out := base + "." + ch.Name + ".ic"
		if err := os.WriteFile(out, []byte(ch.Code), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		msg := fmt.Sprintf("%s (%d lines)", out, strings.Count(ch.Code, "\n"))
		if ch.Loader != "" {
			lout := base + "." + ch.Name + ".data.ic"
			if rc := writeLoaders(lout, ch.Loaders); rc != 0 {
				return rc
			}
			msg += " + loader"
		}
		fmt.Fprintln(os.Stderr, "ic10c: wrote "+msg)
	}
	return 0
}

// writeLoaders writes a one-time loader. A loader that fits the chip editor is
// written to path; a larger one is split into numbered chunks (path with ".N"
// before ".ic") that must be run in order.
func writeLoaders(path string, loaders []string) int {
	if len(loaders) == 0 {
		return 0
	}
	if len(loaders) == 1 {
		if err := os.WriteFile(path, []byte(loaders[0]), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "ic10c: one-time loader written to %s (run it once, then use the runtime)\n", path)
		return 0
	}
	stem := strings.TrimSuffix(path, ".ic")
	for i, chunk := range loaders {
		p := fmt.Sprintf("%s.%d.ic", stem, i+1)
		if err := os.WriteFile(p, []byte(chunk), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
	}
	fmt.Fprintf(os.Stderr, "ic10c: one-time loader split into %d chunks (%s.1.ic..%s.%d.ic); run them in order, then use the runtime\n",
		len(loaders), stem, stem, len(loaders))
	return 0
}

func cmdRun(args []string) int {
	args, libDirs := splitLibArgs(args)
	args, lim, ok := splitLimitArgs(args)
	if !ok {
		return 2
	}
	steps := 1000
	ticks := 0
	var seed int64
	trace := false
	stableIns := false
	extractSetup := false
	strict := false
	dump := false
	jsonOut := false
	raw := false
	var sets []string
	var devices []string
	var wireGroups [][]string
	var file string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "--wire=") {
			raw := strings.TrimPrefix(args[i], "--wire=")
			group, err := parseWireGroup(raw)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ic10c: bad --wire %q: %v\n", raw, err)
				return 2
			}
			wireGroups = append(wireGroups, group)
			continue
		}
		switch args[i] {
		case "--steps":
			if i+1 < len(args) {
				steps, _ = strconv.Atoi(args[i+1])
				i++
			}
		case "--ticks":
			// Advance N chip ticks instead of N instructions (see vm.RunTicks).
			if i+1 < len(args) {
				ticks, _ = strconv.Atoi(args[i+1])
				i++
			}
		case "--seed":
			if i+1 < len(args) {
				seed, _ = strconv.ParseInt(args[i+1], 10, 64)
				i++
			}
		case "--set":
			if i+1 < len(args) {
				sets = append(sets, args[i+1])
				i++
			}
		case "--device":
			if i+1 < len(args) {
				devices = append(devices, args[i+1])
				i++
			}
		case "--wire":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "ic10c: --wire needs a comma-separated group like db:0,d0:0")
				return 2
			}
			group, err := parseWireGroup(args[i+1])
			if err != nil {
				fmt.Fprintf(os.Stderr, "ic10c: bad --wire %q: %v\n", args[i+1], err)
				return 2
			}
			wireGroups = append(wireGroups, group)
			i++
		case "--stable-ins":
			stableIns = true
		case "--extract-setup":
			extractSetup = true
		case "--strict":
			strict = true
		case "--dump":
			dump = true
		case "--json":
			jsonOut = true
		case "--trace":
			trace = true
		case "--raw":
			// Run a raw IC10 script as-is instead of compiling .icg (review T8).
			raw = true
		default:
			// An unrecognised `--` flag was previously swallowed as the input
			// file, producing a misleading "open --rel-jump: no such file"
			// (review T7, §2.9.3). `run` accepts a subset of build flags; name
			// the real problem so the typo is visible. A genuine filename does
			// not start with "--".
			if strings.HasPrefix(args[i], "--") {
				fmt.Fprintf(os.Stderr, "ic10c: unknown or unsupported flag %q for run (run accepts a subset of build flags)\n", args[i])
				return 2
			}
			file = args[i]
		}
	}
	if file == "" {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "run"))
		return 2
	}
	data, err := os.ReadFile(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	// A raw IC10 script runs as-is: the VM loads IC10 assembly, so nothing needs
	// compiling. The testbench ecosystem produces exactly this (program
	// readback, `locate --program`, community .ic), and without an entry point
	// the only way to run one offline was to transcribe it by hand (review T8).
	// --raw forces it; a .ic/.ic10 file selects it automatically.
	raw = raw || hasRawExt(file)
	var code string
	var loaders []string
	var chips []ic10.ChipResult
	if raw {
		code = string(data)
	} else {
		ic10Hint(file)
		compiled, diags, err := ic10.CompileResult(file, data, ic10.Options{
			StableInsOrder: stableIns, ExtractSetup: extractSetup,
			MaxLines: lim.lines, MaxBytes: lim.bytes, MaxLineLen: lim.line,
			Imports: true, LibDirs: libDirs,
		})
		if rc := report(source.NewFile(file, data), diags); rc != 0 {
			return rc
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		code, loaders, chips = compiled.Code, compiled.Loaders, compiled.Chips
	}

	multi := false
	for _, ch := range chips {
		if ch.Name != "" {
			multi = true
		}
	}

	if !multi {
		m := vm.New()
		applyRunOpts(m, seed, strict)
		// Run the one-time loader first (data segment and/or hoisted setup), so
		// a program that needs it runs like it would on the chip.
		for _, chunk := range loaders {
			if err := m.Load(chunk); err != nil {
				fmt.Fprintln(os.Stderr, "ic10c:", err)
				return 1
			}
			if err := m.Run(strings.Count(chunk, "\n") + 1); err != nil && err != vm.ErrStepLimit {
				fmt.Fprintln(os.Stderr, "ic10c: loader:", err)
				return 1
			}
		}
		for _, s := range sets {
			name, logic, slot, hasSlot, value, ok := parseSet(s)
			if !ok {
				fmt.Fprintf(os.Stderr, "ic10c: bad --set %q (want name.logic=value or name.slot[i].logic=value)\n", s)
				return 2
			}
			if hasSlot {
				m.SetSlot(name, slot, logic, value)
			} else {
				m.Set(name, logic, value)
			}
		}
		for _, s := range devices {
			name, hash, nameHash, ok := parseDevice(s)
			if !ok {
				fmt.Fprintf(os.Stderr, "ic10c: bad --device %q (want name=hash[,namehash])\n", s)
				return 2
			}
			d := m.Device(name)
			d.Hash, d.NameHash = hash, nameHash
		}
		if err := m.Load(code); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		if trace {
			m.Trace = os.Stdout
		}
		if err := runMachines([]*vm.Machine{m}, steps, ticks); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		reportRun(jsonOut, dump, []*vm.Machine{m}, []string{""})
		return 0
	}

	// Multi-chip: run every chip lockstep in a shared world (chips referencing
	// the same device/connection share its network channels). Explicit --wire
	// groups replace the default all-chips db:0 wiring.
	w := vm.NewWorld()
	if len(wireGroups) > 0 {
		w.IsolateUnwiredAccessPoints()
	}
	for _, ch := range chips {
		m := w.AddChip()
		applyRunOpts(m, seed, strict)
		// Run the chip's one-time loader chunks (data segment / extracted setup)
		// before installing the runtime, just like the single-chip path.
		for _, chunk := range ch.Loaders {
			if err := m.Load(chunk); err != nil {
				fmt.Fprintf(os.Stderr, "ic10c: chip %s loader: %v\n", ch.Name, err)
				return 1
			}
			if err := m.Run(strings.Count(chunk, "\n") + 1); err != nil && err != vm.ErrStepLimit {
				fmt.Fprintf(os.Stderr, "ic10c: chip %s loader: %v\n", ch.Name, err)
				return 1
			}
		}
		if err := m.Load(ch.Code); err != nil {
			fmt.Fprintf(os.Stderr, "ic10c: chip %s: %v\n", ch.Name, err)
			return 1
		}
		if trace {
			m.Trace = os.Stdout
		}
	}
	// Match the single-chip order: loaders ran first, then --set/--device
	// initializers override whatever the loaders wrote.
	for _, s := range sets {
		name, logic, slot, hasSlot, value, ok := parseSet(s)
		if !ok {
			fmt.Fprintf(os.Stderr, "ic10c: bad --set %q (want name.logic=value or name.slot[i].logic=value)\n", s)
			return 2
		}
		if hasSlot {
			w.SetSlot(name, slot, logic, value)
		} else {
			w.Set(name, logic, value)
		}
	}
	for _, s := range devices {
		name, hash, nameHash, ok := parseDevice(s)
		if !ok {
			fmt.Fprintf(os.Stderr, "ic10c: bad --device %q (want name=hash[,namehash])\n", s)
			return 2
		}
		d := w.Device(name)
		d.Hash, d.NameHash = hash, nameHash
	}
	// Wire each bus slot's access points across the chips that use it, so the
	// run matches the declared buses (a connection shared by several slots is
	// merged into one network).
	busAccess := map[string][]string{}
	for _, ch := range chips {
		for slot, conns := range ch.BusAccess {
			busAccess[slot] = append(busAccess[slot], conns...)
		}
	}
	for _, conns := range busAccess {
		w.Wire(conns...)
	}
	if len(wireGroups) == 0 {
		// Default: every chip's db:0 access point shares one network.
		w.Wire("db:0")
	} else {
		for _, group := range wireGroups {
			w.Wire(group...)
		}
	}
	if err := runWorld(w, steps, ticks); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	names := make([]string, len(chips))
	for i, ch := range chips {
		names[i] = ch.Name
	}
	reportRun(jsonOut, dump, w.Chips, names)
	return 0
}

// applyRunOpts applies the shared `run` switches to a chip.
func applyRunOpts(m *vm.Machine, seed int64, strict bool) {
	m.SetSeed(seed)
	m.Strict = strict
}

// parseWireGroup parses one --wire group: comma-separated access points such
// as "db:0,d0:0". Each access point is "device:conn" with conn in 0..7. A group
// must contain at least two distinct access points.
func parseWireGroup(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	if len(parts) < 2 {
		return nil, fmt.Errorf("need at least two comma-separated access points, e.g. db:0,d0:0")
	}
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, fmt.Errorf("empty access point")
		}
		dev, connStr, ok := strings.Cut(p, ":")
		if !ok || dev == "" || connStr == "" || strings.Contains(connStr, ":") {
			return nil, fmt.Errorf("access point %q must be dev:conn", p)
		}
		conn, err := strconv.Atoi(connStr)
		if err != nil || conn < 0 || conn > 7 {
			return nil, fmt.Errorf("access point %q has bad connection (want 0..7)", p)
		}
		norm := dev + ":" + strconv.Itoa(conn)
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if len(out) < 2 {
		return nil, fmt.Errorf("need at least two distinct access points")
	}
	return out, nil
}

// runMachines advances each chip by `ticks` ticks when ticks > 0, else by
// `steps` instructions. Exhausting the instruction budget is not an error.
func runMachines(ms []*vm.Machine, steps, ticks int) error {
	for _, m := range ms {
		var err error
		if ticks > 0 {
			err = m.RunTicks(ticks)
		} else {
			err = m.Run(steps)
		}
		if err != nil && err != vm.ErrStepLimit {
			return err
		}
	}
	return nil
}

// runWorld is runMachines for the lockstep multi-chip world.
func runWorld(w *vm.World, steps, ticks int) error {
	var err error
	if ticks > 0 {
		err = w.RunTicks(ticks)
	} else {
		err = w.Run(steps)
	}
	if err != nil && err != vm.ErrStepLimit {
		return err
	}
	return nil
}

// reportRun prints the run result: JSON when jsonOut, else a register/stack dump
// when dump, else the device map. All chips in a world share one device map.
func reportRun(jsonOut, dump bool, machines []*vm.Machine, names []string) {
	if jsonOut {
		printRunJSON(machines, names)
		return
	}
	if dump {
		for i, m := range machines {
			name := ""
			if i < len(names) {
				name = names[i]
			}
			printMachine(m, name)
		}
	}
	if len(machines) > 0 {
		printDeviceMap(machines[0].DeviceMap())
	}
}

// printMachine dumps one chip's pc, registers and stack. Regs is
// [r0..r15, ra, sp].
func printMachine(m *vm.Machine, name string) {
	if name == "" {
		name = "chip"
	}
	fmt.Printf("%s: pc=%d halted=%v ticks=%d clock=%g\n", name, m.PC, m.Halted, m.Ticks, m.Clock)
	fmt.Printf("%s: r0..r15=%v ra=%v sp=%v\n", name, m.Regs[:16], m.Regs[16], m.Regs[17])
	sp := int(m.Regs[17])
	if sp > len(m.Stack) {
		sp = len(m.Stack)
	}
	if sp > 0 {
		fmt.Printf("%s: stack[0..%d]=%v\n", name, sp-1, m.Stack[:sp])
	}
}

// jsonNum keeps a float JSON-safe (NaN/Inf are not valid JSON).
func jsonNum(v float64) any {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return v
}

// printRunJSON prints a machine-readable run result (chips + devices).
func printRunJSON(machines []*vm.Machine, names []string) {
	type chipState struct {
		Name      string         `json:"name,omitempty"`
		PC        int            `json:"pc"`
		Halted    bool           `json:"halted"`
		Ticks     int            `json:"ticks"`
		Clock     float64        `json:"clock"`
		Registers map[string]any `json:"registers"`
		Stack     map[string]any `json:"stack"`
	}
	out := struct {
		Chips   []chipState    `json:"chips"`
		Devices map[string]any `json:"devices"`
	}{}
	for i, m := range machines {
		cs := chipState{PC: m.PC, Halted: m.Halted, Ticks: m.Ticks, Clock: m.Clock,
			Registers: map[string]any{}, Stack: map[string]any{}}
		if i < len(names) {
			cs.Name = names[i]
		}
		for r := 0; r < 16; r++ {
			cs.Registers[fmt.Sprintf("r%d", r)] = jsonNum(m.Regs[r])
		}
		cs.Registers["ra"] = jsonNum(m.Regs[16])
		cs.Registers["sp"] = jsonNum(m.Regs[17])
		for a := 0; a <= int(m.Regs[17]) && a < len(m.Stack); a++ {
			if m.Stack[a] != 0 {
				cs.Stack[strconv.Itoa(a)] = jsonNum(m.Stack[a])
			}
		}
		out.Chips = append(out.Chips, cs)
	}
	out.Devices = map[string]any{}
	if len(machines) > 0 {
		for name, d := range machines[0].DeviceMap() {
			dev := map[string]any{}
			vals := map[string]any{}
			for logic, v := range d.Values {
				vals[logic] = jsonNum(v)
			}
			dev["logic"] = vals
			if len(d.Slots) > 0 {
				slots := map[string]any{}
				for idx, sv := range d.Slots {
					slotVals := map[string]any{}
					for logic, v := range sv {
						slotVals[logic] = jsonNum(v)
					}
					slots[strconv.Itoa(idx)] = slotVals
				}
				dev["slots"] = slots
			}
			out.Devices[name] = dev
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return
	}
	fmt.Println(string(b))
}

// parseSet parses a device initialiser: "name.logic=value" or
// "name.slot[i].logic=value".
func parseSet(s string) (name, logic string, slot int, hasSlot bool, value float64, ok bool) {
	eq := strings.IndexByte(s, '=')
	if eq < 0 {
		return
	}
	v, err := strconv.ParseFloat(s[eq+1:], 64)
	if err != nil {
		return
	}
	lhs := s[:eq]
	if i := strings.Index(lhs, ".slot["); i >= 0 {
		name = lhs[:i]
		rest := lhs[i+len(".slot["):]
		j := strings.IndexByte(rest, ']')
		if j < 0 {
			return
		}
		slot, err = strconv.Atoi(rest[:j])
		if err != nil || slot < 0 {
			return
		}
		rest = rest[j+1:]
		if len(rest) < 2 || rest[0] != '.' {
			return
		}
		logic = rest[1:]
		return name, logic, slot, true, v, name != "" && logic != ""
	}
	dot := strings.LastIndexByte(lhs, '.')
	if dot < 0 {
		return
	}
	return lhs[:dot], lhs[dot+1:], 0, false, v, true
}

// parseDevice parses "name=hash[,namehash]" for batch matching. Hashes are
// Go-style integers (decimal, 0x..., possibly negative, as in IC10 `lb`).
func parseDevice(s string) (name string, hash, nameHash uint32, ok bool) {
	eq := strings.IndexByte(s, '=')
	if eq < 0 {
		return
	}
	name = s[:eq]
	parts := strings.SplitN(s[eq+1:], ",", 2)
	h, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 0, 64)
	if err != nil {
		return
	}
	hash = vm.HashOf(h)
	if len(parts) == 2 {
		nh, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 0, 64)
		if err != nil {
			return
		}
		nameHash = vm.HashOf(nh)
	}
	return name, hash, nameHash, name != ""
}

func printDeviceMap(devices map[string]*vm.Device) {
	names := make([]string, 0, len(devices))
	for n := range devices {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		d := devices[n]
		keys := make([]string, 0, len(d.Values))
		for k := range d.Values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("%s.%s = %v\n", n, k, d.Values[k])
		}
	}
}

func cmdMinify(args []string) int {
	opt := minify.Options{DeadCode: true}
	write := false
	outFile := ""
	var file string
	var stackIDs []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--stack-id":
			if i+1 < len(args) {
				stackIDs = append(stackIDs, args[i+1])
				i++
			}
		case "--keep-defines":
			opt.KeepDefines = true
		case "--keep-labels":
			opt.KeepLabels = true
		case "--no-dead-code":
			opt.DeadCode = false
		case "--max-line":
			if i+1 < len(args) {
				n, err := strconv.Atoi(args[i+1])
				if err != nil || n <= 0 {
					fmt.Fprintln(os.Stderr, "ic10c: --max-line must be a positive integer")
					return 2
				}
				opt.MaxLineLen = n
				i++
			}
		case "-w", "--write":
			write = true
		case "-o", "--output":
			if i+1 < len(args) {
				outFile = args[i+1]
				i++
			}
		default:
			file = args[i]
		}
	}
	if file == "" {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "minify"))
		return 2
	}
	data, err := os.ReadFile(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if data, err = foldStackIDs(data, stackIDs); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 2
	}
	out, err := minify.Minify(string(data), opt)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	switch {
	case write:
		if err := os.WriteFile(file, []byte(out), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
	case outFile != "":
		if err := os.WriteFile(outFile, []byte(out), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
	default:
		fmt.Print(out)
	}
	return 0
}

// foldStackIDs applies any `--stack-id SLOT=REFID` folds to a program's source.
// The ids of devices a program keeps in the host stack are runtime data, so a
// human has to supply them; with them the `move sp / pop` scaffolding collapses
// into literal ids before minify/decompile run.
func foldStackIDs(data []byte, args []string) ([]byte, error) {
	ids, err := ic10.ParseStackIDs(args)
	if err != nil {
		return data, err
	}
	if len(ids) == 0 {
		// Point at --stack-id when the program has the idiom but nothing was
		// given: otherwise the compressor silently leaves 20+ lines behind.
		if slots := ic10.StackIDSlots(string(data)); len(slots) > 0 {
			fmt.Fprintf(os.Stderr, "ic10c: note: this program loads device ids from the host stack (slot%s %s);\n"+
				"      pass --stack-id SLOT=REFID to fold them (`ic10c testbench stackids` resolves them by name).\n",
				plural(slots), joinInts(slots))
		}
		return data, nil
	}
	out, err := ic10.StackFold(string(data), ids)
	if err != nil {
		return data, err
	}
	return []byte(out), nil
}

// plural returns "" for one slot and "s" otherwise.
func plural(slots []int) string {
	if len(slots) == 1 {
		return ""
	}
	return "s"
}

// joinInts renders ints as a comma-separated list.
func joinInts(xs []int) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = strconv.Itoa(x)
	}
	return strings.Join(parts, ", ")
}

// cmdTick reports the worst-case number of IC10 instructions executed between
// two tick boundaries (yield/sleep) — the game runs at most 128 per tick.
func cmdTick(args []string) int {
	args, lim, okLim := splitLimitArgs(args)
	if !okLim {
		return 2
	}
	args, libDirs := splitLibArgs(args)
	limit := tick.DefaultLimit
	asJSON := false
	showPath := false
	strict := false
	runTicks := 0
	dataLayout := ""
	unsafe := false
	autoTable := false
	var sets []string
	var files []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--json":
			asJSON = true
		case "--path":
			showPath = true
		case "--strict":
			strict = true
		case "--set":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "ic10c: --set needs name.logic=value")
				return 2
			}
			set := args[i+1]
			i++
			// splitLibArgs already gave us --lib; keep --set here.
			sets = append(sets, set)
		case "--run":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "ic10c: --run needs a tick count")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n <= 0 {
				fmt.Fprintln(os.Stderr, "ic10c: bad --run", args[i+1])
				return 2
			}
			runTicks = n
			i++
		case "--limit":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "ic10c: --limit needs a value")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n <= 0 {
				fmt.Fprintln(os.Stderr, "ic10c: bad --limit", args[i+1])
				return 2
			}
			limit = n
			i++
		case "--data-layout":
			if i+1 < len(args) {
				dataLayout = args[i+1]
				i++
			}
		case "--unsafe":
			unsafe = true
		case "--auto-table":
			autoTable = true
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintln(os.Stderr, "ic10c: unknown flag", a)
				return 2
			}
			files = append(files, a)
		}
	}
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "tick"))
		return 2
	}
	opts := ic10.Options{DataLayout: dataLayout, Unsafe: unsafe, AutoTable: autoTable,
		MaxLines: lim.lines, MaxBytes: lim.bytes, MaxLineLen: lim.line, Imports: true, LibDirs: libDirs}
	type unit struct {
		chip    string
		code    string
		loaders []string
		lineMap []int
	}
	status := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		// No ic10Hint here: this command reads a raw .ic/.ic10 script directly
		// (the branch below), so telling the user to decompile first was simply
		// wrong.
		var units []unit
		if strings.HasSuffix(file, ".icg") {
			compiled, diags, err := ic10.CompileResult(file, data, opts)
			if rc := report(source.NewFile(file, data), diags); rc != 0 {
				return rc
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "ic10c:", err)
				return 1
			}
			for _, ch := range compiled.Chips {
				units = append(units, unit{chip: ch.Name, code: ch.Code, loaders: ch.Loaders, lineMap: ch.LineMap})
			}
			if len(units) == 0 { // defensive: single-chip result always has one
				units = append(units, unit{code: compiled.Code, loaders: compiled.Loaders, lineMap: compiled.LineMap})
			}
		} else {
			units = append(units, unit{code: string(data)})
		}
		for _, u := range units {
			rep, err := tick.AnalyzeOpts(u.code, tick.Options{Limit: limit, LineMap: u.lineMap})
			if err != nil {
				fmt.Fprintln(os.Stderr, "ic10c:", err)
				return 1
			}
			name := file
			if u.chip != "" {
				name = file + " chip " + u.chip
			}
			if runTicks > 0 {
				if d := measureTicks(u.code, u.loaders, runTicks, limit, sets); d != nil {
					rep.Dynamic = d
				}
			}
			if asJSON {
				out := struct {
					File string `json:"file"`
					Chip string `json:"chip,omitempty"`
					*tick.Report
				}{File: file, Chip: u.chip, Report: rep}
				enc := json.NewEncoder(os.Stdout) // one compact object per line (JSONL)
				if err := enc.Encode(out); err != nil {
					fmt.Fprintln(os.Stderr, "ic10c:", err)
					return 1
				}
			} else {
				fmt.Printf("%s: %s", name, rep.String())
				if rep.Dynamic != nil {
					fmt.Print(dynamicLine(rep.Dynamic, limit))
					if tri := rep.Triage(); tri != "" {
						fmt.Print(tri)
					}
				}
				if showPath {
					for i, s := range rep.Segments {
						if len(s.SourcePath) > 0 {
							fmt.Printf("  segment %d source path (1-based .icg lines): %v\n", i, s.SourcePath)
						} else {
							fmt.Printf("  segment %d path (0-based IC10 lines): %v\n", i, s.Path)
						}
					}
				}
			}
			for _, s := range rep.Segments {
				if s.Exceeds {
					status = 1
				}
			}
		}
	}
	if !strict {
		status = 0
	}
	return status
}

// measureTicks runs the program in the built-in VM (which models the game's
// 128-instruction tick) and reports the measured instructions per tick. It
// complements the static worst case: exact for the paths actually taken.
func measureTicks(code string, loaders []string, ticks, limit int, sets []string) *tick.Dynamic {
	m := vm.New()
	m.TickLimit = limit // match the budget under test
	for _, ld := range loaders {
		if strings.TrimSpace(ld) == "" {
			continue
		}
		if err := m.Load(ld); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c: loader:", err)
			return nil
		}
		_ = m.Run(1 << 16) // loaders are straight-line stores
	}
	if err := m.Load(code); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return nil
	}
	for _, s := range sets {
		name, logic, slot, hasSlot, value, ok := parseSet(s)
		if !ok {
			fmt.Fprintf(os.Stderr, "ic10c: bad --set %q (want name.logic=value)\n", s)
			return nil
		}
		if hasSlot {
			m.SetSlot(name, slot, logic, value)
		} else {
			m.Set(name, logic, value)
		}
	}
	c := &tickCounter{}
	m.Trace = c
	prev, max, sum, ran, halted := 0, 0, 0, 0, 0
	for t := 0; t < ticks; t++ {
		if err := m.RunTicks(1); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c: run:", err)
			return nil
		}
		n := c.n - prev
		prev = c.n
		sum += n
		ran++
		if n > max {
			max = n
		}
		if m.Halted || m.PC < 0 || m.PC >= len(m.Program.Instrs) {
			halted = t + 1
			break
		}
	}
	avg := 0.0
	if ran > 0 {
		avg = float64(sum) / float64(ran)
	}
	return &tick.Dynamic{Ticks: ran, Max: max, Avg: avg, Halted: halted}
}

// dynamicLine renders a measured run the way the text output has always shown it.
func dynamicLine(d *tick.Dynamic, limit int) string {
	note := ""
	switch {
	case d.Halted > 0:
		note = fmt.Sprintf("  (halted after %d tick(s); a raw IC10 program that needs its data loader may stop early)", d.Halted)
	case d.Max >= limit:
		note = "  (a tick hit the budget: the loop spans ticks)"
	}
	return fmt.Sprintf("  dynamic: %d ticks, max %d instructions/tick, avg %.1f (limit %d)%s\n", d.Ticks, d.Max, d.Avg, limit, note)
}

// tickCounter counts instructions via the VM's trace (one line each).
type tickCounter struct{ n int }

func (c *tickCounter) Write(p []byte) (int, error) {
	c.n += bytes.Count(p, []byte("\n"))
	return len(p), nil
}

func cmdStats(args []string) int {
	args, libDirs := splitLibArgs(args)
	args, lim, ok := splitLimitArgs(args)
	if !ok {
		return 2
	}
	dataLayout := ""
	unsafe := false
	autoTable := false
	spillStack := false
	dynamicStack := false
	userStack := 0
	redundantWrites := false
	mergeRenamedTails := false
	extractSetup := false
	var files []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--data-layout":
			if i+1 < len(args) {
				dataLayout = args[i+1]
				i++
			}
		case "--unsafe":
			unsafe = true
		case "--auto-table":
			autoTable = true
		case "--dynamic-stack":
			dynamicStack = true
		case "--redundant-device-writes":
			redundantWrites = true
		case "--merge-renamed-tails":
			mergeRenamedTails = true
		case "--extract-setup":
			extractSetup = true
		case "--user-stack":
			if i+1 < len(args) {
				n, err := strconv.Atoi(args[i+1])
				if err != nil || n <= 0 {
					fmt.Fprintln(os.Stderr, "ic10c: --user-stack must be a positive integer")
					return 2
				}
				userStack = n
				i++
			}
		case "--spill":
			if i+1 < len(args) {
				if args[i+1] == "stack" {
					spillStack = true
				} else if args[i+1] != "db" {
					fmt.Fprintln(os.Stderr, "ic10c: --spill must be db or stack")
					return 2
				}
				i++
			}
		default:
			files = append(files, args[i])
		}
	}
	if len(files) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "stats"))
		return 2
	}
	opts := ic10.Options{DataLayout: dataLayout, Unsafe: unsafe, AutoTable: autoTable, SpillStack: spillStack,
		DynamicStack: dynamicStack, UserStackLimit: userStack, RedundantDeviceWrites: redundantWrites,
		MergeRenamedTails: mergeRenamedTails, ExtractSetup: extractSetup, MaxLines: lim.lines, MaxBytes: lim.bytes, MaxLineLen: lim.line,
		Imports: true, LibDirs: libDirs}
	limits := ic10.LimitsFor(opts)
	data, err := os.ReadFile(files[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	ic10Hint(files[0])
	compiled, diags, err := ic10.CompileResult(files[0], data, opts)
	file := source.NewFile(files[0], data)
	if rc := report(file, diags); rc != 0 {
		return rc
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	multi := false
	for _, ch := range compiled.Chips {
		if ch.Name != "" {
			multi = true
		}
	}
	if multi {
		// Each chip has its own line / byte budget.
		for _, ch := range compiled.Chips {
			s := ic10.StatsOf(ch.Code)
			fmt.Printf("chip %s\n", ch.Name)
			fmt.Printf("  lines      %3d / %d\n", s.Lines, limits.Lines)
			fmt.Printf("  bytes      %3d / %d\n", s.Bytes, limits.Bytes)
			fmt.Printf("  max line   %3d / %d\n", s.MaxLineLen, limits.MaxLine)
			fmt.Printf("  registers  %3d / %d\n", s.RegsUsed, ic10.NumRegs)
			if ch.Loader != "" {
				ls := ic10.StatsOf(ch.Loader)
				if n := len(ch.Loaders); n > 1 {
					fmt.Printf("  loader     %3d lines · %d / %d bytes (run once, %d chunks)\n",
						ls.Lines, ls.Bytes, limits.Bytes, n)
				} else {
					fmt.Printf("  loader     %3d / %d lines · %d / %d bytes (run once)\n",
						ls.Lines, limits.Lines, ls.Bytes, limits.Bytes)
				}
			}
		}
		return 0
	}
	code := compiled.Code
	s := ic10.StatsOf(code)
	fmt.Printf("lines      %3d / %d\n", s.Lines, limits.Lines)
	fmt.Printf("bytes      %3d / %d\n", s.Bytes, limits.Bytes)
	fmt.Printf("max line   %3d / %d\n", s.MaxLineLen, limits.MaxLine)
	fmt.Printf("registers  %3d / %d\n", s.RegsUsed, ic10.NumRegs)
	var stack ic10.StackReport
	haveStack := false
	if rep, serr := ic10.Size(files[0], data, opts); serr == nil {
		stack, haveStack = rep.Stack, true
		fmt.Printf("peak live  %3d / %d\n", rep.PeakLive, ic10.NumRegs)
		if rep.Spills > 0 {
			fmt.Printf("spills     %3d slots\n", rep.Spills)
		}
	}
	base, size, autoTabled, warn := ic10.DataStats(files[0], data, opts)
	if haveStack {
		user := fmt.Sprintf("%d", stack.UserUsed)
		if stack.UserUnbounded {
			user = "unbounded"
		}
		mode := "dynamic"
		if !stack.Dynamic {
			mode = "fixed"
		}
		fmt.Printf("stack user %3s / %d (%s", user, stack.UserLimit, mode)
		if stack.UserMax > 0 {
			fmt.Printf(", max slot %d", stack.UserMax-1)
		}
		fmt.Printf(")\n")
		if stack.CompilerBase >= ic10.StackSize {
			fmt.Printf("stack comp   0 (unused)\n")
		} else {
			fmt.Printf("stack comp %3d @ [%d..%d] (data %d + spills %d)\n",
				stack.CompilerUsed, stack.CompilerBase, ic10.StackSize-1, stack.DataSlots, stack.SpillSlots)
		}
	}
	if compiled.Loader != "" {
		ls := ic10.StatsOf(compiled.Loader)
		if n := len(compiled.Loaders); n > 1 {
			fmt.Printf("loader     %3d lines · %d / %d bytes (run once, %d chunks)\n",
				ls.Lines, ls.Bytes, limits.Bytes, n)
		} else {
			fmt.Printf("loader     %3d / %d lines · %d / %d bytes (run once)\n",
				ls.Lines, limits.Lines, ls.Bytes, limits.Bytes)
		}
	}
	if base >= 0 {
		fmt.Printf("data       slots %d..%d (%d values)\n", base, base+size-1, size)
		if warn != "" {
			fmt.Printf("warning    %s\n", warn)
		}
		if autoTabled > 0 {
			fmt.Printf("warning    auto-tabled %d switch(es) into the data segment; reinstall the loader\n", autoTabled)
		}
	}
	if haveStack {
		if stack.UserUnbounded {
			fmt.Printf("warning    push depth is unbounded (a loop grows the stack); keep the data segment clear\n")
		}
		if w := ic10.StackWarning(stack); w != "" {
			fmt.Printf("warning    %s\n", w)
		}
	}
	return 0
}

func cmdSize(args []string) int {
	args, libDirs := splitLibArgs(args)
	args, lim, ok := splitLimitArgs(args)
	if !ok {
		return 2
	}
	dataLayout := ""
	unsafe := false
	autoTable := false
	spillStack := false
	var files []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--data-layout":
			if i+1 < len(args) {
				dataLayout = args[i+1]
				i++
			}
		case "--unsafe":
			unsafe = true
		case "--auto-table":
			autoTable = true
		case "--spill":
			if i+1 < len(args) {
				if args[i+1] == "stack" {
					spillStack = true
				} else if args[i+1] != "db" {
					fmt.Fprintln(os.Stderr, "ic10c: --spill must be db or stack")
					return 2
				}
				i++
			}
		default:
			files = append(files, args[i])
		}
	}
	if len(files) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "size"))
		return 2
	}
	opts := ic10.Options{DataLayout: dataLayout, Unsafe: unsafe, AutoTable: autoTable, SpillStack: spillStack,
		MaxLines: lim.lines, MaxBytes: lim.bytes, MaxLineLen: lim.line, Imports: true, LibDirs: libDirs}
	data, err := os.ReadFile(files[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	rep, diags, err := ic10.SizeWithDiagnostics(files[0], data, opts)
	if rc := report(source.NewFile(files[0], data), diags); rc != 0 {
		return rc
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if len(rep.Chips) > 0 {
		for _, ch := range rep.Chips {
			fmt.Printf("chip %s\n", ch.Name)
			printSizeBreakdown(ch.Total, ch.Limit, ch.ByFunc, ch.Outlined)
		}
		return 0
	}
	printSizeBreakdown(rep.Total, rep.Limit, rep.ByFunc, rep.Outlined)
	return 0
}

func printSizeBreakdown(total, limit int, byFunc map[string]int, outlined []string) {
	fmt.Printf("lines  %3d / %d\n", total, limit)
	type entry struct {
		name  string
		lines int
	}
	var entries []entry
	for name, n := range byFunc {
		if name == "" {
			name = "(main)"
		}
		entries = append(entries, entry{name, n})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].lines != entries[j].lines {
			return entries[i].lines > entries[j].lines
		}
		return entries[i].name < entries[j].name
	})
	for _, e := range entries {
		fmt.Printf("  %-16s %3d\n", e.name, e.lines)
	}
	if len(outlined) > 0 {
		fmt.Printf("outlined: %s\n", strings.Join(outlined, ", "))
	}
}

func cmdFmt(args []string) int {
	write := false
	noAlign := false
	var files []string
	for _, a := range args {
		switch a {
		case "-w", "--write":
			write = true
		case "--no-align":
			noAlign = true
		default:
			files = append(files, a)
		}
	}
	if len(files) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "fmt"))
		return 2
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	var out string
	if isNativeIC10(files[0]) {
		if noAlign {
			out = ic10asm.Format(string(data))
		} else {
			out = ic10asm.FormatAligned(string(data))
		}
	} else {
		ic10Hint(files[0])
		formatted, diags, ferr := ic10.Format(files[0], data)
		if rc := report(source.NewFile(files[0], data), diags); rc != 0 {
			return rc
		}
		if ferr != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", ferr)
			return 1
		}
		out = formatted
	}
	if write {
		if err := os.WriteFile(files[0], []byte(out), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		return 0
	}
	fmt.Print(out)
	return 0
}

// isNativeIC10 reports whether a path is a native IC10 source file.
func isNativeIC10(path string) bool {
	return strings.HasSuffix(path, ".ic") || strings.HasSuffix(path, ".ic10")
}

func cmdGraph(args []string) int {
	args, libDirs := splitLibArgs(args)
	level := "source"
	funcName := ""
	showLines := true
	full := false
	out := ""
	dataLayout := ""
	unsafe := false
	autoTable := false
	var files []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--level":
			if i+1 < len(args) {
				level = args[i+1]
				i++
			}
		case "--func":
			if i+1 < len(args) {
				funcName = args[i+1]
				i++
			}
		case "--no-lines":
			showLines = false
		case "--full":
			full = true
		case "-o", "--out":
			if i+1 < len(args) {
				out = args[i+1]
				i++
			}
		case "--data-layout":
			if i+1 < len(args) {
				dataLayout = args[i+1]
				i++
			}
		case "--unsafe":
			unsafe = true
		case "--auto-table":
			autoTable = true
		default:
			files = append(files, args[i])
		}
	}
	if len(files) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "graph"))
		return 2
	}
	opts := ic10.Options{DataLayout: dataLayout, Unsafe: unsafe, AutoTable: autoTable, Imports: true, LibDirs: libDirs}
	data, err := os.ReadFile(files[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}

	var text string
	if level == "ir" {
		res, diags, err := ic10.Graph(files[0], data, opts)
		if rc := report(source.NewFile(files[0], data), diags); rc != 0 {
			return rc
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		if res == nil {
			fmt.Fprintln(os.Stderr, "ic10c: no control-flow graph produced")
			return 1
		}
		maxInstr := 8
		if full {
			maxInstr = 0
		}
		text = cfg.Mermaid(res.Fn, res.Order, res.Start, res.Colors, cfg.Options{
			ShowLines: showLines,
			MaxInstr:  maxInstr,
		})
	} else {
		tree, diags, err := ic10.Flow(files[0], data, opts)
		if rc := report(source.NewFile(files[0], data), diags); rc != 0 {
			return rc
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		if tree == nil {
			fmt.Fprintln(os.Stderr, "ic10c: no control-flow graph produced")
			return 1
		}
		text = flow.Mermaid(tree, flow.Options{Func: funcName, ShowLine: showLines, Coalesce: !full})
	}

	if out != "" {
		if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		return 0
	}
	fmt.Print(text)
	return 0
}

func cmdDisasm(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "disasm"))
		return 2
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	fmt.Print(disasm.Disassemble(string(data)))
	return 0
}

func cmdDecompile(args []string) int {
	in, out := "", ""
	structured := false
	var stackIDs, modSpecs []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-o", "--output":
			if i+1 < len(args) {
				out = args[i+1]
				i++
			}
		case "-s", "--structured":
			structured = true
		case "--mods":
			if i+1 < len(args) {
				modSpecs = append(modSpecs, args[i+1])
				i++
			}
		case "--stack-id":
			if i+1 < len(args) {
				stackIDs = append(stackIDs, args[i+1])
				i++
			}
		default:
			in = args[i]
		}
	}
	if in == "" {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "decompile"))
		return 2
	}
	data, err := os.ReadFile(in)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if data, err = foldStackIDs(data, stackIDs); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 2
	}
	catalog, err := modCatalog(modSpecs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	code, warns, err := ic10.DecompileWith(in, data, structured, decomp.Options{Prefabs: catalog})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	for _, w := range warns {
		fmt.Fprintf(os.Stderr, "ic10c: %s:%d: %s\n", in, w.Line+1, w.Text)
	}
	if out != "" {
		if err := os.WriteFile(out, []byte(code), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		return 0
	}
	fmt.Print(code)
	return 0
}

// modCatalog returns the embedded game tables plus the packs named by --mods
// ("path" or "label=path", repeatable). Warnings go to stderr; the tables still
// work when a pack is stale.
func modCatalog(specs []string) (*builtin.Catalog, error) {
	base := builtin.Base()
	if len(specs) == 0 {
		return base, nil
	}
	packs := make([]*builtin.Pack, 0, len(specs))
	for _, spec := range specs {
		p, err := builtin.LoadPackSpec(spec)
		if err != nil {
			return nil, err
		}
		packs = append(packs, p)
	}
	cat := base.WithPacks(packs...)
	for _, w := range cat.Warnings() {
		fmt.Fprintln(os.Stderr, "ic10c: "+w)
	}
	return cat, nil
}

func cmdLSP() int {
	srv := lsp.New()
	if err := srv.Run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c lsp:", err)
		return 1
	}
	return 0
}

func cmdLex(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "lex"))
		return 2
	}
	// No ic10Hint: a tokenizer has no .icg input requirement, so pointing a raw
	// IC10 script at `decompile` first was noise (the same defect as `tick`).
	file, diags, err := readSource(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	toks := lexer.Tokenize(file, diags)
	for _, t := range toks {
		fmt.Printf("%-12s %q\t%s\n", t.Kind, t.Text, t.Pos)
	}
	return report(file, diags)
}

func cmdAST(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "ast"))
		return 2
	}
	file, diags, err := readSource(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	ic10Hint(args[0])
	toks := lexer.Tokenize(file, diags)
	tree := parser.Parse(file, toks, diags)
	if rc := report(file, diags); rc != 0 {
		return rc
	}
	fmt.Print(ast.Format(tree))
	return 0
}

func readSource(path string) (*source.File, *diag.Bag, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return source.NewFile(path, data), &diag.Bag{}, nil
}

// hasRawExt reports whether path names a raw IC10 script rather than .icg
// source (review T8).
func hasRawExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ic", ".ic10":
		return true
	}
	return false
}

// ic10Hint prints a hint when a raw IC10 script is passed to an .icg command.
func ic10Hint(path string) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ic", ".ic10":
		fmt.Fprintln(os.Stderr, cli.IC10Hint(lang, path))
	}
}

// report prints diagnostics and returns a process exit code.
func report(file *source.File, diags *diag.Bag) int {
	diags.Sort()
	loaded := map[string]*source.File{}
	for _, d := range diags.Diags {
		fmt.Fprintln(os.Stderr, d)
		if d.Pos.IsValid() {
			f := file
			if d.Pos.File != "" && (file == nil || d.Pos.File != file.Name) {
				if lf, ok := loaded[d.Pos.File]; ok {
					f = lf
				} else if src, err := os.ReadFile(d.Pos.File); err == nil {
					f = source.NewFile(d.Pos.File, src)
					loaded[d.Pos.File] = f
				}
			}
			line := ""
			if f != nil {
				line = f.LineText(d.Pos.Line)
			}
			if line != "" {
				fmt.Fprintln(os.Stderr, "  "+line)
				col := d.Pos.Col
				if col < 1 {
					col = 1
				}
				fmt.Fprintln(os.Stderr, "  "+strings.Repeat(" ", col-1)+"^")
			}
		}
	}
	if diags.HasErrors() {
		return 1
	}
	return 0
}

// emitJSON writes v as compact JSON to stdout and returns the given exit code.
func emitJSON(v any, code int) int {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 2
	}
	os.Stdout.Write(b)
	fmt.Println()
	return code
}

// jsonIOError builds a BuildResult that reports a file/IO failure, so that
// `--json` always produces a parseable document.
func jsonIOError(name string, err error, opts ic10.Options) ic10.BuildResult {
	return ic10.BuildResult{
		APIVersion: ic10.APIVersion,
		Lines:      []string{},
		Limits:     ic10.LimitsFor(opts),
		Diagnostics: []ic10.Diagnostic{{
			Severity: "error",
			Code:     "io-error",
			File:     name,
			Message:  err.Error(),
		}},
	}
}
