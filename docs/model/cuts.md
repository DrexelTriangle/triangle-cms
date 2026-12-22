# Cuts and speed work

From the traffic in [`telemetry.md`](telemetry.md). Status as of 2026-12-22.
Delete a row when it ships or is turned down.

## Code to remove

| # | what | size | status |
|---|---|---|---|
| C1, C8 | unused SQL files and functions | 17,121 lines of SQL and a few functions | #290 |
| C2 | the old single-poll write routes (`PATCH /v1/poll/title`, `POST`/`PATCH`/`DELETE /v1/poll/options`) and `MigrateLegacyPoll`. The matching GETs stay: Scalene reads them. | about 265 lines and their tests | **safe, no PR yet** |
| C3 | `PUT /v1/articles/{slug}`. The dashboard saves with PATCH. Removes half of S7 too. | about 150 lines and their tests | needs a decision: an outside script could use it |
| C4 | exhibit spotlights. Nothing is stored and there is no editor for it. | about 200 lines, plus Scalene's component | needs a decision: remove or finish |
| C5 | quizzes. None was ever made. | about 1,170 lines, plus both frontends | needs a decision |
| C6 | Slack moderation of classifieds. Switched off. | about 490 lines | needs a decision |
| C7 | classifieds as a whole, including C6. Two were ever submitted. | about 1,000 lines, plus a Scalene page | needs a decision |
| C9 | the `/swagger/` page and its two dependencies | 3 lines | needs a decision |
| C10 | the `seo` table and its one-time import | about 50 lines and a table | needs a decision: a reseed may still want it |

Dropping `cms_poll_counts` (empty) or `seo` in production is a separate step
from removing the code, and needs its own go-ahead.

## Speed

None of these has a PR. Savings are estimates for the same 14 days; check them
with `EXPLAIN` before, and against the baseline after.

| # | change | now | saves | status |
|---|---|---|---|---|
| F1 | Index `authors(login)` and `articles_authors(author_id, articles_id)`, added at startup like `EnsureArticleAuthorsIndex` | author pages take 35% of all request time | about 2,100 to 2,500 s | **safe, do first** |
| F2 | Make `GET /v1/authors` count articles only for the page it returns | 303 ms a request, felt by editors | about 1,500 s, part of it already from F1 | safe |
| F3 | Keep the homepage cached longer than 15 s, and clear it on the edits that already purge Cloudflare | 34% hits | about 440 s at 60 s | needs a decision: how old may the homepage be? |
| F4 | Skip the total count on public lists. Scalene does not read it. | one extra query on 294,000 requests | about 300 to 1,000 s | needs a decision: it is part of the public API |
| F7 | On a save that changes nothing, skip the rewrite and the purge | 81 ms a save | about 30 s | safe, low value |

Dropped: F5 (looking up related articles by id saves well under a millisecond a
request), F6 (fewer health probes, 60 s) and F8 (needs database settings that
are off).
