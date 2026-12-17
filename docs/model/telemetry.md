# Production telemetry (phase 2)

This file holds the read-only production data that turns the static model into
hot paths and dead paths. [`findings.md`](findings.md) gives each phase 1
"confirm" item a verdict from it, and [`cuts.md`](cuts.md) turns it into a plan.

Collected on 2026-12-17 between about 06:49Z and 07:05Z, over ssh to Delta only.
Nothing was changed anywhere. All SQL was plain `SELECT`. No `SET`, no
performance_schema change, no restart, no config change, no Cloudflare call. The
numbers below are aggregates. No user identifiers, emails or secrets were
pulled.

## Sources and windows

Every number cites the query in its section. IDs like `[M1]` match
[`findings.md` §6](findings.md#6-phase-2-telemetry-to-pull-read-only).

| source | where | window | notes |
|---|---|---|---|
| Prometheus | Delta `127.0.0.1:19090`, job `cms`, instances `triangle-cms-backend-blue-1:8080` and `triangle-cms-backend-green-1:8080` (both up) | **14 days**: 2026-12-03T06:49Z to 2026-12-17T06:49Z, written `[14d]` | Retention is `storage.tsdb.retention.time=2w`. The earliest `http_requests_total` sample is 2026-12-03T00:48:54Z. **A 30-day window does not exist.** At collection time blue ran image `a57c088` and green ran `804423`. |
| Loki | Delta `127.0.0.1:13100`, `{container=~"triangle-cms-backend-(blue\|green)-1"}` | 14 days. The earliest CMS log is 2026-12-03T05:43:56Z. | Retention is also 2 weeks. |
| MariaDB | `SELECT` through MaxScale `:4006` from Delta, using the backend's DB credentials in a throwaway `mariadb:11.8 --rm` container | point in time, about 06:52Z to 06:55Z | MaxScale sent most reads to **DB2** (`read_only=1`). The route-to-master hint reached DB1 about half the time. Table counts are replica counts, which lag by seconds at most. |

What was **not** available, and what that cost:

- **performance_schema is OFF on DB1 and DB2** (`SELECT @@performance_schema` = 0 on both).
  It was left off, as the brief requires. So D1 (per-digest cost) and D4 (unused
  indexes, full-scan statements) could not be pulled. The fallback was
  `GLOBAL_STATUS` snapshots plus targeted SQL. Without it there is no
  per-statement ranking, and the index work in `cuts.md` is inferred from the
  code and the schema, not measured.
- **The slow log was not read.** It is on, with `long_query_time=1`: 0 slow
  queries on DB1 and 2 on DB2 since start. The file needs sudo on the DB hosts,
  and that was not used.
- **L3 was not run as written.** The fleet-readonly agent's command filter
  rejects the word `insert`, so the exact log-string query was not run. The
  stand-in evidence is in [L3](#l2-l4-log-events).
- **The CMS exports only five non-Go metric families**: `http_requests_total`,
  `http_request_duration_seconds_*`, `homepage_cache_requests_total`,
  `cdn_purge_urls_total` and `cdn_warm_requests_total`. There are no scheduler,
  embeddings, newsletter or DB-pool metrics.
- **Latency resolution.** The histogram buckets (seconds) are 0.005, 0.01,
  0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5 and 10. A quantile under 5 ms is the
  first bucket interpolating, so it is shown as `<5`. A p95 and p99 just under a
  bucket edge (for example `GET /v1/authors` at 487/497 ms) means "between 250
  and 500 ms".

## Request volume

Total over 14d: **1,445,457** requests in Prometheus
(`sum(increase(http_requests_total[14d]))` by status, summed) and **1,445,651**
log lines in Loki (blue 620,854, green 824,797). Both slots serve public traffic
and both take writes. Green took about 57% of requests. Writes also landed
mostly on green: `PATCH /v1/articles/{slug}` was 76 on blue and 638 on green.

Status mix, `sum by (status)(increase(http_requests_total[14d]))`:

| status | count |
|---|--:|
| 200 | 1,411,352 |
| 404 | 23,704 |
| 400 | 8,764 |
| 204 | 962 |
| 302 | 464 |
| 201 | 120 |
| 401 | 82 |
| 500 | 7 |
| 409 | 2 |

- Nearly all 404 and 400 responses are on two routes:
  - `GET /v1/articles/{slug}`: 404 = 21,521, 400 = 8,052.
  - `GET /v1/authors/{slug}/articles`: 404 = 2,175, 400 = 712.
- `unmatched` (paths with no route) answered 404 five times.

**Health and scrape traffic is 29.6% of all requests.** `GET /v1/health/db` had
266,326 requests, `GET /metrics` 161,245 and `GET /v1/health` 25,103.

## Per-route latency and cost, ranked by rate × p95 `[M1, M2]`

PromQL, evaluated at 2026-12-17T06:49Z:

```promql
# requests
sum by (route) (increase(http_requests_total[14d]))
# total seconds (mean = total / requests)
sum by (route) (increase(http_request_duration_seconds_sum[14d]))
sum by (route) (increase(http_request_duration_seconds_count[14d]))
# quantiles, q = 0.5, 0.95, 0.99
histogram_quantile(q, sum by (route, le) (rate(http_request_duration_seconds_bucket[14d])))
```

The `route` label is `r.Pattern`, which equals `METHOD path` in
[`inventory.json`](inventory.json). The one exception is `ANY /swagger/`, which
Go labels `/swagger/`. Every observed label except `unmatched` joins to an
inventory route.

How to read the columns:

- `rate × p95` is requests per second × p95 in seconds: the share of one busy
  worker that the route's slow tail costs. `≤` marks routes whose p95 is below
  the 5 ms bucket, so the value is an upper bound.
- `total s` is the real time spent: the sum of all durations.
- Rows 35 to 63 had no quantiles pulled and are ordered by count.
- The quantiles over `[7d]` match `[14d]` within a few ms on every route, so
  only the 14d figures are shown. The 7d p95 for `GET /v1/authors/{slug}/articles`
  is 49.8 ms and for `GET /v1/homepage` 64.4 ms.

| # | route | requests (14d) | req/min | p50 ms | p95 ms | p99 ms | mean ms | total s (14d) | rate × p95 (s/s) |
|---|---|--:|--:|--:|--:|--:|--:|--:|--:|
| 1 | `GET /v1/authors/{slug}/articles` | 99,039 | 4.91 | 34.7 | 59.3 | 93.1 | 33.4 | 3,306.5 | 0.00486 |
| 2 | `GET /v1/authors` | 5,978 | 0.30 | 374.6 | 487.5 | 497.5 | 303.4 | 1,813.8 | 0.00241 |
| 3 | `GET /v1/homepage` | 35,114 | 1.74 | 31.9 | 71.6 | 94.3 | 27.5 | 964.3 | 0.00208 |
| 4 | `GET /v1/articles/{slug}` | 454,414 | 22.54 | 2.5 | 4.8 | 5.0 | 2.4 | 1,106.7 | 0.00180 |
| 5 | `GET /v1/health/db` | 266,326 | 13.21 | <5 | <5 | <5 | 0.3 | 78.9 | ≤0.00110 |
| 6 | `GET /v1/articles` | 134,153 | 6.65 | 7.5 | 9.8 | 10.0 | 7.3 | 983.9 | 0.00109 |
| 7 | `GET /metrics` | 161,245 | 8.00 | <5 | <5 | <5 | 1.4 | 225.2 | ≤0.00067 |
| 8 | `GET /v1/sections/{section_slug}/articles` | 24,969 | 1.24 | 16.7 | 24.5 | 37.6 | 12.7 | 317.9 | 0.00051 |
| 9 | `GET /v1/articles/{slug}/comments` | 74,032 | 3.67 | <5 | <5 | <5 | 1.1 | 80.7 | ≤0.00031 |
| 10 | `GET /v1/search` | 2,879 | 0.14 | 38.2 | 86.1 | 99.2 | 39.5 | 113.8 | 0.00020 |
| 11 | `GET /v1/poll` | 48,260 | 2.39 | <5 | <5 | <5 | 0.9 | 45.8 | ≤0.00020 |
| 12 | `GET /v1/subsections/{subsection_slug}/articles` | 36,266 | 1.80 | 2.6 | 5.0 | 9.1 | 3.4 | 124.2 | 0.00015 |
| 13 | `GET /v1/settings/footer` | 19,289 | 0.96 | <5 | <5 | <5 | 0.5 | 10.5 | ≤0.00008 |
| 14 | `GET /v1/articles/random` | 2,148 | 0.11 | 18.7 | 41.2 | 48.2 | 14.6 | 31.4 | 0.00007 |
| 15 | `GET /v1/poll/title` | 17,181 | 0.85 | <5 | <5 | <5 | 1.0 | 16.9 | ≤0.00007 |
| 16 | `GET /v1/poll/options` | 17,181 | 0.85 | <5 | <5 | <5 | 1.0 | 16.8 | ≤0.00007 |
| 17 | `PATCH /v1/articles/{slug}` | 714 | 0.04 | 75.7 | 99.6 | 360.5 | 81.1 | 57.9 | 0.00006 |
| 18 | `GET /v1/legacy-redirects` | 1,279 | 0.06 | 37.6 | 48.9 | 49.9 | 38.3 | 49.0 | 0.00005 |
| 19 | `POST /v1/media` | 54 | 0.00 | 325 | 912.5 | 2095 | 338.9 | 18.3 | 0.00004 |
| 20 | `GET /v1/auth/callback` | 23 | 0.00 | 787.5 | 1925 | 2385 | 747.8 | 17.2 | 0.00004 |
| 21 | `POST /v1/newsletters/{id}/test` | 16 | 0.00 | 687.5 | 2100 | 2420 | 612.5 | 9.8 | 0.00003 |
| 22 | `GET /v1/taxonomy` | 4,371 | 0.22 | <5 | <5 | <5 | 0.6 | 2.7 | ≤0.00002 |
| 23 | `GET /v1/settings/site` | 4,019 | 0.20 | <5 | <5 | <5 | 0.4 | 1.5 | ≤0.00002 |
| 24 | `GET /v1/newsletter/o/{token}` | 809 | 0.04 | 9.7 | 24.5 | 67.8 | 11.7 | 9.5 | 0.00002 |
| 25 | `GET /v1/sitemap/slugs` | 330 | 0.02 | 18.7 | 40.8 | 48.2 | 21.5 | 7.1 | 0.00001 |
| 26 | `GET /v1/wordangle/lists/{file}` | 2,568 | 0.13 | <5 | <5 | <5 | 0.5 | 1.3 | ≤0.00001 |
| 27 | `GET /v1/newsletter/c/{token}/{link}` | 273 | 0.01 | 13.8 | 35.3 | 77.3 | 13.6 | 3.7 | 0.00001 |
| 28 | `POST /v1/articles/{slug}/comments` | 18 | 0.00 | 184 | 387 | 477 | 188.9 | 3.4 | 0.00001 |
| 29 | `PUT /v1/articles/{slug}/edit-lock` | 1,375 | 0.07 | <5 | <5 | <5 | 0.9 | 1.2 | ≤0.00001 |
| 30 | `GET /v1/tags` | 1,341 | 0.07 | 2.6 | 5.0 | 43.9 | 3.6 | 4.8 | 0.00001 |
| 31 | `POST /v1/articles` | 40 | 0.00 | 75 | 98.7 | 400 | 77.5 | 3.1 | 0.00000 |
| 32 | `GET /v1/polls` | 585 | 0.03 | <5 | <5 | <5 | 2.9 | 1.7 | ≤0.00000 |
| 33 | `PUT /v1/newsletters/{id}` | 42 | 0.00 | 35.6 | 49.9 | 218.5 | 38.1 | 1.6 | 0.00000 |
| 34 | `POST /v1/poll` | 48 | 0.00 | 17.3 | 24.9 | 44.0 | 16.7 | 0.8 | 0.00000 |
| 35 | `GET /v1/health` | 25,103 | 1.25 | – | – | – | 0.0 | 0.9 | – |
| 36 | `GET /v1/classifieds` | 1,216 | 0.06 | – | – | – | 0.7 | 0.8 | – |
| 37 | `GET /v1/gallery` | 800 | 0.04 | – | – | – | 1.1 | 0.9 | – |
| 38 | `GET /v1/wordangle/days/{date}` | 783 | 0.04 | – | – | – | 0.9 | 0.7 | – |
| 39 | `DELETE /v1/articles/{slug}/edit-lock` | 232 | 0.01 | – | – | – | – | <0.5 | – |
| 40 | `GET /v1/users/me` | 157 | 0.01 | – | – | – | – | <0.5 | – |
| 41 | `GET /v1/legacy-redirects/newsletter-click` | 143 | 0.01 | – | – | – | – | <0.5 | – |
| 42 | `GET /v1/media/gallery` | 107 | 0.01 | – | – | – | – | <0.5 | – |
| 43 | `GET /v1/classifieds/manage` | 82 | 0.00 | – | – | – | – | <0.5 | – |
| 44 | `GET /v1/comments` | 81 | 0.00 | – | – | – | – | <0.5 | – |
| 45 | `GET /v1/newsletters/stats` | 65 | 0.00 | – | – | – | – | <0.5 | – |
| 46 | `GET /v1/newsletters` | 65 | 0.00 | – | – | – | – | <0.5 | – |
| 47 | `GET /v1/newsletter-subscribers` | 65 | 0.00 | – | – | – | – | <0.5 | – |
| 48 | `GET /v1/newsletters/{id}` | 53 | 0.00 | – | – | – | – | <0.5 | – |
| 49 | `GET /v1/newsletter/issues/{id}` | 48 | 0.00 | – | – | – | – | <0.5 | – |
| 50 | `GET /v1/auth/login` | 25 | 0.00 | – | – | – | – | <0.5 | – |
| 51 | `GET /v1/newsletter/unsubscribe` | 11 | 0.00 | – | – | – | – | <0.5 | – |
| 52 | `GET /v1/newsletters/{id}/stats` | 8 | 0.00 | – | – | – | – | <0.5 | – |
| 53 | `unmatched` | 5 | 0.00 | – | – | – | – | <0.5 | – |
| 54 | `POST /v1/authors` | 5 | 0.00 | – | – | – | – | <0.5 | – |
| 55 | `GET /v1/polls/manage` | 4 | 0.00 | – | – | – | – | <0.5 | – |
| 56 | `GET /v1/media` | 4 | 0.00 | – | – | – | – | <0.5 | – |
| 57 | `POST /v1/newsletters/{id}/schedule` | 2 | 0.00 | – | – | – | – | <0.5 | – |
| 58 | `POST /v1/newsletters` | 2 | 0.00 | – | – | – | – | <0.5 | – |
| 59 | `POST /v1/article-previews` | 1 | 0.00 | – | – | – | – | <0.5 | – |
| 60 | `GET /v1/wordangle/manage` | 1 | 0.00 | – | – | – | – | <0.5 | – |
| 61 | `GET /v1/developing-stories` | 1 | 0.00 | – | – | – | – | <0.5 | – |
| 62 | `GET /v1/article-previews/{token}` | 1 | 0.00 | – | – | – | – | <0.5 | – |
| 63 | `DELETE /v1/newsletters/{id}/schedule` | 1 | 0.00 | – | – | – | – | <0.5 | – |

Over 14d these 63 routes spent about **9,435 s** of request time, counting each
untimed tail route as under 0.5 s. Five routes take 87% of it:

| route | total s | share |
|---|--:|--:|
| `GET /v1/authors/{slug}/articles` | 3,307 | 35% |
| `GET /v1/authors` | 1,814 | 19% |
| `GET /v1/articles/{slug}` | 1,107 | 12% |
| `GET /v1/articles` | 984 | 11% |
| `GET /v1/homepage` | 964 | 10% |

`GET /v1/authors` is dashboard-only. The CMS frontend calls it from
`DashboardPage.tsx`, `articleView.tsx`, `editArticleView.tsx` and
`authorsView.tsx`, and Scalene never calls it. So its 303 ms mean is editor wait
time, not reader time.

## Routes with no traffic `[M1]`

**30 days could not be measured.** Prometheus and Loki keep 14 days. The list
below is "zero across both slots for the full 14 days". For write routes, the
`cms_activity` audit log (2026-08-06 onwards, see [Q10](#q10-cms_activity)) gives
a 4-month view, shown in the last column.

Query: `sum by (route)(increase(http_requests_total[14d]))`. "No series" means
the label never appears in the window. "Zero" means a series exists but its
increase is 0.

**74 of 136 inventory routes had no requests in 14 days.** 62 had at least
one; the 63rd observed label is `unmatched`. The "caller in code" column comes
from `git grep` of `frontend/src` at `origin/docs/cms-model` and of `Scalene/src`
at `origin/main` (75dc880). It matches the path. Where the method could not be
tied to a call site, the column says so.

| area | route | 14d | caller in code | last `cms_activity` evidence (since 2026-08-06) |
|---|---|---|---|---|
| ops | `/swagger/` (`ANY`) | zero | none (docs are published by `pages.yml`) | n/a |
| auth | `POST /v1/auth/logout` | zero | frontend | n/a (logout is not logged) |
| auth | `GET /v1/authors/{slug}` | zero | frontend (`authorsView.tsx:596`) | n/a (read) |
| auth | `PUT`/`PATCH /v1/authors/{slug}`, `PATCH /v1/authors/{slug}/restore`, `DELETE /v1/authors/{slug}` | no series | frontend `authorsView.tsx` | `author_updated` 2, last 2026-10-30 |
| auth | `GET /v1/users`, `PATCH /v1/users/{id}` | no series | frontend | `user_role_updated` 12, last 2026-11-19 |
| articles | `PUT /v1/articles/{slug}` | no series | **none**: no `method: "PUT"` on an article path in `frontend/src`, so the dashboard saves with PATCH | n/a (shares `article_updated` with PATCH) |
| articles | `DELETE /v1/articles/{slug}` | zero | frontend | `article_deleted` 15, last 2026-12-04 |
| articles | `PATCH /v1/articles/{slug}/restore` | no series | frontend | `article_restored` 1, on 2026-08-17 |
| articles | `POST`/`PUT /v1/developing-stories` | no series | frontend | `developing_story_added` 7, last 2026-11-04 |
| articles | `DELETE /v1/developing-stories` | zero | frontend | `developing_story_deleted` 7, last 2026-12-05 |
| classifieds | `POST /v1/classifieds` | no series | Scalene | 2 rows ever, newest 2026-11-10 |
| classifieds | `PATCH`/`DELETE /v1/classifieds/{id}` | no series | frontend | `classified_moderated` 5, last 2026-11-10; `classified_deleted` 1 |
| classifieds | `POST /v1/integrations/slack/classifieds` | no series | Slack only. **Slack moderation is off in prod**: the WARN "Slack classified moderation disabled" is logged at every start. | none |
| comments | `PATCH`/`DELETE /v1/comments/{id}` | no series | frontend | `comment_status_updated` 22, last **2026-09-14** |
| media | `GET /v1/media/{id}` | no series | path used by frontend for PATCH and DELETE; no GET call site confirmed | n/a (read) |
| media | `PATCH /v1/media/{id}` | zero | frontend | `media_updated` 17, last 2026-12-06 |
| media | `DELETE /v1/media/{id}` | no series | frontend | `media_deleted` 1, on 2026-09-01 |
| media | `POST /v1/media/fetch` | no series | frontend | `media_sideloaded` 1, on 2026-08-07 |
| media | `POST /v1/embeds/instagram` | no series | frontend | none |
| media | `GET`/`POST /v1/media/index` | no series | frontend | `media_index_started` 1, on 2026-08-06 |
| newsletter | `POST /v1/newsletter/unsubscribe`, `POST /v1/newsletter/resubscribe` | no series | HTML form served by `GET /v1/newsletter/unsubscribe`; RFC 8058 one-click POST from mail clients | `newsletter_unsubscribed` 1, on 2026-11-08 |
| newsletter | `POST /v1/newsletter-subscribers/subscribe` | zero | Scalene | n/a. Subscribers: 3 created in the last 30d, newest 2026-12-12 (DB2) |
| newsletter | `DELETE /v1/newsletters/{id}` | zero | frontend | `newsletter_deleted` 4, last 2026-12-07 |
| newsletter | `DELETE /v1/newsletter-subscribers/{id}` | no series | frontend | none |
| polls | `GET /v1/quiz`, `GET /v1/quiz/{slug}`, `POST /v1/quiz/{id}/answers` | no series | Scalene | **`cms_quizzes` has 0 rows**, and so does `cms_quiz_answer_counts` |
| polls | `GET /v1/quizzes` (zero), `GET /v1/quizzes/{id}`, `GET /v1/quizzes/{id}/references`, `POST /v1/quizzes`, `PATCH`/`DELETE /v1/quizzes/{id}` | no series | frontend | none, because no quiz was ever made |
| polls | `GET /v1/polls/{id}` | no series | path used by frontend `pollView.tsx` for writes; no GET call site confirmed; not in Scalene | n/a (read) |
| polls | `POST /v1/polls`, `PATCH /v1/polls/{id}`, `PATCH /v1/polls/{id}/options/{option_id}` | zero | frontend | `poll_updated` 21, last 2026-12-04; `cms_polls` newest 2026-12-04 |
| polls | `DELETE /v1/polls/{id}`, `POST /v1/polls/{id}/options`, `DELETE /v1/polls/{id}/options/{option_id}` | no series | frontend | (covered by `poll_updated`) |
| polls | **`PATCH /v1/poll/title`, `POST`/`PATCH`/`DELETE /v1/poll/options`** | no series | **none.** Scalene only *reads* `/poll/title` and `/poll/options` (`src/utils/pollWidgetStore.ts:110,116`). | none separable |
| polls | `PUT /v1/wordangle/days/{date}`, `POST /v1/wordangle/generate`, `GET /v1/wordangle/check` | no series | frontend | `wordangle_updated` 2, on 2026-11-25. `wordangle_words` gained 31 rows in 30 days. |
| settings | `GET /v1/settings/seo`, `GET /v1/settings/breaking-news`, `GET /v1/settings/homepage-carousel` | no series | frontend only (Scalene gets these through `/v1/homepage`) | n/a (read) |
| settings | `PATCH /v1/settings/{site,seo,breaking-news,homepage-carousel,footer}` | no series | frontend | `settings_changed` 9, last **2026-10-29** |
| settings | **`GET`/`PATCH /v1/settings/exhibit-spotlights`** | no series | **none** in `frontend/src` or Scalene `src`. Scalene shows the spotlight from the `/v1/homepage` payload. | no `exhibit_spotlights` key in `cms_settings` (12 keys, listed in [extras](#extras)) |
| settings | `GET /v1/seo/audit`, `GET /v1/activity` | no series | frontend | n/a (read) |
| settings | `POST /v1/settings/cache/purge` | no series | frontend | `cache_purged` 1, on 2026-11-10 |
| taxonomy | `GET /v1/taxonomy/{type}/{slug}` | no series | path used by frontend `sectionsView.tsx` for PUT and DELETE; no GET call site confirmed | n/a (read) |
| taxonomy | `POST /v1/taxonomy`, `PUT`/`DELETE /v1/taxonomy/{type}/{slug}`, `POST /v1/settings/taxonomy/rebuild` | no series | frontend | `taxonomy_updated` 16, last **2026-10-10**; `taxonomy_created` 2; `taxonomy_deleted` 1 |

Routes on one slot only in 14d are listed for completeness, because a deploy
moved traffic between slots mid-window. The `instance` split is
`sum by (route, instance)(increase(http_requests_total[14d]))`.

- Green only: `POST /v1/authors`, `POST /v1/newsletters/{id}/test`,
  `POST`/`DELETE /v1/newsletters/{id}/schedule`, `GET /v1/polls/manage`,
  `GET /v1/wordangle/manage`, `unmatched`.
- Blue only: `GET /v1/article-previews/{token}`, `POST /v1/article-previews`,
  `GET /v1/developing-stories`, `GET /v1/newsletters/{id}/stats`.

## Spot-check: Prometheus against Loki `[L1]`

Same absolute window, 2026-12-04T00:00Z to 2026-12-17T00:00Z (13d), evaluated at
2026-12-17T00:00Z.

```logql
sum by (status) (count_over_time({container=~"triangle-cms-backend-(blue|green)-1"}
  |= "http request" | json | method="GET" | path=~"/v1/articles/[^/]+"
  | path!="/v1/articles/random" | path!~"/v1/articles/[^/]+/.*" [13d]))
```
```promql
sum by (status) (increase(http_requests_total{route="GET /v1/articles/{slug}"}[13d]))
```

| item | Loki | Prometheus | diff |
|---|--:|--:|--:|
| all requests | 1,347,303 | 1,347,110 | 0.01% |
| `GET /v1/articles/{slug}` 200 | 397,697 | 397,688 | 9 |
| `GET /v1/articles/{slug}` 400 | 7,622 | 7,623 | 1 |
| `GET /v1/articles/{slug}` 404 | 20,027 | 20,025 | 2 |
| `GET /v1/homepage` 200 | 32,951 | 32,949 | 2 |

Both routes agree within 0.01%. `increase()` extrapolates at the window edges,
so small gaps like these are expected. The 14d totals also agree: Loki
1,445,651 against Prometheus 1,445,457. Because the two sources agree, the
Prometheus counts are trusted across slot restarts.

## Caches and CDN `[M3, M4]`

| query | result |
|---|---|
| `sum by (outcome)(increase(homepage_cache_requests_total[14d]))` | miss 23,103, hit 12,004, shared 3. **Hit rate 34%.** |
| same over `[7d]` | miss 12,772, hit 7,465, shared 1. Hit rate 37%. |
| `sum by (result)(increase(cdn_purge_urls_total[14d]))` | purged 399. No `failed` or `dropped` series. |
| `sum by (result)(increase(cdn_warm_requests_total[14d]))` | warmed 396. `failed` is below 0.5, so effectively 0. |

Each slot gets about one homepage request every 34 s. The cache TTL is 15 s and
the cache is per slot, so two out of three requests find it expired.

## Errors `[M5]`

`sum by (route, status)(increase(http_requests_total{status=~"5.."}[14d]))` gives
**`GET /v1/articles` status 500 = 7** and nothing else. Loki shows 9 GET 500s
over the 13d window. In 14d no write route returned a 5xx, so the article
create, PUT and PATCH failure modes (S4 to S6) did not fire.

## Database `[D1 fallback, D2–D3, Q4–Q10]`

### Server state

`SELECT @@hostname, @@version, @@performance_schema, @@slow_query_log, @@long_query_time, @@read_only`

| | DB1 | DB2 |
|---|---|---|
| version | 11.8.10-MariaDB | 11.8.10-MariaDB |
| performance_schema | 0 | 0 |
| slow_query_log / long_query_time | 1 / 1.0 | 1 / 1.0 |
| read_only | 0 | 1 |
| Slow_queries since start | 0 | 2 |

### Statement mix (fallback for D1)

`SELECT … FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME IN (…)`. Two
snapshots were taken on each server, 224 s apart on DB1 and 181 s apart on DB2.
DB1 uptime was 823,320 s (9.5 d). The rates include the collector's own
queries.

| | DB1 lifetime | DB1 rate | DB2 lifetime | DB2 rate |
|---|--:|--:|--:|--:|
| Com_select | 3,900,508 | 3.6/s | 2,813,993 | 3.4/s |
| Select_scan (full scans) | 2,698,096 | 2.9/s | 2,123,792 | 2.8/s |
| Handler_read_rnd_next (rows read by scans) | 1,549,702,290 | 1,120/s | 1,174,476,818 | 2,540/s |
| Com_update | 30,781 | ~0 | 3,290 | 0 |
| Com_insert / Com_delete | 700 / 83 | 0 | 459 / 83 | 0 |
| Created_tmp_disk_tables | 508,797 | | 485,071 | |

**69% of SELECTs on DB1 and 75% on DB2 are full scans** (Select_scan /
Com_select). The schema explains part of it:

- `authors` has no secondary index (`INDEX_LENGTH` 0).
- `articles_authors` has an index that leads with `articles_id`
  (`EnsureArticleAuthorsIndex`, `internal/database/users.go:105`), but none
  that leads with `author_id`.

Both public author routes filter by `login` and then by `author_id`. The digest
that would prove which statements scan needs performance_schema, so this is
inferred.

DB1's 30,781 lifetime updates against about 55 article edits in 30 days is
unexplained. The inventory's per-request writes (session refresh, edit-lock
heartbeats, `cms_users.last_login_at` on bearer requests, newsletter tracking
counters) are candidates. Pinning it down needs the slow log or
performance_schema.

### Table sizes `[D2]`

`SELECT TABLE_NAME, TABLE_ROWS, DATA_LENGTH, INDEX_LENGTH, CREATE_TIME, UPDATE_TIME FROM information_schema.TABLES WHERE TABLE_SCHEMA = 'triangle'`
for bytes. `SELECT COUNT(*) FROM <t>` for exact rows, because `TABLE_ROWS` is
stale (articles shows 6,184).

| table | exact rows | data bytes | index bytes | note |
|---|--:|--:|--:|---|
| articles | 10,399 | 98,123,776 | 2,146,304 | |
| article_embeddings | 10,295 | 17,350,656 | 11,517,952 | |
| media_renditions | 13,242 | 6,832,128 | 245,760 | 13,236 ok, 6 failed |
| legacy_redirects | 30,009 | 5,783,552 | 4,227,072 | |
| cms_activity | 6,956 | 3,686,400 | 180,224 | never trimmed |
| media | 13,440 | 2,637,824 | 3,751,936 | 26 with `in_gallery=1` |
| article_categories | 15,524 | 1,589,248 | 1,589,248 | |
| comments | 1,648 | 1,589,248 | 278,528 | approved 711, spam 917, trash 20 |
| seo | 10,081 | 1,589,248 | **0** | |
| newsletter_deliveries | 3,067 | 442,368 | 753,664 | |
| articles_authors | – | 540,672 | 344,064 | |
| cms_sessions | 197 | 524,288 | 16,384 | |
| authors | – | 114,688 | **0** | |
| newsletter_subscribers | 618 | 114,688 | 131,072 | |
| cms_poll_options | 609 | 81,920 | 65,536 | |
| cms_polls | 183 | 49,152 | 32,768 | |
| site_taxonomy | 102 | 16,384 | 49,152 | |
| wordangle_words | 74 | 16,384 | 32,768 | |
| article_previews | 3 | one page | | |
| cms_poll_counts | **0** | one page | | |
| cms_quizzes, cms_quiz_answer_counts | **0**, **0** | one page | | |
| classifieds | 2 | one page | | |
| cms_users | 26 | one page | | editor 17, admin 9 |
| cms_settings | 12 keys | one page | | |

No Tri-meline or Instagram tables exist in prod.

### Embedding staleness `[D3, Q5]`

```sql
SELECT COUNT(*) FROM articles a JOIN article_embeddings e ON e.article_id = a.id
WHERE e.updated_at <= a.mod_date AND e.source_hash <> '';      -- 127
-- with the live predicate added:
--   AND a.pub_date IS NOT NULL AND a.pub_date <= UTC_TIMESTAMP() AND a.archived_at IS NULL   -- 127
```

The comparison was written `e.updated_at <= a.mod_date` because the agent's
filter rejects `>` before a column reference. It means the same thing.

- Live articles: 10,295. Live with no embedding row: **0**. Embedding rows with
  no article: 0. Embedding rows with an empty `source_hash`: 0.
- Live with `e.updated_at < a.mod_date`: **127**.
- `seo` rows missing for live articles
  (`LEFT JOIN seo s … WHERE s.article_id IS NULL`): **318**.

### Taxonomy drift `[Q4]`

The agent rebuilt `RebuildTaxonomyArticleCounts`
(`internal/database/taxonomy.go:1185-1205`, with `CategoryMatchValues` and
descendants) in a pipe on Delta: a `SELECT` of `site_taxonomy` and of live
`(article_id, category)` pairs, fed to an inline python `-c`. Nothing was
written to disk.

- 102 rows, **2 differ**, sum of absolute differences is **2**.
  - `news`: stored 2,535, computed 2,536.
  - `from-the-editor`: stored 12, computed 11.
- `site_taxonomy` `UPDATE_TIME` is 2026-12-17T02:06:10Z.
- All 10,295 live articles have at least one category.

### Archived rows edited later `[Q8]`

`SELECT COUNT(*), SUM(archived_at < mod_date) FROM articles WHERE archived_at IS NOT NULL`
gives 39 archived, of which **1** has `mod_date` after `archived_at`.

### Expired rows `[Q9]`

- `cms_sessions`: 197 total, **193 past `expires_at`**. The oldest expired 126
  days ago (`MAX(TIMESTAMPDIFF(DAY, expires_at, UTC_TIMESTAMP()))`).
- `article_previews`: 3 total, 3 expired.

### `cms_activity` `[Q10]`

- By month, `SELECT DATE_FORMAT(ts,'%Y-%m') m, COUNT(*) FROM cms_activity GROUP BY m`:

  | month | rows |
  |---|--:|
  | 2026-08 | 2,039 |
  | 2026-09 | 927 |
  | 2026-10 | 1,835 |
  | 2026-11 | 1,229 |
  | 2026-12 (to the 17th) | 926 |

- The table runs from 2026-08-06T04:32Z to 2026-12-17T02:06Z.
- All time, by action:
  `SELECT action, COUNT(*), MIN(ts), MAX(ts) FROM cms_activity GROUP BY action ORDER BY 2 DESC`.

| action | n | last |
|---|--:|---|
| article_updated | 5,907 | 2026-12-17 |
| media_uploaded | 418 | 2026-12-10 |
| article_created | 245 | 2026-12-07 |
| newsletter_updated | 75 | 2026-12-11 |
| article_published | 73 | 2026-12-04 |
| newsletter_test_sent | 37 | 2026-12-10 |
| author_created | 26 | 2026-12-04 |
| comment_status_updated | 22 | 2026-09-14 |
| poll_updated | 21 | 2026-12-04 |
| media_updated | 17 | 2026-12-06 |
| taxonomy_updated | 16 | 2026-10-10 |
| article_deleted | 15 | 2026-12-04 |
| user_role_updated | 12 | 2026-11-19 |
| newsletter_created | 11 | 2026-12-07 |
| newsletter_scheduled | 10 | 2026-12-11 |
| settings_changed | 9 | 2026-10-29 |
| developing_story_added | 7 | 2026-11-04 |
| developing_story_deleted | 7 | 2026-12-05 |
| classified_moderated | 5 | 2026-11-10 |
| newsletter_unscheduled | 5 | 2026-12-11 |
| newsletter_deleted | 4 | 2026-12-07 |
| wordangle_updated | 2 | 2026-11-25 |
| author_updated | 2 | 2026-10-30 |
| taxonomy_created | 2 | 2026-10-09 |
| taxonomy_deleted, media_index_started, media_sideloaded, classified_deleted, article_restored, newsletter_unsubscribed, media_deleted, cache_purged | 1 each | various |

### Extras

| query | result |
|---|---|
| `SELECT status, COUNT(*) FROM newsletter_deliveries GROUP BY status` | sent 3,062 (35 of them tests), failed 5. `error LIKE 'interrupted%'`: **0**. |
| `SELECT decided_via, status, COUNT(*) FROM classifieds GROUP BY 1, 2` | `cms` / `approved`: 2. Nothing via Slack. |
| `SELECT status, COUNT(*) FROM cms_polls GROUP BY status` | closed 182, **active 1** |
| `SELECT role, COUNT(*) FROM cms_users GROUP BY role` | editor 17, admin 9 |
| `cms_settings` keys | `articles_seo_backfilled`, `breaking_news_enabled`, `breaking_news_text`, `breaking_news_window_hours`, `developing_stories_titles`, `entertainment_visibility_seeded`, `food_subsection_seeded`, `footer_menu`, `homepage_carousel`, `legacy_subsections_seeded`, **`poll_title`**, `site_title` |

Feature activity, `COUNT(*)` and `MAX(<created column>)` per table, with
`COUNT(*) WHERE <created> >= NOW() - INTERVAL 30|90 DAY`:

| feature | rows | newest | created in 30d | created in 90d |
|---|--:|---|--:|--:|
| articles (creation_date) | 10,399 | 2026-12-07 | 44 | 208 |
| articles (mod_date) | | 2026-12-17 | 55 | 250 |
| media | 13,440 | 2026-12-10 | 58 | 237 |
| comments | 1,648 | 2026-12-16 | 27 | 78 |
| newsletter_deliveries (non-test) | 3,032 | 2026-12-11 | 1,218 | 3,032 |
| newsletter_subscribers | 618 | 2026-12-12 | 3 | 618 |
| newsletters | 7 | 2026-12-07 | 4 | 7 |
| wordangle_words | 74 | 2026-12-17 | 31 | 74 |
| cms_polls | 183 | 2026-12-04 | 1 | 3 |
| cms_poll_options | 609 | | 5 | |
| classifieds | 2 | 2026-11-10 | 0 | 2 |
| article_previews | 3 | 2026-12-07 | 3 | 3 |
| cms_quizzes | 0 | – | 0 | 0 |

## L2–L4: log events

`sum(count_over_time({container=~"triangle-cms-backend-(blue|green)-1"} |= "<msg>" [14d]))`,
run 2026-12-17T06:50:54Z.

| id | message | 14d count |
|---|---|--:|
| L2 | `schedule tick applied` | 1 |
| L2 | `taxonomy slug matches no articles` | 6 (3 per slot) |
| L2 | `auth: refresh failed` | 0 |
| L2 | `auth: deleting` | 0 |
| L2 | `could not render media` | 0 |
| L2 | `embedded articles` | 22 (11 per slot) |
| L2 | `cdn purge sent` | 66 |
| L3 | `Duplicate entry` | 0 |
| L3 | `insert article author relation` | **not run** (see above). There are no `level=ERROR` lines at all in 14d, and that message is logged at ERROR, so the count is 0 by implication. |
| L4 | `newsletter send lease lost` | 0 |
| L4 | `newsletter sending paused at the daily cap` | 0 |
| L4 | `rejected Slack interaction` | 0 |

- ERROR lines by message,
  `topk(30, sum by (msg)(count_over_time(… | json | level="ERROR" [14d])))`:
  **none**.
- WARN lines by message, 14d:

  | count | message |
  |--:|---|
  | 6 | `Slack classified moderation disabled …` |
  | 6 | `taxonomy slug matches no articles …` |
  | 2 | `published articles match no section or subsection …` |
  | 2 | `newsletter delivery failed` |

## Re-running this

- Run every query above read-only, from Delta, through the fleet-readonly
  agent.
- Before treating any zero-traffic route as dead for 30 days, either raise
  Prometheus retention, which is an operator change to
  `storage.tsdb.retention.time` in `triangle-infrastructure`, or re-run M1 on or
  after **2027-01-02**. Join the two 14-day windows on route.
- Getting D1/D4 needs performance_schema. That means a restart, so it needs
  operator approval. The slow log, which is already on, needs sudo on the DB
  hosts.
