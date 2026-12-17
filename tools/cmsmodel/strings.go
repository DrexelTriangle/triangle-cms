package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// resolveString reconstructs the run-time value of a string expression as far
// as static analysis allows. Parts that cannot be known are written {expr}.
// dyn reports whether any such hole remains.
func (a *analyzer) resolveString(fn *ssa.Function, e ast.Expr, depth int) (text string, dyn bool) {
	if depth > 6 {
		return "{" + a.srcOf(e) + "}", true
	}
	f := a.fileOf(e.Pos())
	if f == nil {
		return "{" + a.srcOf(e) + "}", true
	}
	info := a.info[f]
	if tv, ok := info.Types[e]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value), false
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return a.resolveString(fn, x.X, depth)
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			// Same depth: a long a + b + c chain is one expression.
			l, d1 := a.resolveString(fn, x.X, depth)
			r, d2 := a.resolveString(fn, x.Y, depth)
			return l + r, d1 || d2
		}
	case *ast.CallExpr:
		name := a.calleeName(info, x)
		switch {
		case name == "database.TableSchema" && len(x.Args) == 1:
			// The canonical DDL, go:embedded from schema/<table>.sql.
			if tv, ok := info.Types[x.Args[0]]; ok && tv.Value != nil {
				t := constant.StringVal(tv.Value)
				if b, err := os.ReadFile(filepath.Join(a.repo, "server/internal/database/schema", t+".sql")); err == nil {
					return string(b), false
				}
			}
			return "CREATE TABLE IF NOT EXISTS {" + a.srcOf(x.Args[0]) + "} /* schema/*.sql */", true
		case strings.HasSuffix(name, ".BuildOrderLimit") && len(x.Args) > 0:
			s, _ := a.resolveString(fn, x.Args[0], depth+1)
			return s + " {ORDER BY … LIMIT …}", true
		}
		if s, ok := a.returnedString(fn, info, x, depth); ok {
			return s, true
		}
		if name == "fmt.Sprintf" && len(x.Args) > 0 {
			format, _ := a.resolveString(fn, x.Args[0], depth+1)
			args := x.Args[1:]
			i := 0
			out := verbFmt.ReplaceAllStringFunc(format, func(v string) string {
				if v == "%%" {
					return "%"
				}
				if i < len(args) {
					s, _ := a.resolveString(fn, args[i], depth+1)
					i++
					return s
				}
				return "{?}"
			})
			return out, true // Sprintf output is assembled at run time
		}
	case *ast.Ident:
		obj := info.Uses[x]
		v, ok := obj.(*types.Var)
		if !ok {
			break
		}
		if v.Parent() == v.Pkg().Scope() {
			// Package-level var: use its initialiser.
			if init := a.pkgVarInit(v); init != nil {
				return a.resolveString(fn, init, depth+1)
			}
			break
		}
		if name := v.Name(); name == "table" {
			return "{table}", true
		}
		if s, ok := a.localString(fn, x, v, depth); ok {
			return s, true
		}
	}
	return "{" + a.srcOf(e) + "}", true
}

var verbFmt = regexp.MustCompile(`%(?:\[[0-9]+\])?[-+# 0-9.*]*[a-zA-Z%]`)

// localString follows a local variable back to its definition in the
// enclosing function, including `+=` appends, in source order.
func (a *analyzer) localString(fn *ssa.Function, use *ast.Ident, v *types.Var, depth int) (string, bool) {
	body := a.enclosingBody(use.Pos())
	if body == nil {
		return "", false
	}
	info := a.info[a.fileOf(use.Pos())]
	var parts []string
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil || n.Pos() >= use.Pos() {
			return false
		}
		if n.End() > use.Pos() {
			return true // the use sits inside this statement (x = f(x)): look deeper only
		}
		switch s := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range s.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || i >= len(s.Rhs) || len(s.Lhs) != len(s.Rhs) {
					continue
				}
				if info.Defs[id] != v && info.Uses[id] != v {
					continue
				}
				txt, _ := a.resolveString(fn, s.Rhs[i], depth+1)
				switch s.Tok {
				case token.ADD_ASSIGN:
					parts = append(parts, txt)
				default:
					parts = []string{txt}
				}
				found = true
			}
		case *ast.ValueSpec:
			for i, id := range s.Names {
				if info.Defs[id] == v && i < len(s.Values) {
					txt, _ := a.resolveString(fn, s.Values[i], depth+1)
					parts = []string{txt}
					found = true
				}
			}
		}
		return true
	})
	if !found {
		return "", false
	}
	return strings.Join(parts, ""), true
}

// returnedString resolves a call to a module function that builds SQL and
// returns it from a single return statement.
func (a *analyzer) returnedString(fn *ssa.Function, info *types.Info, c *ast.CallExpr, depth int) (string, bool) {
	var id *ast.Ident
	switch f := c.Fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return "", false
	}
	obj, ok := info.Uses[id].(*types.Func)
	if !ok || obj.Pkg() == nil || !inModule(obj.Pkg().Path()) {
		return "", false
	}
	sig := obj.Type().(*types.Signature)
	if sig.Results().Len() == 0 || types.TypeString(sig.Results().At(0).Type(), nil) != "string" {
		return "", false
	}
	decl, _ := a.findFunc(obj.Pkg().Path(), obj.Name())
	if decl == nil || decl.Body == nil {
		return "", false
	}
	var rets []ast.Expr
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if r, ok := n.(*ast.ReturnStmt); ok && len(r.Results) > 0 {
			rets = append(rets, r.Results[0])
		}
		return true
	})
	if len(rets) != 1 {
		return "", false
	}
	s, _ := a.resolveString(fn, rets[0], depth+1)
	return s, true
}

// literalTables collects the tables named by SQL-looking string literals in
// fn's own body.
func (a *analyzer) literalTables(fn *ssa.Function) []string {
	syn := fn.Syntax()
	if syn == nil {
		return nil
	}
	seen := map[string]bool{}
	ast.Inspect(syn, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil || !sqlish.MatchString(s) {
			return true
		}
		for _, t := range tablesOf(s) {
			seen[t] = true
		}
		return true
	})
	return sortedKeys(seen)
}

var sqlish = regexp.MustCompile(`(?i)\b(SELECT|INSERT\s+INTO|UPDATE|DELETE\s+FROM)\b`)

func (a *analyzer) pkgVarInit(v *types.Var) ast.Expr {
	for _, f := range a.files {
		info := a.info[f]
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, sp := range g.Specs {
				vs, ok := sp.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, id := range vs.Names {
					if info.Defs[id] == v && i < len(vs.Values) {
						return vs.Values[i]
					}
				}
			}
		}
	}
	return nil
}

func (a *analyzer) calleeName(info *types.Info, c *ast.CallExpr) string {
	var id *ast.Ident
	switch f := c.Fun.(type) {
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.Ident: // same-package call
		id = f
	default:
		return ""
	}
	if obj, ok := info.Uses[id].(*types.Func); ok && obj.Pkg() != nil {
		return obj.Pkg().Name() + "." + obj.Name()
	}
	return ""
}

func (a *analyzer) fileOf(p token.Pos) *ast.File {
	tf := a.fset.File(p)
	if tf == nil {
		return nil
	}
	return a.files[tf.Name()]
}

// enclosingBody is the innermost function body containing p.
func (a *analyzer) enclosingBody(p token.Pos) *ast.BlockStmt {
	f := a.fileOf(p)
	if f == nil {
		return nil
	}
	var best *ast.BlockStmt
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil || p < n.Pos() || p >= n.End() {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body != nil {
				best = x.Body
			}
		case *ast.FuncLit:
			best = x.Body
		}
		return true
	})
	return best
}

func (a *analyzer) srcOf(n ast.Node) string {
	tf := a.fset.File(n.Pos())
	if tf == nil {
		return "?"
	}
	b := a.src[tf.Name()]
	s, e := tf.Offset(n.Pos()), tf.Offset(n.End())
	if b == nil || s < 0 || e > len(b) || s > e {
		return "?"
	}
	out := wsRe.ReplaceAllString(string(b[s:e]), " ")
	if len(out) > 80 {
		out = out[:80] + "…"
	}
	return out
}
