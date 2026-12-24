package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// routes walks internal/routes.Register and returns one Route per mux.Handle
// or mux.HandleFunc call, in registration order.
func (a *analyzer) routes() ([]*Route, error) {
	decl, info := a.findFunc(modPath+"/internal/routes", "Register")
	if decl == nil {
		return nil, fmt.Errorf("routes.Register not found")
	}
	locals := a.middlewareLocals(decl, info)

	var out []*Route
	var walk func(stmts []ast.Stmt, oidcOnly bool)
	walk = func(stmts []ast.Stmt, oidcOnly bool) {
		for _, st := range stmts {
			switch s := st.(type) {
			case *ast.IfStmt:
				walk(s.Body.List, oidcOnly || requiresVerifier(s.Cond, info))
				if blk, ok := s.Else.(*ast.BlockStmt); ok {
					walk(blk.List, oidcOnly)
				}
			case *ast.BlockStmt:
				walk(s.List, oidcOnly)
			case *ast.ExprStmt:
				call, ok := s.X.(*ast.CallExpr)
				if !ok {
					continue
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Handle" && sel.Sel.Name != "HandleFunc") || len(call.Args) != 2 {
					continue
				}
				if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "mux" {
					continue
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok {
					continue
				}
				pattern, _ := strconv.Unquote(lit.Value)
				r := &Route{RegPos: a.pos(call.Pos())}
				r.Method, r.Path, _ = strings.Cut(pattern, " ")
				if r.Path == "" {
					r.Method, r.Path = "ANY", pattern
				}
				r.Registered = "always"
				if oidcOnly {
					r.Registered = "only when OIDC is configured (verifier != nil)"
				}
				a.unwrapHandler(call.Args[1], info, locals, r)
				r.Area = areaOf(r.Path)
				r.Auth, r.RateLimit = authOf(r.Middleware)
				r.Registered += "; " + withoutOIDC(r, oidcOnly)
				out = append(out, r)
			}
		}
	}
	walk(decl.Body.List, false)

	// Self-checks, so a refactor of Register fails the generator loudly
	// instead of silently dropping or misclassifying routes.
	total := 0
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Handle" || sel.Sel.Name == "HandleFunc") {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "mux" {
					total++
				}
			}
		}
		return true
	})
	if total != len(out) {
		return nil, fmt.Errorf("routes.Register has %d mux.Handle calls but %d were extracted; teach routes() the new statement shape", total, len(out))
	}
	for _, r := range out {
		if r.Handler.Func == "" || strings.HasSuffix(r.Handler.Func, "(unresolved)") {
			return nil, fmt.Errorf("%s %s: cannot read its handler %s; teach unwrapHandler() the new shape", r.Method, r.Path, r.Handler.Func)
		}
		for _, m := range r.Middleware {
			name, _, _ := strings.Cut(m, "(")
			if !knownMiddleware[name] {
				return nil, fmt.Errorf("%s %s: unknown middleware %q; add it to knownMiddleware and authOf", r.Method, r.Path, m)
			}
		}
	}
	return out, nil
}

var knownMiddleware = map[string]bool{"RequireAuth": true, "OptionalAuth": true, "RequireAdmin": true, "RequireEditor": true, "RateLimitByIP": true}

// requiresVerifier reports whether an if condition is `verifier != nil` (in
// either order), resolved through type info rather than source text.
func requiresVerifier(cond ast.Expr, info *types.Info) bool {
	b, ok := cond.(*ast.BinaryExpr)
	if !ok || b.Op != token.NEQ {
		return false
	}
	isVerifier := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && info.Uses[id] != nil && info.Uses[id].Name() == "verifier"
	}
	isNil := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == "nil"
	}
	return (isVerifier(b.X) && isNil(b.Y)) || (isNil(b.X) && isVerifier(b.Y))
}

// middlewareLocals maps the local middleware variables of Register (authMW,
// adminOnly, ...) to what they can be: "RequireAuth", "identity", ...
func (a *analyzer) middlewareLocals(decl *ast.FuncDecl, info *types.Info) map[string][]string {
	locals := map[string][]string{}
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != len(as.Rhs) {
			return true
		}
		for i, l := range as.Lhs {
			id, ok := l.(*ast.Ident)
			if !ok {
				continue
			}
			label := ""
			switch r := as.Rhs[i].(type) {
			case *ast.FuncLit:
				label = "identity"
			case *ast.SelectorExpr:
				label = r.Sel.Name
			case *ast.CallExpr:
				if sel, ok := r.Fun.(*ast.SelectorExpr); ok {
					label = sel.Sel.Name
				}
			}
			if label != "" {
				locals[id.Name] = append(locals[id.Name], label)
			}
		}
		return true
	})
	return locals
}

func (a *analyzer) unwrapHandler(e ast.Expr, info *types.Info, locals map[string][]string, r *Route) {
	switch x := ast.Unparen(e).(type) {
	case *ast.CallExpr:
		switch f := x.Fun.(type) {
		case *ast.Ident: // local middleware var
			labels := locals[f.Name]
			label := f.Name
			for _, l := range labels {
				if l != "identity" {
					label = l
				}
			}
			r.Middleware = append(r.Middleware, label)
			if len(x.Args) == 1 {
				a.unwrapHandler(x.Args[0], info, locals, r)
			}
			return
		case *ast.CallExpr: // middleware.RateLimitByIP(5, time.Minute)(h)
			r.Middleware = append(r.Middleware, strings.TrimPrefix(a.srcOf(f), "middleware."))
			if len(x.Args) == 1 {
				a.unwrapHandler(x.Args[0], info, locals, r)
			}
			return
		case *ast.SelectorExpr:
			obj := info.Uses[f.Sel]
			if tn, ok := obj.(*types.TypeName); ok && tn.Name() == "HandlerFunc" && len(x.Args) == 1 {
				a.unwrapHandler(x.Args[0], info, locals, r) // conversion
				return
			}
			if fnObj, ok := obj.(*types.Func); ok {
				if fnObj.Pkg() != nil && fnObj.Pkg().Name() == "middleware" && len(x.Args) == 1 {
					r.Middleware = append(r.Middleware, fnObj.Name())
					a.unwrapHandler(x.Args[0], info, locals, r)
					return
				}
				a.setHandler(fnObj, r)
				return
			}
		}
	case *ast.SelectorExpr:
		if fnObj, ok := info.Uses[x.Sel].(*types.Func); ok {
			a.setHandler(fnObj, r)
			return
		}
		if v, ok := info.Uses[x.Sel].(*types.Var); ok && v.Pkg() != nil {
			r.Handler = FuncRef{Func: v.Pkg().Name() + "." + v.Name() + " (external)", Pos: ""}
			return
		}
	}
	r.Handler = FuncRef{Func: a.srcOf(e) + " (unresolved)"}
}

func (a *analyzer) setHandler(obj *types.Func, r *Route) {
	if obj.Pkg() == nil || !inModule(obj.Pkg().Path()) {
		r.Handler = FuncRef{Func: obj.Pkg().Name() + "." + obj.Name() + " (external)"}
		return
	}
	fn := a.prog.FuncValue(obj)
	r.Handler = FuncRef{Func: fname(fn), Pos: a.pos(fn.Pos())}
	r.fn = fn
}

func authOf(mw []string) (auth, rate string) {
	auth = "public"
	for _, m := range mw {
		switch {
		case m == "RequireAdmin":
			auth = "admin"
		case m == "RequireEditor":
			if auth != "admin" {
				auth = "editor or admin"
			}
		case m == "RequireAuth":
			if auth == "public" || auth == "optional session" {
				auth = "signed in (any role)"
			}
		case m == "OptionalAuth":
			if auth == "public" {
				auth = "optional session"
			}
		case strings.HasPrefix(m, "RateLimitByIP"):
			rate = m
		}
	}
	return auth, rate
}

func withoutOIDC(r *Route, oidcOnly bool) string {
	if oidcOnly {
		return "absent without OIDC"
	}
	switch r.Auth {
	case "admin", "editor or admin":
		return "without OIDC: authMW is identity, role check sees no user -> 401/403"
	case "signed in (any role)":
		return "without OIDC: authMW is identity -> OPEN to anonymous callers"
	case "optional session":
		return "without OIDC: anonymous view only"
	}
	return "unaffected by OIDC"
}

var areaRules = []struct{ prefix, area string }{
	{"/v1/auth", "auth"}, {"/v1/users", "auth"},
	{"/v1/article-previews", "articles"}, {"/v1/articles/{slug}/comments", "comments"},
	{"/v1/articles", "articles"}, {"/v1/authors", "articles"}, {"/v1/sitemap", "articles"},
	{"/v1/search", "articles"}, {"/v1/sections", "articles"}, {"/v1/subsections", "articles"},
	{"/v1/developing-stories", "articles"},
	{"/v1/comments", "comments"},
	{"/v1/media", "media"}, {"/v1/gallery", "media"}, {"/v1/embeds", "media"},
	{"/v1/taxonomy", "taxonomy"}, {"/v1/tags", "taxonomy"}, {"/v1/settings/taxonomy", "taxonomy"},
	{"/v1/poll", "polls"}, {"/v1/quiz", "polls"}, {"/v1/wordangle", "polls"},
	{"/v1/classifieds", "classifieds"}, {"/v1/integrations/slack", "classifieds"},
	{"/v1/newsletter", "newsletter"},
	{"/v1/settings", "settings"}, {"/v1/homepage", "settings"}, {"/v1/legacy-redirects", "settings"},
	{"/v1/seo", "settings"}, {"/v1/activity", "settings"},
}

func areaOf(path string) string {
	for _, r := range areaRules {
		if strings.HasPrefix(path, r.prefix) {
			return r.area
		}
	}
	return "ops"
}

func (a *analyzer) findFunc(pkgPath, name string) (*ast.FuncDecl, *types.Info) {
	for _, f := range a.files {
		info := a.info[f]
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Name.Name != name {
				continue
			}
			if obj := info.Defs[fd.Name]; obj != nil && obj.Pkg().Path() == pkgPath {
				return fd, info
			}
		}
	}
	return nil, nil
}

// globalMiddleware reads the middleware.Chain(mux, ...) call in main.go.
func (a *analyzer) globalMiddleware() []string {
	var out []string
	for _, f := range a.files {
		info := a.info[f]
		if f.Name.Name != "main" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || a.calleeName(info, c) != "middleware.Chain" {
				return true
			}
			for _, arg := range c.Args[1:] {
				out = append(out, strings.TrimPrefix(a.srcOf(arg), "middleware."))
			}
			return false
		})
	}
	return out
}

// middlewareRoots analyses each middleware function a route or the global
// chain uses.
func (a *analyzer) middlewareRoots(routes []*Route) []*Root {
	used := map[string]bool{}
	for _, m := range a.globalMiddleware() {
		used[m] = true
	}
	for _, r := range routes {
		for _, m := range r.Middleware {
			name, _, _ := strings.Cut(m, "(")
			used[name] = true
		}
	}
	var out []*Root
	for _, name := range sortedKeys(used) {
		decl, info := a.findFunc(modPath+"/internal/middleware", name)
		if decl == nil {
			continue
		}
		fn := a.prog.FuncValue(info.Defs[decl.Name].(*types.Func))
		out = append(out, &Root{Name: name, Kind: "middleware", Entry: FuncRef{fname(fn), a.pos(fn.Pos())}, fn: fn})
	}
	return out
}

// mainRoots finds the goroutines main.run starts and the startup tasks main.main runs.
func (a *analyzer) mainRoots() (bg, startup []*Root) {
	mainPkg := a.prog.ImportedPackage(modPath)
	if mainPkg == nil {
		return nil, nil
	}
	for _, name := range []string{"run", "main"} {
		fn := mainPkg.Func(name)
		for _, g := range a.goStmts(fn) {
			g.Trigger = "goroutine started by main." + name + " at boot; runs until shutdown"
			bg = append(bg, g)
		}
	}
	mainFn := mainPkg.Func("main")
	seen := map[*ssa.Function]bool{}
	type call struct {
		pos token.Pos
		fn  *ssa.Function
	}
	var calls []call
	for _, b := range mainFn.Blocks {
		for _, instr := range b.Instrs {
			c, ok := instr.(*ssa.Call)
			if !ok {
				continue
			}
			callee := c.Common().StaticCallee()
			if callee == nil || !a.inModuleFn(callee) || callee.Pkg == mainPkg || seen[callee] {
				continue
			}
			seen[callee] = true
			calls = append(calls, call{c.Pos(), callee})
		}
	}
	sort.Slice(calls, func(i, j int) bool { return calls[i].pos < calls[j].pos })
	for i, c := range calls {
		startup = append(startup, &Root{
			Name: fmt.Sprintf("%02d %s", i+1, fname(c.fn)), Kind: "startup",
			Entry:   FuncRef{fname(c.fn), a.pos(c.pos)},
			Trigger: "main.main, before the server listens (fatal on error unless noted in code)",
			fn:      c.fn,
		})
	}
	startup = append(startup, &Root{
		Name: fmt.Sprintf("%02d main.main (inline queries)", len(calls)+1), Kind: "startup",
		Entry: FuncRef{"main", a.pos(mainFn.Pos())}, Trigger: "main.main", fn: mainFn, shallow: true,
	})
	return bg, startup
}

// goStmts lists the go statements in fn and its closures.
func (a *analyzer) goStmts(fn *ssa.Function) []*Root {
	var out []*Root
	var visit func(f *ssa.Function)
	visit = func(f *ssa.Function) {
		for _, b := range f.Blocks {
			for _, instr := range b.Instrs {
				g, ok := instr.(*ssa.Go)
				if !ok {
					continue
				}
				targets := a.calleesAt(f, g)
				label := a.goLabel(g.Pos())
				for _, t := range targets {
					out = append(out, &Root{Name: label, Kind: "background", Entry: FuncRef{fname(t), a.pos(g.Pos())}, fn: t})
				}
			}
		}
		for _, an := range f.AnonFuncs {
			visit(an)
		}
	}
	visit(fn)
	return out
}

func (a *analyzer) calleesAt(f *ssa.Function, site ssa.CallInstruction) []*ssa.Function {
	if c := site.Common().StaticCallee(); c != nil {
		return []*ssa.Function{c}
	}
	var out []*ssa.Function
	if n := a.cg.Nodes[f]; n != nil {
		for _, e := range n.Out {
			if e.Site == site {
				out = append(out, e.Callee.Func)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return fname(out[i]) < fname(out[j]) })
	return out
}

func (a *analyzer) goLabel(p token.Pos) string {
	f := a.fileOf(p)
	var label string
	ast.Inspect(f, func(n ast.Node) bool {
		if g, ok := n.(*ast.GoStmt); ok && g.Pos() == p {
			label = a.srcOf(g.Call)
			if lit, ok := g.Call.Fun.(*ast.FuncLit); ok {
				// Name a `go func() { ... x.Run(ctx) }()` by the call it wraps.
				ast.Inspect(lit.Body, func(m ast.Node) bool {
					if c, ok := m.(*ast.CallExpr); ok {
						if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Run" {
							label = "go func(){ " + a.srcOf(c) + " }"
							return false
						}
					}
					return true
				})
			}
			return false
		}
		return true
	})
	if label == "" {
		label = "go statement"
	}
	return label
}

// commandRoots are the main functions of server/cmd/*.
func (a *analyzer) commandRoots() []*Root {
	var out []*Root
	for _, p := range a.prog.AllPackages() {
		path := p.Pkg.Path()
		if !strings.HasPrefix(path, modPath+"/cmd/") || p.Pkg.Name() != "main" {
			continue
		}
		fn := p.Func("main")
		out = append(out, &Root{
			Name: strings.TrimPrefix(path, modPath+"/"), Kind: "command", Entry: FuncRef{fname(fn), a.pos(fn.Pos())},
			Trigger: "run by hand (go run ./" + strings.TrimPrefix(path, modPath+"/") + "); not part of the server binary", fn: fn,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var createRe = regexp.MustCompile("(?i)CREATE\\s+TABLE\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?`?([A-Za-z_][A-Za-z0-9_]*)`?")

// schemaTables lists the tables the canonical DDL in schema/*.sql creates.
func (a *analyzer) schemaTables() []string {
	seen := map[string]bool{}
	matches, _ := filepath.Glob(filepath.Join(a.repo, "server/internal/database/schema/*.sql"))
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		for _, c := range createRe.FindAllStringSubmatch(string(b), -1) {
			seen[c[1]] = true
		}
	}
	return sortedKeys(seen)
}
