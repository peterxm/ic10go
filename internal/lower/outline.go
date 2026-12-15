package lower

import (
	"ic10go/internal/ast"
	"ic10go/internal/ir"
	"ic10go/internal/sema"
)

// outlinedFunc is a user function emitted once as an IC10 subroutine and called
// with jal / j ra instead of being inlined at every call site.
type outlinedFunc struct {
	fi       *sema.FuncInfo
	entry    *ir.Block
	epilogue *ir.Block
	params   []*ir.Reg
	result   *ir.Reg
}

// PlanOutlines chooses which user functions to outline. Inlining duplicates a
// function body at every call site; outlining costs a `jal` plus argument moves
// per call but emits the body once. That trade favours outlining when a
// function is called several times and has a non-trivial body.
//
// Non-leaf functions are eligible too (D3a): the body is emitted once with every
// function it calls inlined into it, so a single return-address register stays
// safe. Functions with low-level labels/goto/call/ret anywhere in their reachable
// call graph are excluded: inlining such a callee would put a `jal`/label inside
// the outlined body.
func PlanOutlines(info *sema.Info, noOutline bool) map[string]bool {
	if noOutline {
		return nil
	}
	calls := map[string]int{}
	// info.Funcs includes main, so counting every function body covers the
	// whole program exactly once.
	for _, fi := range info.Funcs {
		forEachCall(fi.Decl.Body, func(c *ast.CallExpr) {
			if id, ok := c.Fun.(*ast.Ident); ok {
				if _, isFunc := info.Funcs[id.Name]; isFunc {
					calls[id.Name]++
				}
			}
		})
	}

	labeled := computeLabeledFuncs(info)
	out := map[string]bool{}
	for name, fi := range info.Funcs {
		if calls[name] < 2 || !outlinable(info, fi, labeled) {
			continue
		}
		out[name] = true
	}
	return out
}

// outlinable reports whether a function can safely be emitted as a subroutine.
// labeled is the transitively-computed set of functions whose reachable body
// contains a low-level label/goto/call/ret.
func outlinable(info *sema.Info, fi *sema.FuncInfo, labeled map[string]bool) bool {
	// A multi-value function is always inlined: IC10's calling convention has a
	// single result register, so it is emitted at each call site instead.
	if len(fi.Decl.Results) > 0 {
		return false
	}
	if labeled[fi.Decl.Name.Name] {
		return false
	}
	return countStatements(fi.Decl.Body) >= 2
}

// countStatements counts the statements in a function body, depth first.
func countStatements(body *ast.BlockStmt) int {
	n := 0
	walkStmt(body, func(ast.Stmt) { n++ })
	return n
}

// forEachCall visits every call expression in a function body, including calls
// nested in conditions, assignments and returns.
func forEachCall(body *ast.BlockStmt, visit func(*ast.CallExpr)) {
	expr := func(e ast.Expr) {
		walkExpr(e, func(x ast.Expr) {
			if c, ok := x.(*ast.CallExpr); ok {
				visit(c)
			}
		})
	}
	var stmt func(ast.Stmt)
	stmt = func(s ast.Stmt) {
		if s == nil {
			return
		}
		switch v := s.(type) {
		case *ast.BlockStmt:
			for _, st := range v.List {
				stmt(st)
			}
		case *ast.ExprStmt:
			expr(v.X)
		case *ast.AssignStmt:
			expr(v.Lhs)
			expr(v.Rhs)
		case *ast.IncDecStmt:
			expr(v.X)
		case *ast.IfStmt:
			stmt(v.Init)
			expr(v.Cond)
			stmt(v.Then)
			stmt(v.Else)
		case *ast.ForStmt:
			stmt(v.Init)
			if v.Cond != nil {
				expr(v.Cond)
			}
			stmt(v.Post)
			stmt(v.Body)
		case *ast.RangeStmt:
			expr(v.X)
			stmt(v.Body)
		case *ast.SwitchStmt:
			stmt(v.Init)
			if v.Tag != nil {
				expr(v.Tag)
			}
			for _, c := range v.Cases {
				for _, e := range c.Exprs {
					expr(e)
				}
				for _, st := range c.Body {
					stmt(st)
				}
			}
		case *ast.ReturnStmt:
			if v.Result != nil {
				expr(v.Result)
			}
			for _, r := range v.Results {
				expr(r)
			}
		case *ast.DeclStmt:
			switch d := v.Decl.(type) {
			case *ast.VarDecl:
				if d.Value != nil {
					expr(d.Value)
				}
			case *ast.ConstDecl:
				if d.Value != nil {
					expr(d.Value)
				}
			}
		}
	}
	stmt(body)
}

// walkStmt visits every statement in a tree, depth first.
func walkStmt(s ast.Stmt, visit func(ast.Stmt)) {
	if s == nil {
		return
	}
	visit(s)
	switch v := s.(type) {
	case *ast.BlockStmt:
		for _, st := range v.List {
			walkStmt(st, visit)
		}
	case *ast.IfStmt:
		walkStmt(v.Init, visit)
		walkStmt(v.Then, visit)
		walkStmt(v.Else, visit)
	case *ast.ForStmt:
		walkStmt(v.Init, visit)
		walkStmt(v.Post, visit)
		walkStmt(v.Body, visit)
	case *ast.RangeStmt:
		walkStmt(v.Body, visit)
	case *ast.SwitchStmt:
		walkStmt(v.Init, visit)
		for _, c := range v.Cases {
			for _, st := range c.Body {
				walkStmt(st, visit)
			}
		}
	}
}

// walkExpr visits every expression in a tree, depth first.
func walkExpr(e ast.Expr, visit func(ast.Expr)) {
	if e == nil {
		return
	}
	visit(e)
	switch v := e.(type) {
	case *ast.UnaryExpr:
		walkExpr(v.X, visit)
	case *ast.BinaryExpr:
		walkExpr(v.X, visit)
		walkExpr(v.Y, visit)
	case *ast.ParenExpr:
		walkExpr(v.X, visit)
	case *ast.CallExpr:
		walkExpr(v.Fun, visit)
		for _, a := range v.Args {
			walkExpr(a, visit)
		}
	case *ast.SelectorExpr:
		walkExpr(v.X, visit)
	case *ast.IndexExpr:
		walkExpr(v.X, visit)
		walkExpr(v.Index, visit)
	case *ast.TernaryExpr:
		walkExpr(v.Cond, visit)
		walkExpr(v.Then, visit)
		walkExpr(v.Else, visit)
	}
}

// computeLabeledFuncs marks user functions whose body (or the body of any
// function they call) contains a low-level label. Inlining or unrolling such a
// function twice would duplicate the label, so callers must not do it.
func computeLabeledFuncs(info *sema.Info) map[string]bool {
	labeled := map[string]bool{}
	for name, fi := range info.Funcs {
		walkStmt(fi.Decl.Body, func(s ast.Stmt) {
			switch s.(type) {
			case *ast.LabelStmt, *ast.GotoStmt, *ast.CallStmt, *ast.RetStmt:
				labeled[name] = true
			}
		})
	}
	for changed := true; changed; {
		changed = false
		for name, fi := range info.Funcs {
			if labeled[name] {
				continue
			}
			forEachCall(fi.Decl.Body, func(c *ast.CallExpr) {
				if id, ok := c.Fun.(*ast.Ident); ok && labeled[id.Name] {
					labeled[name] = true
					changed = true
				}
			})
		}
	}
	return labeled
}
