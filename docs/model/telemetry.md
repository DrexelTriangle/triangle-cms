# Production baseline, 3 to 17 December 2026

Request counts and times from both slots, read on 2026-12-17. Prometheus and
Loki keep two weeks, so this window can no longer be pulled: it is the "before" for the speed work in [`cuts.md`](cuts.md). The
longer first version is in commit `0c5c059`.

Over the 14 days there were 1,445,457 requests, which took about 9,435 seconds
in all. Loki's request log agreed with Prometheus to 0.01%.

## Where the time goes

| route | requests | mean ms | p95 ms | total s | share |
|---|--:|--:|--:|--:|--:|
| `GET /v1/authors/{slug}/articles` | 99,039 | 33.4 | 59.3 | 3,307 | 35% |
| `GET /v1/authors` | 5,978 | 303.4 | 487.5 | 1,814 | 19% |
| `GET /v1/articles/{slug}` | 454,414 | 2.4 | 4.8 | 1,107 | 12% |
| `GET /v1/articles` | 134,153 | 7.3 | 9.8 | 984 | 10% |
| `GET /v1/homepage` | 35,114 | 27.5 | 71.6 | 964 | 10% |
| `GET /v1/sections/{section_slug}/articles` | 24,969 | 12.7 | 24.5 | 318 | 3% |
| `GET /metrics` | 161,245 | 1.4 | <5 | 225 | 2% |
| `GET /v1/subsections/{subsection_slug}/articles` | 36,266 | 3.4 | 5.0 | 124 | 1% |
| `GET /v1/search` | 2,879 | 39.5 | 86.1 | 114 | 1% |
| `GET /v1/articles/{slug}/comments` | 74,032 | 1.1 | <5 | 81 | 1% |
| `GET /v1/health/db` | 266,326 | 0.3 | <5 | 79 | 1% |
| `PATCH /v1/articles/{slug}` | 714 | 81.1 | 99.6 | 58 | 1% |
| `GET /v1/legacy-redirects` | 1,279 | 38.3 | 48.9 | 49 | 1% |
| `GET /v1/poll` | 48,260 | 0.9 | <5 | 46 | <1% |

Every other route took under 35 seconds in total.

- **Homepage cache:** 34% of requests were hits (12,004 hits, 23,103 misses).
- **Errors:** seven 500s, all on `GET /v1/articles`. No write returned a 5xx.
- **Full scans:** about 70% of SELECTs on both database servers.
  `authors` has only its primary key, and no index on `articles_authors` starts
  with `author_id`.

## Routes with no requests

74 of 136 routes had none. Most are editorial tools that are rarely needed; the
activity log, which goes back to August, shows them in use. These are the ones
with nothing behind them:

| route | also |
|---|---|
| `PUT /v1/articles/{slug}` | no caller in the dashboard or Scalene |
| `PATCH /v1/poll/title`; `POST`, `PATCH`, `DELETE /v1/poll/options` | no caller in either |
| `GET`, `PATCH /v1/settings/exhibit-spotlights` | no caller in either, and nothing is stored |
| all 9 quiz routes | no quiz was ever made |
| `POST /v1/integrations/slack/classifieds` | Slack moderation is switched off |
| `/swagger/` | the docs are also on GitHub Pages |
| `POST /v1/embeds/instagram` | removed by #290 |

## Pulling it again

Read-only, from the CMS host. The `route` label is the `METHOD path` used in
`contract.txt`.

```promql
sum by (route) (increase(http_requests_total[14d]))
sum by (route) (increase(http_request_duration_seconds_sum[14d]))
histogram_quantile(0.95, sum by (route, le) (rate(http_request_duration_seconds_bucket[14d])))
sum by (outcome) (increase(homepage_cache_requests_total[14d]))
```

The smallest histogram bucket is 5 ms, so a p95 below that is only "<5".
Pulling the counts again on 2027-01-02 or later gives a second window, and so a
month without traffic, before a route is removed.
