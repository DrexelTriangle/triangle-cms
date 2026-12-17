# Behavioural model of the CMS server (phase 1: static inventory)

This folder is a static model of what `server/` does: every route, what it
reads and writes, what else it touches, and which state machines it drives.
Phase 1 is static only. No server code was changed to build it.

| file | what | how it is made |
|---|---|---|
| [`inventory.json`](inventory.json) | Machine-readable inventory: routes, middleware, background goroutines, startup tasks, `cmd/` binaries, every query site, a table index, unreached functions. | generated |
| [`inventory.md`](inventory.md) | The same as tables, plus one Mermaid graph per area (route → handler → DB function → table, and side effects). | generated |
| [`state-machines.md`](state-machines.md) | Entities whose state changes: states, transitions, triggers, guards, DB writes. Phase 3 turns these into TLA+. | written by hand from the code, with file:line evidence |
| [`findings.md`](findings.md) | Candidate cuts and optimisations with evidence, the telemetry phase 2 pulled, and a verdict for each "confirm" item (§7, §8). | written by hand |
| [`telemetry.md`](telemetry.md) | Phase 2: read-only production data (14-day Prometheus and Loki, MariaDB `SELECT`s). Per-route counts and latency ranked by rate × p95, zero-traffic routes, table sizes, and a Loki spot-check. Every number cites its query. | collected 2026-12-17 through the fleet-readonly agent |
| [`cuts.md`](cuts.md) | Phase 2 plan: code that can be removed (lines and files) and speed work (queries and ms saved × traffic), marked safe or "Sachin's call". | written by hand from the two files above |

## Regenerating

The generator is [`tools/cmsmodel`](../../tools/cmsmodel), a separate Go module
(it never touches `server/go.mod` or the production image). From the repo root:

```bash
go -C tools/cmsmodel run . -repo ../..          # rewrite inventory.json + inventory.md
go -C tools/cmsmodel run . -repo ../.. -check   # exit 1 if the committed files are stale
```

It takes about ten seconds. The output is deterministic (sorted, repo-relative
paths, no timestamps), so a clean run reproduces the committed files byte for
byte, and a diff after a server change shows exactly which routes changed.

## How it works

1. `go/packages` loads `server/...` (no tests), and `go/ssa` builds SSA for it.
2. The call graph is VTA (variable type analysis) seeded with CHA. Two kinds of
   edge are cut because they are noise for a per-route model: `ServeHTTP` and
   handler-shaped function values (which would make every route reach every
   other route through the middleware), and interface calls to `Error`,
   `String` and similar, which VTA resolves to every implementation.
   Closures a function builds and module functions it passes as values count
   as reached, because the code that calls them later is outside the walk.
3. Routes come from the AST of `internal/routes.Register`: the pattern, the
   middleware wrappers peeled off the handler expression (local variables like
   `authMW` are resolved to what they are assigned), and whether the call sits
   inside `if verifier != nil`.
4. From each root, a breadth-first walk over module functions carries four
   sticky flags: inside a loop, holding a `*sql.Tx`, inside a goroutine, and a
   constant bound to a `table` parameter (for the `crud.go` helpers).
5. A query site is any `database/sql` call (`Query*`, `Exec*`, `Prepare*`,
   `Begin*`, `Commit`, `Rollback`) on `*sql.DB/Tx/Conn/Stmt`, or on a module
   interface with those methods (`execer`, `queryRower`). The SQL text is
   rebuilt from constants, `+`/`+=` chains, `fmt.Sprintf`, single-return string
   builders, and `TableSchema("x")` (read from `schema/x.sql`). What stays
   unknown is written `{expr}`.
6. Side effects are calls into the sidecar clients (embeddings, imaging,
   scraper), Slack, Akismet, the Cloudflare purger, the mailer, OIDC,
   `activity.LogRequest`, Prometheus, `os` file calls, `http.Client`, and `go`
   statements.

## Limits (read before trusting a number)

- **Over-approximate.** Every branch counts. A route that reads table X only on
  an error path still lists X. Counts are upper bounds on what a request can
  do, not what a typical request does. Phase 2 supplies the frequencies.
- **Loop = textual.** A query is `loop:` when it, or a call on the path to it,
  sits in a `for`/`range` body. Retry loops and `for rows.Next()` drains both
  count. Each loop finding in `findings.md` was read by hand.
- **`repeated_db_calls`** lists functions with queries that are called from more
  than one call site in a route's reach. Sites on exclusive branches show up
  too, so these are leads, not proof of a duplicate read.
- **`activity.LogRequest`** writes to `cms_activity` through the slog tee
  (`activity.StoreHandler` → `SQLStore.Write`). That edge goes through
  `slog.Default()` and is invisible to the call graph, so it is added by hand
  (marked `synthetic`).
- **Unreached functions** are relative to the roots found (routes, middleware,
  goroutines in `main`, startup calls, `cmd/` mains, package `init`, and
  stdlib-called interface methods). Test-only callers are not roots, so a
  function used only by tests shows as unreached; that is deliberate.
- **Without OIDC** (`OIDC_ISSUER_URL` unset), `authMW` is the identity function.
  The `registered` field says what each route does in that mode.
