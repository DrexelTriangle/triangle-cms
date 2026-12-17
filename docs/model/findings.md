# Findings: candidate cuts and optimisations (phase 1, static)

Every item has evidence (`file:line`, relative to `server/`) and one of two labels:

- **certain**: the code says so. No production data can change the conclusion,
  though it can change how much the item matters.
- **confirm**: the code allows it, but whether it happens, or how often, needs
  phase 2 telemetry. The query or metric that settles it is named.

Nothing here has been changed. Ranked within each section by likely impact.
Counts like "R=7" come from [`inventory.md`](inventory.md) and are upper bounds
(every branch counted).

## 1. Correctness and safety

These turned up while building the model. They are not optimisations, but
they come first because some of them are bugs.

| # | finding | evidence | label |
|---|---|---|---|
| S1 | **The embedding reconciler can stop re-embedding edited articles.** `StaleEmbeddingArticles` takes the 32 most recently modified rows with `mod_date >= e.updated_at`, then drops in Go those whose text hash has not changed. Every article save writes `mod_date`, even with no text change, and a no-op save never rewrites the embedding row. So 32 touched-but-unchanged articles fill the window forever, and a real text change ranked below them is never seen. | `internal/database/article_embeddings.go:149-178` (LIMIT at :159, hash filter at :176), `internal/handlers/handlers.go:2977-2978` | certain (logic); confirm size with Q5 |
| S2 | **`site_taxonomy.article_count` has two definitions.** Incremental updates count every non-archived article, drafts included (+1 on create and restore, -1 on archive, on the exact canonical slug only). The rebuild counts live articles only (published, not future, not archived) and adds descendants and aliases. The scheduler publishing an article, and PATCH publish/unpublish, adjust nothing. Counts drift between rebuilds. | increments `internal/handlers/handlers.go:2543`, `:3148`; decrement `:3090`; adjust query `:483-505`; rebuild predicate `internal/database/taxonomy.go:1191`; scheduler `internal/database/scheduling.go:58-91` | certain (definitions differ); confirm drift with Q4 |
| S3 | **Without OIDC, 36 always-registered routes are open to anyone.** `authMW` is the identity function when `OIDC_ISSUER_URL` is unset, and only 13 routes sit inside `if verifier != nil`. Comment moderation and delete, media upload, edit and fetch, Instagram import, and quiz and poll editing all run with no user. A few handlers check the user themselves (`UserFromContext` in `internal/handlers/classifieds.go` and `wordangle.go`); the rest do not. The startup log says the opposite ("protected routes are NOT registered"). Production sets OIDC, so this is a config trap (a misconfigured slot or a local stack exposed on a LAN), not a live hole. | `internal/routes/routes.go:36-39`; log `main.go:370-371`; list: `registered` field in `inventory.json` | certain |
| S4 | **`ReplaceArticleAuthors` leaks its transaction on insert failure.** Inside `if len(authorIDs) > 0`, `nextID, err := ...` declares a new `err`. Later `err = tx.ExecContext(...)` assignments in the loop set that inner variable, so the deferred `if err != nil { tx.Rollback() }` sees the outer, nil `err` and does not roll back. The tx is only released when the request context ends. | `internal/database/http_models.go:576-616` (shadow at :594, defer at :581) | certain |
| S5 | **Author link ids are allocated with `MAX(id)+1`.** Two concurrent article saves both read the same max, and one fails with a duplicate key (500). The table's `id` is AUTO_INCREMENT in every DDL in the repo, so the manual id is not needed. | `internal/database/http_models.go:568-574`, used at :594-600; DDL `internal/database/temp_schema.sql:3` | certain (race exists); confirm frequency with L3 |
| S6 | **No article write flow is one transaction.** Create is INSERT, then authors (own tx), then categories (DELETE then INSERT, no tx), then count +1. A failure part way leaves an article without authors or categories, and the client's retry creates a second article. | `internal/handlers/handlers.go:2526-2547`; `internal/database/article_categories.go:106-121` | certain |
| S7 | **PUT/PATCH can write to an archived article.** `ResolveArticleIDBySlug` falls back to any row, archived included, and `articleWhere` has no `archived_at` predicate, so the update lands on the archived row and returns 204. Restore then makes the edited row live at once. | `internal/database/http_models.go:903-908`; `internal/handlers/handlers.go:128-133` | confirm (Q8) |
| S8 | **Renames race on the target slug.** `rejectTakenSlug` checks, then the UPDATE writes. The edit lock is keyed on the source article, and create's `GET_LOCK` is not taken on rename, so two concurrent renames to one slug can both pass. | `internal/handlers/handlers.go:242-265`, `:148-214` | certain (race exists); impact depends on a unique index the ETL owns |
| S9 | **The scheduler skips the quiz gate.** Create, PUT and PATCH refuse to publish an article that embeds an unpublished quiz. A scheduled article goes live through the scheduler without that check. | `internal/handlers/quiz_references.go:75` (gate); `internal/database/scheduling.go:58-91` | certain |
| S11 | **Concurrent refreshes of one expired session can log the user out.** Two requests read the same refresh token. If the IdP rotates refresh tokens, the second refresh fails and DELETEs the session the first request just renewed. Public OptionalAuth GETs run this path too. | `internal/middleware/auth.go:89-109` | confirm (depends on Authentik rotation; count L2 `auth: deleting …` lines next to successful refreshes) |
| S12 | **An admin can demote the last admin, including themselves.** `PatchUser` validates the role but checks nothing else. | `internal/handlers/users.go:63-99`; `internal/database/users.go:341-344` | certain |
| S13 | **Newsletter test sends skip the status, lease and cap checks, but count toward the 1500/day cap.** A test of a sent issue still mails. | `internal/handlers/newsletters.go:327-389`; `internal/database/newsletter_send.go:283-285` | certain |
| S14 | **The OIDC login has no nonce, and the session cookie has no `Secure` flag in Go.** PKCE and `state` are checked, so the nonce gap is small. Whether `Secure` is added upstream is not visible here. | `internal/handlers/auth.go:16-25`, `:35-60`, `:81-85` | certain (Go side); confirm the response header at the edge |
| S15 | **Classified moderation has no status guard on the CMS path, and the Slack path reads then writes with no lock.** The last writer wins between a CMS decision and a Slack click. | `internal/database/classifieds.go:147-154`; `internal/handlers/slack.go:140-153` | certain (race exists); rare |
| S10 | **Media delete is check-then-act with no lock.** The in-use check and the row delete are separate statements, and the file is unlinked after the row is gone. An article saved in between can end up pointing at a deleted file. | `internal/handlers/media.go:1071-1097` | certain (race exists); rare |

## 2. N+1 loops and repeated reads

Loops the generator flagged, read by hand. Background loops (newsletter worker,
reconcilers) are batch jobs by design and left out.

| # | finding | evidence | label |
|---|---|---|---|
| N1 | **Every article save, and every scheduler tick that publishes, runs 3+ queries per affected article to build the purge list.** `purgeArticlesAfterWrite` loops over ids, and `loadArticleSurface` reads the article, then its categories, then more. Saves call it before and after the write. | `internal/handlers/cdn_purge.go:273-330`, loop `:392-399`; `PurgePublishedArticles` `:408` | certain; cost confirm with M2 on write routes |
| N2 | **`ReplaceArticleAuthors` looks up each author's `display_name` in its own query, inside the tx.** One `SELECT ... WHERE id IN (...)` would do. | `internal/database/http_models.go:598-614` | certain |
| N3 | **`GET /v1/quiz` and `GET /v1/quiz/{slug}` read one media row per question, and `attachCounts` runs once per quiz.** These are public routes. | `internal/handlers/quiz_public.go:30`; `internal/database/quizzes.go:143`, `:347` | certain; matters if M1 shows traffic |
| N4 | **Taxonomy create, edit and delete count articles one slug at a time, then UPDATE one slug at a time.** | `internal/database/taxonomy.go:1378-1390` | certain; editor-only, low traffic |
| N5 | **`PATCH /v1/settings/seo` reads and writes `cms_settings` one key at a time.** | `internal/database/settings_cache.go:68`, `:98`; called from `internal/database/seo.go` | certain; admin-only, low value |
| N6 | **`POST /v1/articles` and `POST /v1/quizzes` probe slug candidates in a loop.** Usually one probe. | `internal/handlers/handlers.go:192`; `internal/database/quizzes.go:316` | certain; low value |
| N7 | **The homepage assembles blocks with one article query per block, plus author and taxonomy-descendant lookups per block.** It sits behind a 15 s in-process cache, so this costs per cache miss per slot, not per request. | `internal/handlers/handlers.go:3232` onwards; cache `internal/handlers/homepage_cache.go:38-42` | certain; confirm hit ratio with M3 |
| R1 | **`GET /v1/articles/{slug}`, the busiest public route, re-reads the article by slug to find its id for "related reading".** The handler already has `a.ID`. It is one indexed query per view, and the cheapest win on the hottest path. | `internal/handlers/handlers.go:1948-2000` (`GetRelatedArticlesBySlug` call); `internal/database/http_models.go:504-508` | certain |
| R2 | **`ResolveArticleIDBySlug` can run two queries** (non-archived first, then any row) on every slug-addressed read and write. | `internal/database/http_models.go:894-908` | certain; the second only runs on a miss |
| R3 | **`PATCH /v1/articles/{slug}` loads the article's content twice** (by slug and by id, one call site each). | `repeated_db_calls` for that route in `inventory.json` | confirm: may be exclusive branches |
| R5 | **A poll vote loads the poll twice, and `GET /v1/quizzes/{id}` calls `GetQuizByID` twice.** | `internal/database/polls.go:674`, `:703`; `internal/handlers/quiz_editor.go:80`, `:130` | certain |
| R6 | **Every bearer-token request writes `cms_users.last_login_at`** through `FindOrCreateUser`. Cookie sessions do not. | `internal/middleware/auth.go:136`; `internal/database/users.go:209`, `:296-299` | certain; confirm bearer traffic with L1 |
| R4 | **`UpdateMediaMeta` calls `GetMediaByID` on the zero-rows branch and again after.** | `internal/database/media.go:341-349` | certain; rare branch |

## 3. Writes that may change nothing

| # | finding | evidence | label |
|---|---|---|---|
| W1 | **Every PUT and PATCH of an article writes `mod_date` and the full column set, even when nothing changed.** This feeds S1 and triggers a CDN purge for an unchanged page. | `internal/handlers/handlers.go:2977-2978`; PUT builds all 18 columns `internal/database/http_models.go:997-1028` | certain; confirm the no-op share with D3 |
| W2 | **`ReplaceArticleAuthors` and `ReplaceArticleCategories` always delete and re-insert, even when the lists did not change.** That is 2+N writes per save on two tables, plus a denormalised UPDATE of `articles`. | `internal/database/http_models.go:587-633`; `internal/database/article_categories.go:106-121` | certain |
| W3 | **`DeleteOrphanedEmbeddings` runs every reconciler pass (5 min) on both slots**, and the imaging reconciler lists orphan renditions every minute. Both are usually empty. | `internal/embeddings/reconciler.go:118`; `internal/imaging/reconciler.go:152` | confirm with D1 (rows affected per digest) |
| W6 | **Public GETs that write.** `GET /v1/wordangle/days/{today}` generates the day if it is missing (it loads the whole word table to do so). The newsletter open and click GETs increment counters on every load, including mail-scanner prefetches. Any OptionalAuth GET with an expired cookie refreshes or deletes the session. All are by design; they matter for caching and read-replica routing. | `internal/handlers/wordangle.go:70-79`, `internal/database/wordangle.go:221-278`; `internal/database/newsletter_tracking.go:116-206`; `internal/middleware/auth.go:89-109` | certain |
| W7 | **Same-value writes**: unscheduling a draft newsletter, a same-role `PATCH /v1/users/{id}`, and re-subscribing an existing address (`ON DUPLICATE KEY UPDATE id=id`) all write. | `internal/database/newsletters.go:226-233`; `internal/handlers/users.go:91`; `internal/database/newsletter_subscribe.go:85-89` | certain; low traffic |
| W4 | **`ExpandYoastTitleTemplates` runs on every start.** It is a no-op after the first boot following a reseed. | `main.go:257`; `internal/database/seo.go:278-316` | certain; startup only, cheap |
| W5 | **`RebuildArticleCategories` rebuilds the whole table on every start.** That is intended (see the comment at `main.go:283-293`); it is noted only because phase 2 should time it. | `main.go:299` | certain |

## 4. Dead or unused code, tables and files

| # | finding | evidence | label |
|---|---|---|---|
| D-1 | **`database.ArticleHasAuthor` is never called.** It is the only unreached function with a query. | `internal/database/users.go:346` | certain |
| D-2 | **`database.IndexMediaRoot` is used only by tests.** Production calls `IndexMediaRootWithProgress`. | `internal/database/media.go:413` | certain (test helper; keep or move to a test file) |
| D-3 | **`handlers.verifySlackRequest`, `database.HasYoastVariables`, `database.ResetSettingsCache` and `database.InvalidatePopularTags` are test-only.** Production uses `slackVerificationFailure` directly. | `internal/handlers/slack.go:195`; `internal/database/seo.go:187`; `internal/database/settings_cache.go:120`; `internal/database/tags.go:176` | certain |
| D-4 | **`internal/database/init_schema.sql` (articles DDL plus seed rows) and `temp_schema.sql` are tracked but nothing reads them.** No `go:embed`, script or workflow references them. The canonical DDL is `schema/*.sql`. | `git grep init_schema temp_schema` returns nothing outside the files | certain |
| D-5 | **`cms_activity` grows without bound.** 61 write paths insert into it synchronously on the request path, the only reader is `GET /v1/activity` (admin), and nothing ever deletes from it. Its DDL lives in Go, not in `schema/*.sql`. | `internal/activity/sql_store.go:15`, `:64-101`; table index in `inventory.md` | certain (no retention); confirm size with D2 |
| D-6 | **The `seo` table (Yoast export) is only read by the one-time `BackfillArticleSEOFromYoast`**, which is gated by a `cms_settings` flag. After the backfill has run once, the table is dead weight in prod. | `internal/database/users.go:140-163` | confirm it is still present with D2 |
| D-8 | **Legacy poll storage is write-only.** `cms_settings.poll_title` is written by `PATCH /v1/poll/title` and when a poll goes live, and `cms_poll_counts` is no longer written. Only `MigrateLegacyPoll` reads either, and it runs at boot only when `cms_polls` is empty. The public `GET /v1/poll/title` reads the live poll. `EnsurePollSettings` is an empty startup step. | `internal/database/polls.go:155-197`; `internal/handlers/poll_handlers.go:134`, `:191`, `:567`; `internal/database/poll_settings.go:9-11` | certain; check whether a rollback path still needs the legacy title |
| D-9 | **Nothing deletes expired sessions.** The only DELETE runs on logout or a failed refresh. | `internal/database/sessions.go:93` | certain; size with Q9 |
| D-10 | **The `bounced` subscriber status is only ever written by the legacy import.** No bounce handling exists. | `internal/database/newsletter_import.go:60-67` | certain |
| D-7 | No route goes unregistered and no handler goes unrouted. All 136 registrations resolve to a handler, and every exported handler factory in `internal/handlers` is reached. Dead routes (registered but never called) can only be found with M1. | `inventory.json` | certain |

## 5. Duplicated logic

| # | finding | evidence | label |
|---|---|---|---|
| L1 | **"Article is live" is written out by hand in many queries** (`pub_date IS NOT NULL AND pub_date <= UTC_TIMESTAMP() AND archived_at IS NULL`), and the incremental count logic in S2 uses a different definition. A shared constant like the scheduler's `dueArticlesPredicate` would prevent S2-type drift. | `internal/database/comments.go:164`, `taxonomy.go:1191`, `taxonomy.go:1237`, `article_embeddings.go:153-155`, `http_models.go:320-331` | certain |
| L2 | **Draft/publish date handling differs between PUT and PATCH.** PATCH parks the old `pub_date` in `last_pub_date` when unpublishing; PUT drops it. PUT with `status: published` and no date stamps now. | `internal/handlers/handlers.go:604-631` vs `internal/database/http_models.go:997-1028` | certain |
| L3 | **Two GET_LOCK-guarded reconcilers (embeddings, imaging) repeat the same lock, pass and backoff loop.** Only worth merging if a third appears. | `internal/embeddings/reconciler.go:83-107`; `internal/imaging/reconciler.go:118-136` | certain; low value |

## 6. Phase 2: telemetry to pull (read-only)

All of these are reads. Nothing below needs a config change, except where it
says so, and those need operator approval first.

### Prometheus (each slot exposes `/metrics` on loopback)

The `route` label is `r.Pattern` (`internal/middleware/middleware.go:98`), which
is exactly `METHOD path` from `inventory.json`, so the two join directly. Use a
window of at least 30 days, and cover both slots.

- **M1, hot and dead routes:** `sum by (route) (increase(http_requests_total[30d]))`. A route at zero across both slots for 30 days is a dead-route candidate. `route="unmatched"` shows clients calling paths that do not exist.
- **M2, latency per route:** `histogram_quantile(0.5|0.95|0.99, sum by (route, le) (rate(http_request_duration_seconds_bucket[7d])))`. Rank by `rate × p95` to find where time goes.
- **M3, homepage cache:** `sum by (outcome) (increase(homepage_cache_requests_total[7d]))`. A miss ratio sizes N7.
- **M4, CDN purge and warm:** `cdn_purge_urls_total` by `result` (failed or dropped means lost purges), and `cdn_warm_requests_total` by `result`.
- **M5, error routes:** `http_requests_total{status=~"5.."}` by route, joined with S4, S5 and S6 (create-flow failures).

### MariaDB (read-only SELECTs on DB1 and DB2; DB1 is the writer)

First check `SELECT @@performance_schema`. MariaDB ships it **off**, and turning
it on needs a restart and an operator. If it is off, use D2 and the Q queries
only, and get statement counts from Loki (L1).

- **D1, per-statement cost:** `performance_schema.events_statements_summary_by_digest`, taking `COUNT_STAR, SUM_TIMER_WAIT, SUM_ROWS_EXAMINED, SUM_ROWS_SENT, SUM_ROWS_AFFECTED` by `DIGEST_TEXT`. Match digests to `queries` in `inventory.json` by normalised SQL. High `ROWS_EXAMINED / ROWS_SENT` marks a missing index; UPDATEs with low `ROWS_AFFECTED / COUNT_STAR` mark no-op writes (W1, W3). Caveat: the CMS connects with `clientFoundRows=true`, so affected rows from the app count matched rows; prefer the server-side digest numbers.
- **D2, table sizes and growth:** `information_schema.TABLES` (`TABLE_ROWS, DATA_LENGTH, INDEX_LENGTH`) for every table in the inventory's table index, especially `cms_activity`, `seo`, `media_renditions`, `article_previews`, `cms_sessions`, `newsletter_deliveries`.
- **D3, no-op saves:** `SELECT COUNT(*) FROM articles a JOIN article_embeddings e ON e.article_id = a.id WHERE a.mod_date >= e.updated_at AND e.source_hash <> ''`. Above 32, S1 can bite. To test, compare the stored hash with a recomputed one for the top 32 rows by `mod_date`.
- **D4, unused indexes and full scans** (if performance_schema is on): `sys.schema_unused_indexes`, `sys.statements_with_full_table_scans`. Expect `MediaPathInUse` (`LIKE '%path%'` over `articles.text`, `internal/database/media.go:388-393`) to show here.

### Targeted checks (read-only SELECTs)

- **Q4, taxonomy drift (S2):** for each section and subsection, compare stored `site_taxonomy.article_count` with what `RebuildTaxonomyArticleCounts` would write. The SQL to reproduce is `countArticlesForSlugs` (`internal/database/taxonomy.go:1185-1205`) with the alias expansion from `TaxonomyCountCondition`.
- **Q5, embedding coverage (S1):** count live articles with no `article_embeddings` row, and live articles whose `mod_date > updated_at` (see D3).
- **Q8, edits to archived rows (S7):** `SELECT COUNT(*) FROM articles WHERE archived_at IS NOT NULL AND mod_date > archived_at`.
- **Q9, expired leftovers:** `cms_sessions` past `expires_at`, `article_previews` past `expires_at`. Nothing sweeps sessions on a schedule; previews are swept only when a new preview is made.
- **Q10, activity volume:** `SELECT DATE_FORMAT(ts,'%Y-%m') m, COUNT(*) FROM cms_activity GROUP BY m`.

### Loki (the Logging middleware writes one line per request; app logs go to the same stream)

- **L1:** request counts by path and status, for the same window as M1. This is a fallback if a slot restarted and its Prometheus counters reset.
- **L2:** `schedule tick applied` (scheduler publish rate, sizes N1 on the scheduler path), `taxonomy slug matches no articles`, `auth: refresh failed`, `auth: deleting expired/unrefreshable session`, `could not render media`, `embedded articles`, `cdn purge sent`.
- **L3:** duplicate-key errors from `insert article author relation` (S5).
- **L4:** `newsletter send lease lost`, `newsletter sending paused at the daily cap`, `rejected Slack interaction`.

### Extra read-only SQL for the state machines

- `SELECT status, COUNT(*) FROM newsletter_deliveries GROUP BY status`, and the count with `error LIKE 'interrupted%'` (crash-mid-send outcomes).
- `SELECT decided_via, status, COUNT(*) FROM classifieds GROUP BY 1, 2`.
- `SELECT COUNT(*) FROM cms_polls WHERE status = 'active'` (overlapping live polls).
- `SELECT role, COUNT(*) FROM cms_users GROUP BY role` (S12 exposure).
