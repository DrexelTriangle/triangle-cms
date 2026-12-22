# TLA+ specs

Seven small specs of the CMS's concurrent parts, checked with TLC. Compared by
hand with `main` (`77e85f7`) and the open PRs named below on 2026-12-22.

```bash
./check.sh              # every config, about 30 s; needs Java, fetches TLC once
./check.sh stall        # configs whose name contains "stall", with traces
```

Each `cfg/<Spec>.<case>.cfg` starts with `EXPECT:`, either `pass` or the property
TLC must find broken. `check.sh` fails if any result differs, so a config for a
known bug stops matching if the spec stops showing that bug.

## What each spec covers

Paths are under `server/internal/`. If you change one of these functions, change
the spec too. The `TLA+ specs` workflow runs when one of these files changes, but
it only checks the specs: **it cannot see that the Go code has moved away from
them.** If you add a file here, add it to `.github/workflows/tla.yml`.

| spec | Go functions |
|---|---|
| `NewsletterSend` | `newsletter/worker.go`: `Tick`, `deliver`, `maySend`; `newsletter/slot.go`: `Active`; `database/newsletter_send.go`: `AcquireNewsletterSend`, `ClaimNewsletterDelivery`, `completeNewsletterSend`, `FinishNewsletterDelivery`, `ReleaseNewsletterSend`; `mailer/gmail.go`: `Send` (which errors are retried) |
| `EmbeddingReconciler` | `embeddings/reconciler.go`: `pass`; `database/article_embeddings.go`: `StaleEmbeddingArticles`, `SaveArticleEmbedding`, and #284's `markEmbeddingChecked` |
| `ArticleCounts` | `handlers/handlers.go`: `PostArticles`, `PutArticle`, `PatchArticle`, `DeleteArticle`, `RestoreArticle`, `adjustTaxonomyArticleCounts`, `reconcileTaxonomyArticleCounts`; `database/scheduling.go`: `PublishDueArticles`; `database/taxonomy.go`: #285's `RecountTaxonomyForCategories` |
| `SchedulerTick` | `database/scheduling.go`: `PublishDueArticles`, `RunScheduler`; `handlers/cdn_purge.go`: `PurgePublishedArticles`; `database/quiz_references.go`: #288's `UnpublishedQuizIDs` |
| `SessionRefresh` | `middleware/auth.go`: `resolveUser`; `database/sessions.go`: `UpdateSessionTokens`, `DeleteSession` |
| `PollActivation` | `database/polls.go`: `CreatePoll`, `closeRunningPollsTx` |
| `ClassifiedModeration` | `handlers/slack.go`: `PostSlackClassifiedAction`; `handlers/classifieds.go`: the moderation handler; `database/classifieds.go`: `SetClassifiedStatus` |

The CDN purge queue has its own TLA+ model in `formal/cdnpurge` of
[review-kit PR #1](https://github.com/ssavutu/review-kit/pull/1) (private repo).

## Results

"Today" is `main`. A `prNNN` case is code in an open PR; when that PR merges,
its case becomes the new `today` and the old one can go.

| spec | case | result |
|---|---|---|
| `NewsletterSend` | `design`: one crash, two slot switches | pass: at most once, and every issue finishes |
| | `stall-once`: a live sender also pauses past its 2 min lease | pass: still at most once. This rests on `AcquireNewsletterSend` failing interrupted rows; requeueing them instead makes TLC find a duplicate |
| | `stall` | **`NoStranded` broken** (S16) |
| | `stall-guarded`: S16 fixed | pass |
| | `gmail5xx`: Gmail takes the mail but answers 5xx | `AtMostOnce` broken. Accepted on purpose, see the comment in `gmail.go` |
| `EmbeddingReconciler` | `today` | **`CatchesUp` broken** (S1) |
| | `window-only`: S17 fixed, S1 not | broken by S1 alone |
| | `pr284`: S1 fixed | **`StaleIsCandidate` broken** (S17) |
| | `pr284-stamped`: both fixed | pass |
| `ArticleCounts` | `today` | **`RightWhenQuiet` broken** (S2) |
| | `pr285-first`: recount without the row lock | broken: two saves lose an update |
| | `pr285` | pass once saves settle |
| | `pr285-crash` | `AlwaysRight` broken: a crash between the write and the recount leaves the count off until the next write to that section or a manual rebuild (the boot-time rebuild is off by default) |
| | `pr285-on-288`: every recount inside its write's transaction | pass in every committed state. **No branch does this yet**, see below |
| `SchedulerTick` | `today` | **`QuizGateHolds` broken** (S9) |
| | `pr288-one-deploy`: one slot still on the old release | broken, as #288 warns |
| | `pr288` | pass; also published once, and the purge is always queued |
| | `pr288-unpublish`: quiz unpublished mid-tick | broken: the small window #288 accepts |
| | `crash`: between the UPDATE and queueing the purge | **`PurgeFollows` broken** (S18) |
| `SessionRefresh` | `no-rotation` | pass, but only a baseline: without rotation a refresh cannot fail here |
| | `rotation`: the provider rotates refresh tokens | **`NoSpuriousLogout` broken** (S11) |
| | `compare-delete`: delete only if the failed token is still stored | **still broken**: the loser can delete the row before the winner has stored its new token |
| | `lock`: one refresh at a time per session, re-reading the row under the lock | pass |
| `PollActivation` | `today` (REPEATABLE READ) | pass |
| | `read-committed` | broken: `CreatePoll` relies on gap locks, so don't lower its isolation level |
| `ClassifiedModeration` | `today` | **broken** (S15): a Slack click can overrule a CMS decision |
| | `conditional`: `AND status = 'pending'` on Slack's UPDATE | pass |

## Where the specs and the code differ

- **`ArticleCounts`, `pr285-on-288`** is a target, not a description. #288 still
  adjusts counts by one, and the two PRs have not been combined. #288 also leaves
  archive, restore and the scheduler outside a transaction. Until those are
  covered too, `pr285-crash` describes them.
- **`SchedulerTick` stops when the purge is queued.** The queue is in memory, and
  since #289 it holds purges while the public site is down, so a crash can lose
  them for much longer than this spec shows. A normal shutdown during such an
  outage also drops the homepage and section purges, on purpose, and logs them.
- **`SessionRefresh`** has no timeouts (#298 changes those) and no crash between
  the provider's answer and the UPDATE. It does not know whether Authentik
  rotates refresh tokens.
- **`PollActivation`** encodes our reading of InnoDB's gap locks. It was not
  tested against MariaDB. It leaves out `UpdatePoll`, which can also put a poll
  live, and `ReconcileDuePolls`, which closes an extra live poll within a minute.
- **`NewsletterSend`** leaves out the daily cap, test sends and unsubscribes.
- **`EmbeddingReconciler`** starts with every article embedded. First-time
  embedding (`ArticlesNeedingEmbeddings`) saves through the same function, so S17
  applies there too. It assumes the app's and the database's clocks agree.

## What a pass means

TLC tried every interleaving of a **small** instance: 2 slots, 2 or 3 rows, and a
few crashes, switches or saves. That is strong evidence, not a proof for all
sizes, and it is about the spec, not the Go code.
