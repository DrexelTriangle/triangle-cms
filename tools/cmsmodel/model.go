package main

import "golang.org/x/tools/go/ssa"

// Model is the whole inventory. Every slice is sorted before rendering so a
// clean run reproduces the committed files byte for byte.
type Model struct {
	Notes            []string               `json:"notes"`
	GlobalMiddleware []string               `json:"global_middleware"`
	Routes           []*Route               `json:"routes"`
	Middleware       []*Root                `json:"middleware"`
	Background       []*Root                `json:"background"`
	Startup          []*Root                `json:"startup"`
	Commands         []*Root                `json:"commands"`
	Queries          map[string]*Query      `json:"queries"`
	Tables           map[string]*TableUsage `json:"tables"`
	SchemaTables     []string               `json:"schema_tables"`
	Unreached        []FuncRef              `json:"unreached_functions"`
	UnreachedQueries []string               `json:"unreached_queries"`
}

// FuncRef names a function and where it is defined.
type FuncRef struct {
	Func string `json:"func"`
	Pos  string `json:"pos"`
}

// Route is one mux registration from internal/routes.Register.
type Route struct {
	Method     string   `json:"method"`
	Path       string   `json:"path"`
	Area       string   `json:"area"`
	Registered string   `json:"registered"`
	Middleware []string `json:"middleware"`
	Auth       string   `json:"auth"`
	RateLimit  string   `json:"rate_limit,omitempty"`
	Handler    FuncRef  `json:"handler"`
	RegPos     string   `json:"registered_at"`
	Reach

	fn *ssa.Function
}

// Root is anything that is not a route but runs code: a middleware, a
// goroutine started at boot, a startup task, or a cmd/ binary.
type Root struct {
	Name    string  `json:"name"`
	Kind    string  `json:"kind"`
	Entry   FuncRef `json:"entry"`
	Trigger string  `json:"trigger,omitempty"`
	Reach

	fn      *ssa.Function
	shallow bool // only the entry function's own query sites
}

// Reach is what a root can transitively do.
type Reach struct {
	Functions   int           `json:"reached_functions"`
	DBOps       []*DBOp       `json:"db_ops"`
	SideEffects []*SideEffect `json:"side_effects"`
	Repeated    []string      `json:"repeated_db_calls,omitempty"`
	Tables      []string      `json:"tables"`
	Writes      bool          `json:"writes"`
	OpensTx     bool          `json:"opens_tx"`
	Loops       bool          `json:"has_loop_queries"`
}

// DBOp is one query site as reached from a particular root.
type DBOp struct {
	Query       string `json:"q"`
	Tx          string `json:"tx"`
	Cardinality string `json:"cardinality"`
	Via         string `json:"via,omitempty"`
}

// Query is one database/sql call site in the server.
type Query struct {
	Func     string   `json:"func"`
	Pos      string   `json:"pos"`
	Method   string   `json:"method"`
	Receiver string   `json:"receiver"`
	SQL      string   `json:"sql,omitempty"`
	Verb     string   `json:"verb"`
	RW       string   `json:"rw"`
	Tables   []string `json:"tables,omitempty"`
	// Target is the table a write modifies; its other Tables are only read.
	Target  string `json:"target,omitempty"`
	Dynamic bool   `json:"dynamic,omitempty"`
	// TablesGuessed: the SQL was too dynamic to parse, so Tables comes from
	// the SQL-looking string literals of the enclosing function.
	TablesGuessed bool `json:"tables_guessed,omitempty"`
}

// SideEffect is a call that leaves the process or the request: a sidecar, a
// third-party API, the activity log, metrics, the filesystem, a goroutine.
type SideEffect struct {
	Kind string `json:"kind"`
	Call string `json:"call"`
	Pos  string `json:"pos"`
	Loop bool   `json:"loop,omitempty"`
}

// TableUsage indexes who touches a table.
type TableUsage struct {
	ReadBy    []string `json:"read_by"`
	WrittenBy []string `json:"written_by"`
	InSchema  bool     `json:"in_schema_sql"`
}
