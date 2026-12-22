package main

import (
	"fmt"
	"go/token"
	"go/types"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// state is a function as reached along some path. The flags are sticky down
// the path: once inside a loop, a transaction or a goroutine, every callee is.
type state struct {
	fn    *ssa.Function
	loop  bool
	tx    bool
	async bool
	table string // constant bound to a `table` parameter on the way in
}

type edge struct {
	site   string
	callee *ssa.Function
	inLoop bool
	passTx bool // a *sql.Tx is among the arguments
	passDB bool // a *sql.DB or *sql.Conn is
	isGo   bool
	table  string
	// callback: the function called was handed to fn, so the call graph lists
	// what every caller in the program hands it.
	callback bool
}

// reach walks the call graph from fn over module functions and collects what
// the walk can do. shallow stops at fn's own instructions.
func (a *analyzer) reach(fn *ssa.Function, shallow bool) Reach {
	if fn == nil { // external handler (swagger, promhttp): nothing of ours runs
		return Reach{DBOps: []*DBOp{}, SideEffects: []*SideEffect{}, Tables: []string{}}
	}
	var r Reach
	seen := map[state]bool{}
	funcs := map[*ssa.Function]bool{}
	ops := map[string]*DBOp{}
	effects := map[string]*SideEffect{}
	callSites := map[*ssa.Function]map[string]bool{}
	tables := map[string]bool{}

	queued := map[*ssa.Function]bool{fn: true}
	queue := []state{{fn: fn}}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if seen[s] {
			continue
		}
		seen[s] = true
		funcs[s.fn] = true
		a.reachedEver[s.fn] = true

		for _, site := range a.dbSite[s.fn] {
			q := a.sites[site.id]
			op := &DBOp{Query: site.id}
			switch {
			case site.recv == "Tx":
				op.Tx = "yes"
			case site.recv == "DB" || site.recv == "Conn":
				op.Tx = "no"
			case s.tx:
				op.Tx = "yes"
			default:
				op.Tx = "caller"
			}
			op.Cardinality = cardinality(site.method, q.RW)
			if site.inLoop || s.loop {
				op.Cardinality = "loop:" + op.Cardinality
			}
			if s.async {
				op.Via = "goroutine"
			}
			if site.table && s.table != "" {
				op.Via = strings.TrimSpace(op.Via + " table=" + s.table)
			}
			key := op.Query + "|" + op.Tx + "|" + op.Cardinality + "|" + op.Via
			ops[key] = op
			if q.RW == "write" || q.RW == "ddl" || q.RW == "read-lock" {
				r.Writes = r.Writes || q.RW != "read-lock"
			}
			if q.Verb == "BEGIN" {
				r.OpensTx = true
			}
			if strings.HasPrefix(op.Cardinality, "loop:") {
				r.Loops = true
			}
			for _, t := range q.Tables {
				tables[t] = true
			}
			if site.table && s.table != "" {
				tables[s.table] = true
			}
		}
		if shallow && s.fn == fn {
			continue
		}
		edges := a.edges(s.fn)
		// Of the callbacks a site may call, this root's own are the ones it has
		// already built or named on the way here. Follow the rest only when
		// there are none, as for a callback made before the root started.
		ownCallback := map[string]bool{}
		for _, e := range edges {
			if e.callback && queued[e.callee] {
				ownCallback[e.site] = true
			}
		}
		for _, e := range edges {
			if e.callback && ownCallback[e.site] && !queued[e.callee] {
				continue
			}
			if se := a.sideEffect(e); se != nil {
				se.Loop = e.inLoop || s.loop
				effects[se.Kind+"|"+se.Call+"|"+se.Pos] = se
				if se.Kind == "activity-log" {
					a.activityWrite(ops, tables, s)
					r.Writes = true
				}
			}
			if shallow || !a.inModuleFn(e.callee) {
				continue
			}
			if callSites[e.callee] == nil {
				callSites[e.callee] = map[string]bool{}
			}
			callSites[e.callee][e.site] = true
			next := state{fn: e.callee, loop: s.loop || e.inLoop, tx: e.passTx || hasTxParam(e.callee) || (s.tx && !e.passDB), async: s.async || e.isGo, table: e.table}
			if next.table == "" && s.table != "" && hasTableParam(e.callee) {
				next.table = s.table
			}
			queued[next.fn] = true
			queue = append(queue, next)
		}
	}

	r.Functions = len(funcs)
	for _, k := range sortedKeys(ops) {
		r.DBOps = append(r.DBOps, ops[k])
	}
	for _, k := range sortedKeys(effects) {
		r.SideEffects = append(r.SideEffects, effects[k])
	}
	for f, sites := range callSites {
		if len(a.dbSite[f]) > 0 && len(sites) > 1 {
			r.Repeated = append(r.Repeated, fmt.Sprintf("%s (%d call sites)", fname(f), len(sites)))
		}
	}
	sort.Strings(r.Repeated)
	r.Tables = sortedKeys(tables)
	if r.DBOps == nil {
		r.DBOps = []*DBOp{}
	}
	if r.SideEffects == nil {
		r.SideEffects = []*SideEffect{}
	}
	return r
}

func cardinality(method, rw string) string {
	switch {
	case rw == "ddl":
		return "ddl"
	case strings.HasPrefix(method, "QueryRow"):
		return "single"
	case strings.HasPrefix(method, "Query"):
		return "list"
	case strings.HasPrefix(method, "Exec"):
		return "exec"
	case strings.HasPrefix(method, "Begin"):
		return "begin"
	case strings.HasPrefix(method, "Prepare"):
		return "prepare"
	}
	return method
}

// activityWrite models activity.LogRequest -> slog -> StoreHandler -> SQLStore.Write.
func (a *analyzer) activityWrite(ops map[string]*DBOp, tables map[string]bool, s state) {
	for id, q := range a.sites {
		if q.Func != "(*activity.SQLStore).Write" {
			continue
		}
		card := "exec"
		if s.loop {
			card = "loop:exec"
		}
		op := &DBOp{Query: id, Tx: "no", Cardinality: card, Via: "activity.LogRequest -> slog tee (synthetic)"}
		ops[id+"|activity|"+card] = op
		for _, t := range q.Tables {
			tables[t] = true
		}
	}
}

func hasTableParam(fn *ssa.Function) bool {
	for _, p := range fn.Params {
		if p.Name() == "table" {
			return true
		}
	}
	return false
}

// edges lists fn's outgoing calls plus the module functions it takes the
// value of (closures it builds, functions it passes as callbacks), which are
// called later by code the walk does not enter.
func (a *analyzer) edges(fn *ssa.Function) []edge {
	var out []edge
	ref := func(v ssa.Value, pos token.Pos) {
		f, ok := v.(*ssa.Function)
		if !ok || !a.inModuleFn(f) {
			return
		}
		if isHandlerSig(f.Signature) && f.Parent() == nil {
			return // a named handler passed as a value is another route
		}
		out = append(out, edge{site: a.pos(pos) + "#ref", callee: f, inLoop: a.inLoop(fn, pos)})
	}
	node := a.cg.Nodes[fn]
	bySite := map[ssa.CallInstruction][]*ssa.Function{}
	if node != nil {
		for _, e := range node.Out {
			bySite[e.Site] = append(bySite[e.Site], e.Callee.Func)
		}
	}
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			pos := instr.Pos()
			if ci, ok := instr.(ssa.CallInstruction); ok {
				common := ci.Common()
				callees := bySite[ci]
				if sc := common.StaticCallee(); sc != nil && len(callees) == 0 {
					callees = []*ssa.Function{sc}
				}
				if common.StaticCallee() == nil && isHTTPDispatch(common) {
					continue // next.ServeHTTP / handler func values: not this route's code
				}
				if common.IsInvoke() && ifaceMethod[common.Method.Name()] && common.Method.Name() != "Write" {
					// err.Error(), x.String(), ...: VTA resolves these to every
					// implementation in the program, which is noise, not reach.
					continue
				}
				_, isGo := instr.(*ssa.Go)
				callback := false
				switch common.Value.(type) {
				case *ssa.Parameter, *ssa.FreeVar:
					callback = !common.IsInvoke()
				}
				passTx, passDB := false, false
				for _, arg := range common.Args {
					ref(arg, pos) // before the call, which may call it back
					switch sqlHandle(arg) {
					case "Tx":
						passTx = true
					case "DB", "Conn":
						passDB = true
					}
				}
				sort.Slice(callees, func(i, j int) bool { return fname(callees[i]) < fname(callees[j]) })
				for _, c := range callees {
					out = append(out, edge{site: a.pos(pos) + "#" + fmt.Sprint(int(pos)), callee: c, inLoop: a.inLoop(fn, pos), passTx: passTx, passDB: passDB, isGo: isGo, table: constTableArg(c, common), callback: callback})
				}
				continue
			}
			// Function values: closures and callbacks.
			var ops []*ssa.Value
			ops = instr.Operands(ops)
			for _, v := range ops {
				if v != nil && *v != nil {
					ref(*v, pos)
				}
			}
		}
	}
	return out
}

func constTableArg(callee *ssa.Function, c *ssa.CallCommon) string {
	args := c.Args
	params := callee.Params
	if len(args) != len(params) {
		return ""
	}
	for i, p := range params {
		if p.Name() != "table" {
			continue
		}
		if k, ok := args[i].(*ssa.Const); ok && k.Value != nil {
			return strings.Trim(k.Value.ExactString(), `"`)
		}
	}
	return ""
}

// sqlHandle names the database/sql type of v ("Tx", "DB", "Conn"), or "". It
// looks through the conversion that passing one as an interface (execer) adds.
func sqlHandle(v ssa.Value) string {
	if mi, ok := v.(*ssa.MakeInterface); ok {
		v = mi.X
	}
	return sqlHandleType(v.Type())
}

func sqlHandleType(t types.Type) string {
	p, ok := t.(*types.Pointer)
	if !ok {
		return ""
	}
	n, ok := p.Elem().(*types.Named)
	if !ok || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "database/sql" {
		return ""
	}
	return n.Obj().Name()
}

// hasTxParam reports whether fn is handed a transaction, as the callback of a
// run-in-a-transaction helper is.
func hasTxParam(fn *ssa.Function) bool {
	for _, p := range fn.Params {
		if sqlHandleType(p.Type()) == "Tx" {
			return true
		}
	}
	return false
}

func isHTTPDispatch(c *ssa.CallCommon) bool {
	if c.IsInvoke() {
		return c.Method.Name() == "ServeHTTP"
	}
	sig, ok := c.Value.Type().Underlying().(*types.Signature)
	return ok && isHandlerSig(sig)
}

func isHandlerSig(sig *types.Signature) bool {
	if sig.Params().Len() != 2 || sig.Results().Len() != 0 {
		return false
	}
	return types.TypeString(sig.Params().At(0).Type(), nil) == "net/http.ResponseWriter" &&
		types.TypeString(sig.Params().At(1).Type(), nil) == "*net/http.Request"
}

var fileWrites = map[string]bool{"Create": true, "OpenFile": true, "WriteFile": true, "Remove": true, "RemoveAll": true,
	"Rename": true, "MkdirAll": true, "Mkdir": true, "Chmod": true, "Chown": true, "Link": true, "Symlink": true,
	"CreateTemp": true, "MkdirTemp": true, "Truncate": true}
var fileReads = map[string]bool{"Open": true, "ReadFile": true, "Stat": true, "Lstat": true, "ReadDir": true}

// sideEffect classifies a call edge that leaves the request's own logic.
func (a *analyzer) sideEffect(e edge) *SideEffect {
	c := e.callee
	pkg := ""
	if c.Pkg != nil {
		pkg = c.Pkg.Pkg.Path()
	} else if c.Origin() != nil && c.Origin().Pkg != nil {
		pkg = c.Origin().Pkg.Pkg.Path()
	} else if c.Parent() != nil && c.Parent().Pkg != nil {
		pkg = c.Parent().Pkg.Pkg.Path()
	}
	pos, _, _ := strings.Cut(e.site, "#")
	name := fname(c)
	recv := ""
	if c.Signature.Recv() != nil {
		recv = types.TypeString(c.Signature.Recv().Type(), func(p *types.Package) string { return p.Name() })
	}
	kind := ""
	switch {
	case e.isGo:
		kind = "goroutine"
	case pkg == modPath+"/internal/embeddings" && strings.Contains(recv, "Client"):
		kind = "embeddings-sidecar"
	case pkg == modPath+"/internal/imaging" && strings.Contains(recv, "Client"):
		kind = "imaging-sidecar"
	case pkg == modPath+"/internal/imaging" && strings.Contains(recv, "Index") && c.Name() != "Run":
		kind = "variant-index (in-memory)"
	case pkg == modPath+"/internal/scraper" && strings.Contains(recv, "Client"):
		kind = "scraper-sidecar"
	case pkg == modPath+"/internal/slack" && recv != "":
		kind = "slack"
	case pkg == modPath+"/internal/akismet" && recv != "":
		kind = "akismet"
	case pkg == modPath+"/internal/cdnpurge" && recv != "":
		kind = "cdn-purge"
	case pkg == modPath+"/internal/mailer" && recv != "":
		kind = "mail"
	case pkg == modPath+"/internal/activity" && c.Name() == "LogRequest":
		kind = "activity-log"
	case pkg == modPath+"/internal/metrics" || strings.HasPrefix(pkg, "github.com/prometheus/client_golang"):
		if c.Name() == "Inc" || c.Name() == "Add" || c.Name() == "Observe" || c.Name() == "Set" || c.Name() == "Dec" {
			kind = "metrics"
		}
	case pkg == modPath+"/internal/auth" && (c.Name() == "ExchangeCode" || c.Name() == "RefreshTokens" || strings.Contains(c.Name(), "Token")):
		kind = "oidc-http"
	case strings.HasPrefix(pkg, "github.com/coreos/go-oidc") && (c.Name() == "Verify" || c.Name() == "UserInfo"):
		kind = "oidc-verify"
	case pkg == "os" && fileWrites[c.Name()] && recv == "":
		kind = "file-write"
	case pkg == "os" && fileReads[c.Name()] && recv == "":
		kind = "file-read"
	case pkg == "path/filepath" && (c.Name() == "Walk" || c.Name() == "WalkDir"):
		kind = "file-walk"
	case pkg == "net/http" && recv == "*http.Client" && (c.Name() == "Do" || c.Name() == "Get" || c.Name() == "Post" || c.Name() == "Head" || c.Name() == "PostForm"):
		kind = "http-out"
	case pkg == "net/http" && recv == "" && (c.Name() == "Get" || c.Name() == "Post" || c.Name() == "Head"):
		kind = "http-out"
	case pkg == "time" && c.Name() == "AfterFunc":
		kind = "timer"
	case pkg == "os/exec":
		kind = "exec"
	}
	if kind == "" {
		return nil
	}
	return &SideEffect{Kind: kind, Call: name, Pos: pos}
}

// unreached lists module functions no root reaches, and their query sites.
func (a *analyzer) unreached() ([]FuncRef, []string) {
	mainPkg := a.prog.ImportedPackage(modPath)
	if mainPkg != nil {
		a.reach(mainPkg.Func("main"), false)
	}
	for _, p := range a.prog.AllPackages() {
		if inModule(p.Pkg.Path()) {
			if init := p.Func("init"); init != nil {
				a.reach(init, false)
			}
		}
	}
	// Methods the standard library calls through an interface (slog.Handler,
	// error, Stringer, ...) are entry points the call graph cannot see.
	for fn := range a.loops {
		if ifaceMethod[fn.Name()] && fn.Signature.Recv() != nil && !a.reachedEver[fn] {
			a.reach(fn, false)
		}
	}
	var out []FuncRef
	var qs []string
	for fn := range a.loops {
		if a.reachedEver[fn] || fn.Synthetic != "" {
			continue
		}
		if fn.Parent() != nil && !a.reachedEver[fn.Parent()] {
			continue // report the outer function only
		}
		if ifaceMethod[fn.Name()] && fn.Signature.Recv() != nil {
			continue // satisfies an interface stdlib calls (fmt, json, sql, sort)
		}
		out = append(out, FuncRef{Func: fname(fn), Pos: a.pos(fn.Pos())})
		for _, s := range a.dbSite[fn] {
			qs = append(qs, s.id)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Pos < out[j].Pos || (out[i].Pos == out[j].Pos && out[i].Func < out[j].Func)
	})
	sort.Strings(qs)
	return out, qs
}

var ifaceMethod = map[string]bool{"Error": true, "String": true, "MarshalJSON": true, "UnmarshalJSON": true,
	"Scan": true, "Value": true, "ServeHTTP": true, "Write": true, "WriteHeader": true, "Header": true,
	"Flush": true, "Unwrap": true, "Len": true, "Less": true, "Swap": true, "Read": true, "Close": true,
	"Is": true, "Hijack": true, "ReadFrom": true, "Format": true, "MarshalText": true, "UnmarshalText": true,
	"Enabled": true, "Handle": true, "WithAttrs": true, "WithGroup": true, "RoundTrip": true}

// tableIndex inverts the reaches: table -> who reads / writes it.
func tableIndex(m *Model) map[string]*TableUsage {
	idx := map[string]*TableUsage{}
	get := func(t string) *TableUsage {
		if idx[t] == nil {
			idx[t] = &TableUsage{ReadBy: []string{}, WrittenBy: []string{}}
		}
		return idx[t]
	}
	add := func(who string, r Reach) {
		reads, writes := map[string]bool{}, map[string]bool{}
		for _, op := range r.DBOps {
			q := m.Queries[op.Query]
			ts := q.Tables
			if strings.Contains(op.Via, "table=") {
				_, t, _ := strings.Cut(op.Via, "table=")
				ts = append(append([]string{}, ts...), t)
			}
			for _, t := range ts {
				if strings.HasPrefix(t, "{") {
					continue
				}
				switch {
				case q.RW == "read" || q.RW == "read-lock":
					reads[t] = true
				case (q.RW == "write" || q.RW == "ddl") && q.Target != "" && t != q.Target && !strings.Contains(op.Via, "table="):
					reads[t] = true // UPDATE a JOIN b: b is only read
				case q.RW == "write" || q.RW == "ddl":
					writes[t] = true
				}
			}
		}
		for t := range reads {
			get(t).ReadBy = append(get(t).ReadBy, who)
		}
		for t := range writes {
			get(t).WrittenBy = append(get(t).WrittenBy, who)
		}
	}
	for _, r := range m.Routes {
		add(r.Method+" "+r.Path, r.Reach)
	}
	for _, list := range [][]*Root{m.Middleware, m.Background, m.Startup, m.Commands} {
		for _, r := range list {
			add(r.Kind+": "+r.Name, r.Reach)
		}
	}
	schema := map[string]bool{}
	for _, t := range m.SchemaTables {
		schema[t] = true
		get(t)
	}
	for t, u := range idx {
		u.InSchema = schema[t]
		sort.Strings(u.ReadBy)
		sort.Strings(u.WrittenBy)
	}
	return idx
}
