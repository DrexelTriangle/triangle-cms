# Behavioural model of the CMS server

What each route and background job of `server/` may do, worked out from the
source, and the problems that turned up while working it out.

| file | what | kept current by |
|---|---|---|
| [`contract.txt`](contract.txt) | One line per route and job: who may call it, which tables it writes and whether in a transaction, and what it sets off (cache purge, mail, sidecars, activity log). | generated; `-check` fails when it differs from the code |
| [`findings.md`](findings.md) | Problems that are still open, and the PRs that fix the others. | by hand: delete a row when its fix merges |
| [`state-machines.md`](state-machines.md) | Articles, media and sessions: states, transitions, open races. | by hand |
| [`tla/`](tla/README.md) | TLA+ specs of the newsletter send, section counts, scheduler, embeddings, sessions, polls and classifieds. | by hand, when a function it lists changes; CI re-runs TLC then |
| [`cuts.md`](cuts.md) | Code to remove and speed work, with what each is worth and what is waiting on a decision. | by hand: delete a row when it ships or is turned down |
| [`telemetry.md`](telemetry.md) | Two weeks of production traffic from December 2026, the "before" for the speed work. | never: it is a dated snapshot |

## Using the contract

```bash
go -C tools/cmsmodel run . -repo ../..          # rewrite contract.txt
go -C tools/cmsmodel run . -repo ../.. -check   # exit 1 and print the lines that differ
go -C tools/cmsmodel run . -repo ../.. -json    # everything: SQL text, line numbers, loops, call paths
```

It takes about ten seconds. The file has no line numbers, so it changes only
when what the code may do changes. In review, read its diff as the answer to:

- Did a route lose its login or role check?
- Did an edit stop purging the cache, or stop reaching the activity log?
- Did a write move out of its transaction?
- Did a public GET start writing?
- Is there a new function that only tests call?

None of these needs a database to check. Most of the CMS tests that would
notice need `CMS_TEST_DSN`, which CI does not set.

CI runs `-check` on every PR (the `route-contract` job). When it fails and the
change is intended, run the first command and commit the file.

## How it works

`tools/cmsmodel` is its own Go module, so it never touches `server/go.mod` or
the image. It builds SSA and a call graph (VTA, seeded with CHA) for
`server/...`, reads the routes and their middleware from `routes.Register`, and
walks from each handler and background goroutine to every `database/sql` call
and outside call it can reach. It fails if it finds a route or middleware it
cannot read, rather than leaving it out.

## Limits

- **Every branch counts.** A write on an error path is still listed. The
  contract says what a route may do, not what a typical request does.
- **It sees that a purge happens, not which pages.** The same goes for
  conditions: a check inside a handler, such as the role check on article
  writes, is not visible.
- **Middleware has its own section.** A route's line leaves out what its
  middleware does: the login check can renew or delete a session, on public
  pages too.
- **A database handle that a function returns as an interface** is not
  recognised, so a write through it inside a transaction would look safe.
- **`?` as a table** means the SQL is built in a way the tool cannot read.
- **The activity log** goes through `slog`, which the call graph cannot follow,
  so calls to `activity.LogRequest` are recognised by name.
- **Goroutines in `main.run` are the background jobs.** Startup tasks and
  `cmd/` binaries are only in the `-json` output.
