// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package immutable provides a go/analysis analyzer that enforces immutability
// after creation for struct types annotated with a "// +immutable" doc comment.
package immutable

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/cfg"
)

// Analyzer reports mutations to struct types marked with "// +immutable"
// outside the unescaped construction scope of the creating function.
var Analyzer = &analysis.Analyzer{
	Name:      "immutable",
	Doc:       "check that structs marked // +immutable are not mutated after creation",
	Requires:  []*analysis.Analyzer{inspect.Analyzer, ctrlflow.Analyzer},
	FactTypes: []analysis.Fact{new(immutableFact)},
	Run:       run,
}

type immutableFact struct{}

func (*immutableFact) AFact()         {}
func (*immutableFact) String() string { return "immutable" }

type varState uint8

const (
	// Absence from varStates represents a non-local or aliased variable, which
	// sits above varFresh and varEscaped in the join lattice.
	varFresh varState = 1 + iota
	varEscaped
)

type varStates map[*types.Var]varState

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	cfgs := pass.ResultOf[ctrlflow.Analyzer].(*ctrlflow.CFGs)

	exportImmutableTypes(pass, insp)

	// Check package-level var initializers for address-of-field expressions.
	pkgChecker := &funcChecker{pass: pass, state: make(varStates)}
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				for _, val := range spec.(*ast.ValueSpec).Values {
					pkgChecker.walkExpr(val, true)
				}
			}
		}
	}

	insp.Preorder([]ast.Node{(*ast.FuncDecl)(nil), (*ast.FuncLit)(nil)}, func(n ast.Node) {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if fn.Body != nil {
				analyzeFunc(pass, cfgs.FuncDecl(fn), fn.Type, fn.Body)
			}
		case *ast.FuncLit:
			analyzeFunc(pass, cfgs.FuncLit(fn), fn.Type, fn.Body)
		}
	})

	return nil, nil
}

func exportImmutableTypes(pass *analysis.Pass, insp *inspector.Inspector) {
	insp.Preorder([]ast.Node{(*ast.GenDecl)(nil)}, func(n ast.Node) {
		decl := n.(*ast.GenDecl)
		if decl.Tok != token.TYPE {
			return
		}
		for _, spec := range decl.Specs {
			ts := spec.(*ast.TypeSpec)
			if !hasImmutableMarker(ts.Doc) && (len(decl.Specs) != 1 || !hasImmutableMarker(decl.Doc)) {
				continue
			}
			if tn, ok := pass.TypesInfo.Defs[ts.Name].(*types.TypeName); ok && !tn.IsAlias() {
				if _, isStruct := tn.Type().Underlying().(*types.Struct); isStruct {
					pass.ExportObjectFact(tn, &immutableFact{})
				}
			}
		}
	})
}

func hasImmutableMarker(cg *ast.CommentGroup) bool {
	if cg == nil {
		return false
	}
	for _, c := range cg.List {
		if strings.TrimSpace(strings.TrimPrefix(c.Text, "//")) == "+immutable" {
			return true
		}
	}
	return false
}

func analyzeFunc(pass *analysis.Pass, g *cfg.CFG, fnType *ast.FuncType, body *ast.BlockStmt) {
	if g == nil || len(g.Blocks) == 0 {
		return
	}

	fc := &funcChecker{
		pass:            pass,
		rangeAssigns:    make(map[ast.Expr]bool),
		selectAssignLHS: make(map[ast.Expr]bool),
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		switch s := n.(type) {
		case *ast.RangeStmt:
			if s.Tok == token.ASSIGN {
				if s.Key != nil {
					fc.rangeAssigns[s.Key] = true
				}
				if s.Value != nil {
					fc.rangeAssigns[s.Value] = true
				}
			}
		case *ast.CommClause:
			if as, ok := s.Comm.(*ast.AssignStmt); ok && len(as.Lhs) > 0 {
				fc.selectAssignLHS[as.Lhs[0]] = true
			}
		}
		return true
	})

	entryState := make(varStates)
	if fnType != nil && fnType.Results != nil {
		for _, field := range fnType.Results.List {
			for _, name := range field.Names {
				if v, ok := pass.TypesInfo.Defs[name].(*types.Var); ok && immutableStruct(pass, v.Type()) != nil {
					entryState[v] = varFresh
				}
			}
		}
	}

	inStates := make([]varStates, len(g.Blocks))
	inStates[0] = entryState

	// Run forward may-escape analysis to a fixed point over live CFG blocks.
	for changed := true; changed; {
		changed = false
		for _, b := range g.Blocks {
			if !b.Live || inStates[b.Index] == nil {
				continue
			}
			fc.state = maps.Clone(inStates[b.Index])
			for _, node := range b.Nodes {
				fc.step(node, false)
			}
			for _, succ := range b.Succs {
				if !succ.Live {
					continue
				}
				if inStates[succ.Index] == nil {
					inStates[succ.Index] = maps.Clone(fc.state)
					changed = true
				} else if joinStates(inStates[succ.Index], fc.state) {
					changed = true
				}
			}
		}
	}

	// Report diagnostics once per block from the converged entry states.
	for _, b := range g.Blocks {
		if !b.Live || inStates[b.Index] == nil {
			continue
		}
		fc.state = maps.Clone(inStates[b.Index])
		for _, node := range b.Nodes {
			fc.step(node, true)
		}
	}
}

func joinStates(dst, src varStates) bool {
	changed := false
	for v, d := range dst {
		s, ok := src[v]
		if !ok {
			delete(dst, v)
			changed = true
		} else if s > d {
			dst[v] = s
			changed = true
		}
	}
	return changed
}

type funcChecker struct {
	pass            *analysis.Pass
	state           varStates
	rangeAssigns    map[ast.Expr]bool
	selectAssignLHS map[ast.Expr]bool
}

func (f *funcChecker) step(node ast.Node, report bool) {
	switch n := node.(type) {
	case *ast.ValueSpec:
		for _, val := range n.Values {
			f.walkExpr(val, report)
		}
		for i, name := range n.Names {
			v, ok := f.pass.TypesInfo.Defs[name].(*types.Var)
			if !ok || name.Name == "_" {
				continue
			}
			if (len(n.Values) == 0 && immutableStruct(f.pass, v.Type()) != nil) ||
				(len(n.Values) == len(n.Names) && isFreshCreation(f.pass, n.Values[i])) {
				f.state[v] = varFresh
			} else {
				delete(f.state, v)
			}
		}

	case *ast.AssignStmt:
		for _, rhs := range n.Rhs {
			f.walkExpr(rhs, report)
		}
		for i, lhs := range n.Lhs {
			if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && id.Name == "_" {
				continue
			}
			f.walkLHSExprs(lhs, report)
			var rhs ast.Expr
			if len(n.Rhs) == len(n.Lhs) {
				rhs = n.Rhs[i]
			}
			if n.Tok == token.DEFINE {
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
					if v, ok := f.pass.TypesInfo.Defs[id].(*types.Var); ok {
						if rhs != nil && isFreshCreation(f.pass, rhs) {
							f.state[v] = varFresh
						} else {
							delete(f.state, v)
						}
						continue
					}
				}
			}
			if n.Tok == token.ASSIGN || n.Tok == token.DEFINE {
				f.checkAssignLHS(lhs, rhs, report)
			} else {
				f.checkWrite(lhs, report)
			}
		}

	case *ast.IncDecStmt:
		f.walkLHSExprs(n.X, report)
		f.checkWrite(n.X, report)
	case *ast.ReturnStmt:
		for _, r := range n.Results {
			f.walkExpr(r, report)
		}
	case *ast.SendStmt:
		f.walkExpr(n.Chan, report)
		f.walkExpr(n.Value, report)
	case *ast.GoStmt:
		f.walkExpr(n.Call, report)
	case *ast.DeferStmt:
		f.walkExpr(n.Call, report)
	case *ast.ExprStmt:
		f.walkExpr(n.X, report)
	case ast.Expr:
		if f.selectAssignLHS[n] {
			return
		}
		if f.rangeAssigns[n] {
			f.walkLHSExprs(n, report)
			f.checkAssignLHS(n, nil, report)
			return
		}
		f.walkExpr(n, report)
	}
}

func (f *funcChecker) checkAssignLHS(lhs, rhs ast.Expr, report bool) {
	if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
		v, ok := f.pass.TypesInfo.Uses[id].(*types.Var)
		if !ok {
			return
		}
		if named := immutableStruct(f.pass, v.Type()); named != nil {
			if f.state[v] == varEscaped && report {
				f.pass.Reportf(lhs.Pos(), "cannot mutate immutable struct %s after it escapes", named.Obj().Name())
			}
			return
		}
		if isImmutablePtr(f.pass, v.Type()) {
			if rhs != nil && isFreshCreation(f.pass, rhs) {
				f.state[v] = varFresh
			} else {
				delete(f.state, v)
			}
		}
		return
	}
	f.checkWrite(lhs, report)
}

func (f *funcChecker) checkWrite(lhs ast.Expr, report bool) {
	named, base := f.immutableWriteTarget(lhs)
	if named == nil {
		return
	}
	if id, ok := unwrapIdentOrDeref(base); ok {
		if v, ok := f.pass.TypesInfo.Uses[id].(*types.Var); ok {
			switch f.state[v] {
			case varFresh:
				return
			case varEscaped:
				if report {
					f.pass.Reportf(lhs.Pos(), "cannot mutate immutable struct %s after it escapes", named.Obj().Name())
				}
				return
			}
		}
	}
	if report {
		f.pass.Reportf(lhs.Pos(), "cannot mutate immutable struct %s", named.Obj().Name())
	}
}

func (f *funcChecker) walkExpr(root ast.Expr, report bool) {
	if root == nil {
		return
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.Ident:
			if v, ok := f.pass.TypesInfo.Uses[e].(*types.Var); ok && f.state[v] == varFresh {
				f.state[v] = varEscaped
			}
			return false
		case *ast.SelectorExpr:
			if sel := f.pass.TypesInfo.Selections[e]; sel != nil {
				if sel.Kind() == types.FieldVal {
					f.walkFieldReadBase(e.X, report)
					return false
				}
				if sel.Kind() == types.MethodVal {
					if named := f.implicitFieldAddrTarget(e, sel); named != nil {
						if report {
							f.pass.Reportf(e.Pos(), "cannot take address of field of immutable struct %s", named.Obj().Name())
						}
						f.walkLHSExprs(e.X, report)
						return false
					}
				}
			}
		case *ast.SliceExpr:
			if t := f.pass.TypesInfo.TypeOf(e.X); t != nil {
				if _, isArr := t.Underlying().(*types.Array); isArr {
					if named, _ := f.immutableFieldTarget(e.X); named != nil {
						if report {
							f.pass.Reportf(e.Pos(), "cannot slice array field of immutable struct %s", named.Obj().Name())
						}
						f.walkLHSExprs(e.X, report)
						f.walkExpr(e.Low, report)
						f.walkExpr(e.High, report)
						f.walkExpr(e.Max, report)
						return false
					}
				}
			}
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				if named, _ := f.immutableFieldTarget(e.X); named != nil {
					if report {
						f.pass.Reportf(e.Pos(), "cannot take address of field of immutable struct %s", named.Obj().Name())
					}
					f.walkLHSExprs(e.X, report)
					return false
				}
			}
		case *ast.BinaryExpr:
			if e.Op == token.EQL || e.Op == token.NEQ {
				f.walkCompareOperand(e.X, report)
				f.walkCompareOperand(e.Y, report)
				return false
			}
		case *ast.FuncLit:
			ast.Inspect(e.Body, func(inner ast.Node) bool {
				if id, ok := inner.(*ast.Ident); ok {
					if v, ok := f.pass.TypesInfo.Uses[id].(*types.Var); ok && f.state[v] == varFresh {
						f.state[v] = varEscaped
					}
				}
				return true
			})
			return false
		}
		return true
	})
}

func (f *funcChecker) walkFieldReadBase(e ast.Expr, report bool) {
	if _, ok := unwrapIdentOrDeref(e); ok {
		return
	}
	if sel, ok := ast.Unparen(e).(*ast.SelectorExpr); ok {
		if info := f.pass.TypesInfo.Selections[sel]; info != nil && info.Kind() == types.FieldVal {
			f.walkFieldReadBase(sel.X, report)
			return
		}
	}
	f.walkExpr(e, report)
}

func (f *funcChecker) walkCompareOperand(e ast.Expr, report bool) {
	if _, ok := unwrapIdentOrDeref(e); ok {
		return
	}
	if u, ok := ast.Unparen(e).(*ast.UnaryExpr); ok && u.Op == token.AND {
		if _, ok := ast.Unparen(u.X).(*ast.Ident); ok {
			return
		}
	}
	f.walkExpr(e, report)
}

func (f *funcChecker) walkLHSExprs(e ast.Expr, report bool) {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
	case *ast.StarExpr:
		f.walkLHSExprs(e.X, report)
	case *ast.SelectorExpr:
		f.walkLHSExprs(e.X, report)
	case *ast.IndexExpr:
		f.walkLHSExprs(e.X, report)
		f.walkExpr(e.Index, report)
	default:
		f.walkExpr(e, report)
	}
}

func (f *funcChecker) implicitFieldAddrTarget(e *ast.SelectorExpr, sel *types.Selection) *types.Named {
	fn, ok := sel.Obj().(*types.Func)
	if !ok {
		return nil
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil
	}
	if _, isPtr := types.Unalias(sig.Recv().Type()).(*types.Pointer); !isPtr {
		return nil
	}

	cur := sel.Recv()
	var target *types.Named
	if _, isPtr := types.Unalias(cur).(*types.Pointer); !isPtr {
		target, _ = f.immutableFieldTarget(e.X)
	}

	idx := sel.Index()
	for _, fieldIdx := range idx[:len(idx)-1] {
		if target == nil {
			target = immutableStructOrPtr(f.pass, cur)
		}
		if ptr, ok := types.Unalias(cur).(*types.Pointer); ok {
			cur = ptr.Elem()
		}
		st, ok := cur.Underlying().(*types.Struct)
		if !ok {
			return nil
		}
		cur = st.Field(fieldIdx).Type()
		if _, isPtr := types.Unalias(cur).(*types.Pointer); isPtr {
			target = nil
		}
	}
	return target
}

func (f *funcChecker) immutableWriteTarget(lhs ast.Expr) (*types.Named, ast.Expr) {
	if star, ok := ast.Unparen(lhs).(*ast.StarExpr); ok {
		if named := immutableStruct(f.pass, f.pass.TypesInfo.TypeOf(star)); named != nil {
			return named, star.X
		}
		return nil, nil
	}
	return f.immutableFieldTarget(lhs)
}

func (f *funcChecker) immutableFieldTarget(e ast.Expr) (*types.Named, ast.Expr) {
	switch e := ast.Unparen(e).(type) {
	case *ast.IndexExpr:
		if t := f.pass.TypesInfo.TypeOf(e.X); t != nil {
			if _, isArr := t.Underlying().(*types.Array); isArr {
				return f.immutableFieldTarget(e.X)
			}
		}
	case *ast.SelectorExpr:
		if named := immutableStructOrPtr(f.pass, f.pass.TypesInfo.TypeOf(e.X)); named != nil {
			return named, e.X
		}
		if named := embeddedImmutableType(f.pass, e); named != nil {
			return named, e.X
		}
		if t := f.pass.TypesInfo.TypeOf(e.X); t != nil {
			if _, isPtr := types.Unalias(t).(*types.Pointer); !isPtr {
				return f.immutableFieldTarget(e.X)
			}
		}
	}
	return nil, nil
}

func embeddedImmutableType(pass *analysis.Pass, sel *ast.SelectorExpr) *types.Named {
	info := pass.TypesInfo.Selections[sel]
	if info == nil || info.Kind() != types.FieldVal || len(info.Index()) <= 1 {
		return nil
	}
	cur := info.Recv()
	for _, idx := range info.Index()[:len(info.Index())-1] {
		if ptr, ok := types.Unalias(cur).(*types.Pointer); ok {
			cur = ptr.Elem()
		}
		st, ok := cur.Underlying().(*types.Struct)
		if !ok {
			return nil
		}
		cur = st.Field(idx).Type()
		if named := immutableStructOrPtr(pass, cur); named != nil {
			return named
		}
	}
	return nil
}

func isFreshCreation(pass *analysis.Pass, e ast.Expr) bool {
	switch e := ast.Unparen(e).(type) {
	case *ast.CompositeLit:
		return immutableStruct(pass, pass.TypesInfo.TypeOf(e)) != nil
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			if lit, ok := ast.Unparen(e.X).(*ast.CompositeLit); ok {
				return immutableStruct(pass, pass.TypesInfo.TypeOf(lit)) != nil
			}
		}
	case *ast.CallExpr:
		if id, ok := ast.Unparen(e.Fun).(*ast.Ident); ok {
			if b, ok := pass.TypesInfo.ObjectOf(id).(*types.Builtin); ok && b.Name() == "new" {
				return isImmutablePtr(pass, pass.TypesInfo.TypeOf(e))
			}
		}
	}
	return false
}

func unwrapIdentOrDeref(e ast.Expr) (*ast.Ident, bool) {
	e = ast.Unparen(e)
	if id, ok := e.(*ast.Ident); ok {
		return id, true
	}
	if star, ok := e.(*ast.StarExpr); ok {
		if id, ok := ast.Unparen(star.X).(*ast.Ident); ok {
			return id, true
		}
	}
	return nil, false
}

func immutableStruct(pass *analysis.Pass, t types.Type) *types.Named {
	if t == nil {
		return nil
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || !pass.ImportObjectFact(named.Obj(), new(immutableFact)) {
		return nil
	}
	return named
}

func isImmutablePtr(pass *analysis.Pass, t types.Type) bool {
	if t == nil {
		return false
	}
	ptr, ok := types.Unalias(t).(*types.Pointer)
	return ok && immutableStruct(pass, ptr.Elem()) != nil
}

func immutableStructOrPtr(pass *analysis.Pass, t types.Type) *types.Named {
	if named := immutableStruct(pass, t); named != nil {
		return named
	}
	if t == nil {
		return nil
	}
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		return immutableStruct(pass, ptr.Elem())
	}
	return nil
}
