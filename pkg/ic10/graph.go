package ic10

import (
	"ic10go/internal/codegen"
	"ic10go/internal/diag"
	"ic10go/internal/ir"
)

// GraphResult is the control-flow graph of the chosen lowering: the IR function
// (basic blocks + terminators), the codegen block order, each block's 0-based
// start line in the emitted IC10, and the register colouring needed to render
// instruction text.
type GraphResult struct {
	Fn     *ir.Function
	Order  []*ir.Block
	Start  map[*ir.Block]int
	Colors map[*ir.Reg]int
}

// Graph compiles src and returns the control-flow graph of the same lowering
// CompileWithOptions would choose (including pragmas and candidate selection).
func Graph(name string, src []byte, opts Options) (*GraphResult, *diag.Bag, error) {
	opts = stackEnv(opts)
	opts = applyFileStackPragmas(src, opts)
	if !opts.Fast {
		opts.forceTree = dispatchTreePragma(src)
	}
	info, diags, private := parseAndCheck(name, src, opts)
	if info == nil || diags.HasErrors() {
		return nil, diags, nil
	}
	opts.PrivateStack = private
	res, err := compileInfo(info, opts, diags)
	if err != nil {
		return nil, diags, err
	}
	if res.plan == nil || res.Code == "" {
		return nil, diags, nil
	}
	fn, o, err := materializePlan(info, opts, res.plan)
	if err != nil {
		return nil, diags, err
	}
	_, colors, _, _, _, err := generateColored(fn, info, o)
	if err != nil {
		return nil, diags, err
	}
	order, start := codegen.Layout(fn, colors)
	return &GraphResult{Fn: fn, Order: order, Start: start, Colors: colors}, diags, nil
}
