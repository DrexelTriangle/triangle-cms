# Cuts and speed work (phase 2 plan)

This is a prioritised plan built from [`findings.md`](findings.md) and the
production data in [`telemetry.md`](telemetry.md) (14 days,
2026-12-03 to 2026-12-17). Nothing in it has been done. This branch changes
docs only.

Labels:

- **safe**: no client calls it and no data depends on it. A normal PR is enough.
- **Sachin's call**: the feature is still reachable or wired into a client, or
  the change touches the prod DB or the public API. Someone has to decide it is
  unwanted.

Line counts:

- Production lines are `wc -l` of whole files. For handlers, the count is the
  span from the swag comment block to the closing brace, made by
  `funclines.py` over `inventory.json` handler positions.
- Test lines are listed separately.
- Swagger regeneration (`server/docs/`) shrinks with every removed route and is
  not counted.

Each route removal also needs its line in `internal/routes/routes.go`, a
`swag init`, and the generator re-run (`go -C tools/cmsmodel run . -repo ../..`).

## 1. Code that can be removed

Ranked by lines removed, adjusted for risk. Everything in this list had **zero
requests across both slots for the full 14 days**. "30 days" cannot be shown,
because Prometheus and Loki keep 14 days. The longer evidence is the
`cms_activity` audit log, which runs from 2026-08-06.

| # | cut | evidence | removes | label |
|---|---|---|---|---|
| C1 | **Delete `server/internal/database/init_schema.sql` and `temp_schema.sql`** (D-4). | Tracked, but nothing embeds, loads or references them. The canonical DDL is `schema/*.sql`. One caveat: the uncommitted `AGENTS.md` change in the main checkout cites both files in the `articles_authors` AUTO_INCREMENT note, so reword that note to say "the AUTO_INCREMENT DDL is not in any loaded schema". | **17,121 lines, 2 files** | safe |
| C2 | **Legacy single-poll write path**: `PATCH /v1/poll/title`, `POST`/`PATCH`/`DELETE /v1/poll/options`, plus `SetPollTitle`/`EnsurePollSettings` (`poll_settings.go`), `MigrateLegacyPoll` (`polls.go:145-197`), `poll_schema.go`, the `poll_title` writes when a poll goes live, and the `cms_poll_counts` table (D-8). | 0 requests in 14d. **No caller in the CMS frontend or Scalene**: Scalene only *reads* `/poll/title` and `/poll/options` (`src/utils/pollWidgetStore.ts:110,116`), and those GETs (17,181 each) stay. `cms_poll_counts` has 0 rows. `cms_polls` holds 183 polls, so `MigrateLegacyPoll`'s "table is empty" trigger can never fire again. | about **265 production lines** (handlers 170, `poll_settings.go` 24, `MigrateLegacyPoll` about 55, `poll_schema.go` 13), plus their tests; 2 files deleted and 3 edited. Dropping `cms_poll_counts` and the `poll_title` key is a prod DB change. | safe for the code. **Sachin's call** for the prod `DROP TABLE` and key delete (additive-only DB rule). |
| C3 | **`PUT /v1/articles/{slug}`** and the PUT-only full-column update path. | 0 requests in 14d. **No `method: "PUT"` on an article path in `frontend/src`**: the dashboard saves with PATCH (714 in 14d). Removing it also removes the PUT/PATCH date-handling split (L2) and half of the archived-row write surface (S7). | handler **117 lines** (`handlers.go:2557-2673`) plus the PUT column builder (`http_models.go:997-1028`, about 32 lines) and PUT tests | **Sachin's call**: this is a public API contract, and an external script could use it. |
| C4 | **Exhibit spotlights, end to end**: `GET`/`PATCH /v1/settings/exhibit-spotlights`, `exhibit_spotlight_settings.go`, the `exhibit_spotlight` homepage field, and Scalene's `ExhibitSpotlightIsland`. Or keep it and build the missing editor UI. | **The feature is inert in prod.** Neither route was called in 14d, and no client calls the editor routes. `cms_settings` has **no `exhibit_spotlights` key**, so `GetExhibitSpotlights` returns `[]`, `/v1/homepage` never carries a spotlight, and Scalene's island never renders. | about **200 CMS lines** (handlers 58, DB file 130, homepage field and model) plus a Scalene component and island; 1 file deleted | **Sachin's call**: remove it, or finish it (there is no dashboard UI). |
| C5 | **Quizzes, the whole feature**: 9 routes (`/v1/quiz*`, `/v1/quizzes*`), `quiz_editor.go`, `quiz_public.go`, `quiz_references.go` (the publish gate, S9), `quiz_definition.go`, `quizzes.go`, the 2 tables, the dashboard views and the Scalene embed. | **Never used.** `cms_quizzes` and `cms_quiz_answer_counts` have 0 rows since they were created on 2026-10-26. All 9 routes had 0 requests in 14d. Removing it also removes N3, R5 (half) and S9. | **1,167 production lines and 1,066 test lines, 10 Go files**, plus frontend and Scalene code | **Sachin's call**: the feature is reachable and wired into both clients. |
| C6 | **Slack classified moderation**: `POST /v1/integrations/slack/classifieds`, `handlers/slack.go` and `internal/slack` (used only by classifieds). | Slack moderation is **disabled in prod**: neither env var is set, and the WARN is logged at every start. The route got 0 requests in 14d. Both classifieds ever submitted were decided via the CMS. | **486 production lines and 342 test lines** (`slack.go` 279, `internal/slack` 207; tests 201 + 141), 3 files | **Sachin's call**: is Slack moderation coming back? |
| C7 | **Classifieds, the whole feature** (an alternative to C6, and a superset of it): 6 routes, `handlers/classifieds.go` and `database/classifieds.go`, plus C6. | **2 submissions ever**, the newest on 2026-11-10, 0 in 30d. The public list `GET /v1/classifieds` still gets 1,216 reads in 14d from Scalene's page. | about **1,000 production lines** (514 plus C6's 486), 5 files, plus the Scalene page | **Sachin's call**: product decision. |
| C8 | **Unreached and test-only functions** (D-1 to D-3): `ArticleHasAuthor`; move `IndexMediaRoot`, `verifySlackRequest`, `HasYoastVariables`, `ResetSettingsCache` and `InvalidatePopularTags` into `_test.go` files. | Static: no production caller. | about 60 lines moved or deleted | safe |
| C9 | **`/swagger/` UI route** and the `swaggo/http-swagger` and `swaggo/files` dependencies. | 0 requests in 14d. The spec is published by `pages.yml` to GitHub Pages. | 3 lines plus 2 module dependencies (the `swag` annotations and `server/docs/` stay) | **Sachin's call**: whether anyone uses the in-app UI on a slot. |
| C10 | **`seo` table and `BackfillArticleSEOFromYoast`** (D-6). | 10,081 rows, 1.6 MB, no index. The `articles_seo_backfilled` flag is set, so the backfill returns before it reads the table. | about 50 lines plus a prod `DROP TABLE` | **Sachin's call**: only once no prod reseed will need the Yoast backfill again. The backfill also reinstates the stored `%%title%%` templates in `seo_title`, so it has its own open issue. |

**Not cuts**, though they had zero traffic in 14d. `cms_activity` shows them in
use, so they stay:

- author edits and restores, last used 2026-10-30
- taxonomy create, edit and delete, last used 2026-10-10
- settings PATCHes, last used 2026-10-29
- comment moderation, last used 2026-09-14
- media delete, fetch and index; Instagram embed
- developing stories
- user roles
- newsletter delete

Infrequent editorial tools are expected in a student newsroom.

**Totals:**

- **safe** (C1, C2 code, C8): about **17,450 lines and 4 files deleted**.
  17,121 of those lines are the two orphan SQL files.
- **Sachin's call**, all of it (C3 to C7, C9, C10, with C7 instead of C6): about
  **2,600 more production lines and 1,400 test lines across about 18 Go files**,
  plus frontend and Scalene code, 2 to 4 prod tables, and 18 routes. The routes
  are PUT article, 2 exhibit, 9 quiz and 6 classifieds; the Slack route is one of
  the 6.

**Hygiene that adds code but removes data** (D-5, D-9):

- a sweep of expired `cms_sessions` (193 of 197 rows) and `article_previews`
  (3 of 3)
- a retention window for `cms_activity` (6,956 rows, about 1,600 a month)

Neither is urgent.

## 2. Speed work

Ranked by request time saved per 14 days, which is saved ms per request × the
route's 14d traffic. "Measured" numbers come from `telemetry.md`. "Estimate"
marks a target derived from a similar route or from the cache model. Every
estimate should be checked with `EXPLAIN` on DB2 (read-only) before and with
`http_request_duration_seconds` after.

For scale, all routes together spent **9,435 s** of request time in 14d.

| # | change | measured now | expected saving | label |
|---|---|---|---|---|
| F1 | **Index the author lookups.** Add `authors(login)` and `articles_authors(author_id, articles_id)`, through boot-time `Ensure…` ALTERs like `EnsureArticleAuthorsIndex`, since the ETL owns both tables and recreates them on reseed. Today `authors` has no secondary index and `articles_authors` has none that leads with `author_id`. The author filter subquery runs twice per request (count and page). (P1) | `GET /v1/authors/{slug}/articles` (public): 99,039 requests, mean 33.4 ms, p95 59 ms, **3,307 s (35% of all request time)**. | Estimate: the mean falls to about 8 to 12 ms. `GET /v1/articles` runs the same list query without the author subquery at 7.3 ms. That saves **about 21 to 25 ms × 99,039 ≈ 2,100 to 2,500 s per 14d**. The number of queries per request stays the same (no change to the 2 author scans), and it should cut a large share of DB2's 2,540 rows/s of scan reads. Both tables are small (115 KB and 540 KB), so the ALTERs are instant. | safe: an additive, in-place index that reaches prod only through the approval-gated deploy |
| F2 | **Make `GET /v1/authors` aggregate only the page it returns.** Page `authors` first, then count `articles_authors` for those ids (an index-only lookup once F1 is in), and include the P2 fix. The dashboard pages through every author with `offset` loops (`articleView.tsx:362`, `editArticleView.tsx:583`) and once with `limit=10000` (`DashboardPage.tsx:147`), and each page re-aggregates the whole join today. | 5,978 requests, mean **303 ms**, p95 488 ms, **1,814 s (19%)**. All of it is editor wait time. | Estimate: under 50 ms, which saves **about 250 ms × 5,978 ≈ 1,500 s per 14d**. F1 alone gets part of this. | safe. The P2 part should ship first. |
| F3 | **Raise the homepage cache hit rate.** Lengthen the 15 s TTL, invalidate on the article and settings writes that already trigger a CDN purge, and optionally share the cache between slots. With about 1 request per 34 s per slot, the hit rate is about T/34 ÷ (1 + T/34): 31% at 15 s (34% measured), **64% at 60 s, 78% at 120 s**. (N7, P3) | 35,114 requests, hit rate 34%, 23,103 misses, mean 27.5 ms (so about 42 ms per miss), **964 s (10%)**. Up to 20 queries per miss (`inventory.json`). | At 60 s: about 10,500 fewer misses × 42 ms ≈ **440 s per 14d** and **about 200,000 fewer queries**. At 120 s: about 560 s. | **Sachin's call**: how stale may the homepage be. Write-triggered invalidation keeps edits instant on the slot that took the write, but the other slot waits for its TTL unless the cache is shared. |
| F4 | **Skip `COUNT(*)` on public list requests.** `queryArticles` already fetches `limit+1` to set `has_more`, but `countArticles` also runs the full filtered count every time. Scalene's types declare `total_count`, but `git grep` finds no reader in `src/`. | `GET /v1/articles` 134,153, sections 24,969, subsections 36,266, author articles 99,039: **294,427 requests, 1 COUNT each**. | **294,000 fewer queries per 14d.** Time is an estimate, at 1 to 4 ms per COUNT over the 10k-row `articles` with the artifact filter: **about 300 to 1,000 s per 14d**. | **Sachin's call**: `total_count` is part of the public response, so it would become 0 or be omitted for anonymous callers. |
| F5 | **Use `a.ID` for related reading on `GET /v1/articles/{slug}`** instead of re-resolving the slug (R1). | 454,414 requests, mean 2.4 ms. | **454,000 fewer queries per 14d**, at about 0.2 to 0.5 ms each (an indexed point lookup): **about 90 to 230 s per 14d**. The 29,573 400/404 responses don't reach this code. | safe |
| F6 | **Lower the `/v1/health/db` probe rate.** It runs 13 times a minute across slots, and each call is a `PingContext` (`handlers.go:42-50`). | 266,326 requests, 0.3 ms mean, 79 s. | About 60 s per 14d and **about 250,000 fewer DB pings** if it runs once a minute. It also removes 18% of request-log noise. | **Sachin's call** (an infra change in `triangle-infrastructure`: who probes, and how often) |
| F7 | **Article write path**: batch the author `display_name` lookup (N2), skip author and category rewrites when the lists are unchanged (W2), and skip the full UPDATE and CDN purge on a no-op save (W1). | `PATCH /v1/articles/{slug}`: 714 requests, mean 81 ms, p99 360 ms, 58 s. | Estimate: halves the mean, so about 30 s per 14d. Small in time, but it shrinks S1's stale window (127 touched rows) and the 1213-deadlock surface. | safe |
| F8 | **Find the source of DB1's updates.** There are 30,781 lifetime `Com_update` against about 55 article edits in 30d. Candidates are R6 (`last_login_at` on every bearer request), session refresh, and edit-lock heartbeats (1,375 PUTs in 14d). | Unattributed. | Unknown until the slow log (sudo) or performance_schema (restart) is available. | **Sachin's call** (needs DB host access) |

**Not worth doing now** (under 50 s per 14d each):

- N3 and the R5 quiz half: no traffic.
- N4 and N5: editor-only, with zero traffic in 14d.
- N6: one probe per create.
- `GET /v1/search`: 2,879 requests, 114 s total; FULLTEXT is already in place.
- `GET /v1/legacy-redirects`: 1,279 requests at 38 ms, 49 s.

**Order:**

1. Ship the P2 part of F2.
2. Ship F1 and F5. Both are safe, and together they target about 2,200 to
   2,700 s, roughly a quarter of all request time.
3. Re-measure, then decide F3 and F4. Together they save about 500,000 queries
   per 14d.
4. Do F7 together with the S1 fix.

## Re-measuring

After each change, re-run M1/M2 from [`telemetry.md`](telemetry.md) and compare
the route's `total s` over a 14d window. For F1, also compare `Select_scan` /
`Com_select` and `Handler_read_rnd_next` per second on DB2. Repeat M1 after
2027-01-02 to extend the zero-traffic window to 30 days before C3, C5 or C7
ship.
