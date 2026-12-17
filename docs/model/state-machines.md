# State machines (input for phase 3 TLA+)

Each entity below lists its state encoding, its states, the transitions with
their trigger (route or job), guards, DB writes and whether they run in a
transaction, and the invariants a spec should check. Paths are relative to
`server/`. "tx: no" means the writes are separate autocommit statements.

Concurrency context that every spec needs:

- **Two slots.** Blue and green both run every background job (scheduler,
  newsletter worker, both reconcilers, variant index, purger). The idle slot
  runs the previous release until the next deploy (`AGENTS.md`). In-process
  state (locks, caches, job status) is per slot and never shared.
- **MaxScale.** Writes go to the primary; reads may land on a replica, and
  `ROW_COUNT()`/`LAST_INSERT_ID()` after a write are unreliable. The server
  connects with `clientFoundRows=true` (`internal/database/database.go`, `buildDSN`).
- **Advisory locks** use `GET_LOCK(name, 0)` on a dedicated connection, which
  makes them try-locks: the losing slot skips the pass.

---

## 1. Article

**Encoding.** There is no status column. State is derived from `pub_date`,
`scheduled_pub_date`, `archived_at`, plus `last_pub_date`, which parks a live
date while the article is a draft. Columns are added at boot by
`EnsureArticlesSchema` (`internal/database/users.go:12-24`). The API status is
derived in `internal/database/http_models.go:320-331`. "Live" is
`pub_date IS NOT NULL AND pub_date <= UTC_TIMESTAMP() AND archived_at IS NULL`.

**States.** `archived` is orthogonal: any of the first three can also be archived.

| state | pub_date | scheduled_pub_date | archived_at |
|---|---|---|---|
| Draft | NULL | NULL | NULL |
| Scheduled | NULL | set | NULL |
| Live | ≤ now | NULL | NULL |
| Future-dated | > now | NULL | NULL (only through PUT with an explicit future `published_date`) |
| Archived(x) | as x | as x | set |

**Transitions** (tx: no for all of them, except the author replacement inside each, which has its own tx)

| from → to | trigger | guards | writes | side effects |
|---|---|---|---|---|
| ∅ → Draft/Scheduled/Live | `POST /v1/articles` (`PostArticles`, `internal/handlers/handlers.go:2496`) | editor or admin (`requireArticleWriteRole`, `:318`); `GET_LOCK` on the slug candidate (`:148-214`); slug probe loop (`:192`); quiz gate (`internal/handlers/quiz_references.go:75`) | INSERT articles (`:2526`); `ReplaceArticleAuthors` (tx: DELETE + N INSERT + N SELECT + UPDATE articles, `internal/database/http_models.go:576-639`); `ReplaceArticleCategories` (DELETE + INSERT, no tx, `internal/database/article_categories.go:106-121`); `site_taxonomy` +1 on every category, drafts included (`:2543`) | CDN purge, activity log |
| any non-archived → any non-archived | `PUT /v1/articles/{slug}` (`PutArticle`, `:2568`) | role; per-process mutex keyed by the article (`internal/handlers/article_locks.go:12-53`); `rejectTakenSlug` (`:242-265`); quiz gate | full-row UPDATE of 18 columns (`internal/database/http_models.go:997-1028`); authors; categories; count reconcile (`:2664`) | purge before and after; activity |
| Live → Draft | `PATCH {status: draft}` (`PatchArticle`, `:2686`; `articlePatchDateColumns`, `:604-631`) | as PUT | `last_pub_date := pub_date`, `pub_date := NULL`, `scheduled := NULL`; `mod_date` | purge; activity. **Counts not adjusted.** |
| Draft → Live | `PATCH {status: published}` | as PUT, plus the quiz gate on going live | `pub_date := last_pub_date` if set, else now | purge; activity. **Counts not adjusted.** |
| Draft → Scheduled | `PATCH`/`PUT` with a future `published_date` (`:2827-2838`) | as PUT | `scheduled_pub_date := t` | |
| Scheduled → Live | `RunScheduler`, every 1 min on both slots (`internal/database/scheduling.go:155`, `:58-91`) | `archived_at IS NULL AND scheduled_pub_date <= UTC_TIMESTAMP()`, re-checked inside the UPDATE | `pub_date := scheduled_pub_date, scheduled_pub_date := NULL` (one UPDATE … WHERE id IN (…)) | purge through `PurgePublishedArticles` (`internal/handlers/cdn_purge.go:408`). **No quiz gate, no count adjust, no activity, no `mod_date`.** |
| x → Archived(x) | `DELETE /v1/articles/{slug}` (`:3050`) | role; mutex | `archived_at := NOW()` (`:3081`); count −1 (`:3090`) | purge; activity |
| Archived(x) → x | `PATCH /v1/articles/{slug}/restore` (`:3108`) | role; mutex | `archived_at := NULL` (`:3139`); count +1 (`:3148`) | purge; activity. A Live x is public again at once. |
| Archived(x) → Archived(x') | `PUT`/`PATCH` on an archived slug | `ResolveArticleIDBySlug` falls back to archived rows (`internal/database/http_models.go:903-908`); `articleWhere` has no archived predicate (`:128-133`) | UPDATE on the archived row | findings S7, needs confirmation |

No route hard-deletes an article.

**Invariants to check.**

1. `scheduled_pub_date ≠ NULL ⇒ pub_date = NULL`. The scheduler and PATCH preserve it; the spec should check that PUT does.
2. `site_taxonomy.article_count[s] = |{live articles in s or its descendants or aliases}|`. This **fails** today (findings S2): increments count drafts, the scheduler and PATCH publish adjust nothing, and increments skip ancestors. Model the counts as a separate variable, updated by the transitions above, and let TLC find the drift.
3. `article_categories` mirrors `articles.categories`. Between the DELETE and the INSERT of `ReplaceArticleCategories`, a reader sees no categories, so section pages can briefly drop the article.
4. `articles.authors/author_ids` mirrors `articles_authors`. This holds, because the authors tx updates both.
5. Slug uniqueness among non-archived rows. Create holds `GET_LOCK`; rename does not (findings S8).

**Edit lease** (advisory, editor UI). Per-slot, in-memory map with a 90 s TTL
(`internal/handlers/article_locks.go:59-116`). `PUT …/edit-lock` takes it, or
returns 409 if someone else holds it live; `DELETE …/edit-lock` releases it if
you are the holder. **No write route checks it**, so it is advice to the UI,
not exclusion. Across slots it is invisible. States: Free, Held(user, expiry).
Held → Free on release or expiry.

**Preview token.** `POST /v1/article-previews` (editor) inserts a 32-byte
random token with a 24 h TTL (`internal/handlers/article_preview.go:29-44`,
`:226`). The same insert sweeps expired rows (`internal/database/article_previews.go:32`).
`GET /v1/article-previews/{token}` is public and reads inside a read-write tx so
that MaxScale routes it to the primary (`:46-73`). States: Valid → Expired (by
time). There is no revocation and no single use.

---

## 2. Comment

**Encoding.** `comments.status` ∈ {pending, approved, spam, trash} (`internal/database/comments.go:12-17`).

| from → to | trigger | guards | writes |
|---|---|---|---|
| ∅ → pending / approved / spam | `POST /v1/articles/{slug}/comments` (`internal/handlers/handlers.go:2181`) | 5/min per IP; article live and open for comments (`comments.go:159-176`); parent approved (`:178-199`); Akismet verdict; Akismet error → pending | one INSERT (`:201-215`) |
| any → any | `PATCH /v1/comments/{id}` (`:2421` → `comments.go:532-547`) | signed in. **No state guard**; any-to-any. | UPDATE status; activity |
| any → ∅ | `DELETE /v1/comments/{id}` (`:2464` → `comments.go:549-558`) | signed in | hard DELETE; replies are not cascaded (they keep a dangling `parent_id`) |

Invariant to check: every approved reply has an approved parent. It **fails**
after a parent is moved off approved or deleted.

---

## 3. Author

| from → to | trigger | guard | writes |
|---|---|---|---|
| ∅ → Active | `POST /v1/authors` | editor or admin | INSERT |
| Active → Active | `PUT`/`PATCH /v1/authors/{slug}` (`internal/handlers/handlers.go:1035`) | admin; `archived_at IS NULL` in the WHERE (`:1073`) | UPDATE; a slug change rewrites `login` with no uniqueness check in code |
| Active → Archived | `DELETE /v1/authors/{slug}` (`:1111`) | admin | `archived_at := NOW()`; author pages purged |
| Archived → Active | `PATCH /v1/authors/{slug}/restore` (`:1147`) | admin | `archived_at := NULL`; purge |

`articles_authors` rows stay in place across archive and restore.

---

## 4. Media item and its renditions

**Media row.** States: Absent, Library (`in_gallery = 0`), Gallery (`in_gallery = 1`), Gone.
The upload file is content-addressed, and the file and the row are separate
resources with no tx between them.

| from → to | trigger | guards | writes (in order) |
|---|---|---|---|
| Absent → Library | `POST /v1/media` (`internal/handlers/media.go:190`) | signed in; size ≤ 90 MiB (`:50`, `:202`); MIME sniff (`internal/mediatype/mediatype.go:31`) | temp file → rename to content name (`:585-634`) → `InsertOrGetMedia` (`internal/database/media.go:293`). A failed insert leaves an orphan file; a retry reuses it (`:726`). |
| Absent → Library | `POST /v1/media/fetch` (`:369`) | signed in; http(s); SSRF dial guard (`:491`); 30 s timeout | same as upload |
| Absent → Library ×N | `POST /v1/embeds/instagram` (`internal/handlers/instagram.go:86`) | signed in; ≤ 10 images | per image; no rollback when image k fails |
| Absent → Library | `POST /v1/media/index` background walk (`internal/handlers/media.go:1215-1238`) | admin; per-slot `tryStart` (409 if running); 2 h timeout; **no cross-slot lock** | INSERT per new path; duplicate key = skipped |
| Library ↔ Gallery, metadata | `PATCH /v1/media/{id}` (`:1001`) | signed in | UPDATE media (`internal/database/media.go:336`) |
| any → Gone | `DELETE /v1/media/{id}` (`:1053`) | admin; `MediaPathInUse` = 409 (`internal/database/media.go:380-393`) | DELETE row (`:1081`), then unlink the file unless `keep_file` (`:1097`). Check, delete and unlink are three steps with no lock (findings S10). |

**Media index job** (per slot, in memory): Idle → Running → Done(report) | Failed(err) → Running …
Status is lost on restart (`internal/handlers/media.go:1132-1186`).

**Rendition** (`media_renditions`, `internal/database/media_renditions.go`).
States: Pending (no row, or a row at an old recipe), Ok(recipe), Failed(recipe).
Attempts are counted in memory, per slot.

| from → to | trigger | guard | writes |
|---|---|---|---|
| Pending → Ok | imaging reconciler pass (`internal/imaging/reconciler.go:85`, every 1 min, batch 8) | `GET_LOCK('cms_image_reconciler', 0)` (`:118-136`) | write variant files (`:287-293`), then upsert the row (`:200`), then remove the previous files (`:204`) |
| Pending → Failed | same | unprocessable source, missing original, or > 100 MiB: at once; transient error: after 3 attempts | `SaveRenditionFailure` keeps the prior variants (`media_renditions.go:115`) |
| Ok/Failed(old recipe) → Pending | recipe change on deploy | `recipe <> current` (`media_renditions.go:80`) | none |
| any → Gone | reconciler orphan sweep (media row gone) | ≤ 100 per pass | remove files, then DELETE the row (`:152-161`) |

Failed at the current recipe is terminal. A transient failure stops the rest
of that pass's batch (`:189-191`).

**Variant index.** Each slot reloads the whole rendition table every minute
(`internal/imaging/index.go:45-70`); responses read it under an RLock. It
holds no state beyond that copy.

Invariants to check: an Ok row's files exist (broken by a delete-then-crash in
the orphan sweep, which runs files first, so it is safe); every variant file has
a row (**broken** if the save after `writeFile` fails, and nothing reaps such
files).

---

## 5. Article embedding

States per live article: Missing (no row), Current (stored hash = hash(text)),
Stale (hash differs), ModelStale (`model <> current`), Unknown (`source_hash = ''`,
from the ETL, ignored), Orphan (article no longer live).

Embeddings reconciler (`internal/embeddings/reconciler.go`, every 5 min, batch
32, `GET_LOCK('cms_embedding_reconciler', 0)` at `:83-107`): delete orphans every
pass (`:118`); embed Missing first (`:127`); embed Stale only when nothing is
Missing (`:131-136`). One sidecar call per batch, so one error fails the batch.
Saves are per row with no tx.

Liveness property to check: every Stale article eventually becomes Current.
It **fails** (findings S1). The Stale candidate set is the top 32 by
`mod_date` among rows with `mod_date >= updated_at`, the hash test happens
after the LIMIT, and a save that changes no text keeps a row in that window
forever.

---

## 6. Scheduler tick (articles and polls)

`RunScheduler` (`internal/database/scheduling.go:155`) ticks at start and then
every minute, on both slots, with no advisory lock.

- Articles: SELECT due ids, then UPDATE … WHERE id IN (ids) AND predicate (`:58-91`). Safe under two slots: each row is taken by exactly one UPDATE. Both slots report the ids, so purges can repeat.
- Polls: Active → Closed in one tx with `SELECT … FOR UPDATE` (`:103-145`).

TLA+ target: two slots × (read ids, update) interleavings. Check
`published exactly once` and `onPublished(ids) ⊇ actually published`.

---

## 7. CDN purge queue (per slot, in memory)

`internal/cdnpurge/cdnpurge.go`. States: Idle → Queued(set of URLs, ≤ 2000,
dedup) → Flushing(batch of 30) → Idle, Requeued (429/5xx/transport) or Dropped
(other 4xx, queue full).

| transition | rule |
|---|---|
| Enqueue | dedup (`:173`); a full queue drops and counts the drop (`:63`, `:186`); the first item wakes the loop (`:189`) |
| Flush | 5 s after the wake (`:54`); one retry after 2 s (`:311-317`); retryable → requeue (`:330-332`) |
| Shutdown | flush what is queued, no requeue (`:282-286`) |
| Warm | after a flush, re-request ≤ 100 pages, 4 at a time (`internal/cdnpurge/warm.go:38-93`) |
| Emergency purge | `POST /v1/settings/cache/purge`: mutex, 1 min cooldown, `lastEmergencyPurge` set only on success (`internal/handlers/cdn_purge.go:95-137`) |

Property: every enqueued URL is eventually purged, dropped (counted) or lost at
shutdown. Purges are idempotent, so duplicates across slots are harmless.

**Homepage response cache** (`internal/handlers/homepage_cache.go`): Empty →
Loading (one shared load per slot) → Fresh (15 s) → Stale (served for up to
5 min if a reload fails) → Empty. Invalidation bumps a generation, and a load
that started under an older generation is not stored (`:181-196`). The cache is
per slot.

---

## 8. Session and user

**Session** (`cms_sessions`). States: Valid (now < `expires_at`), Expired, Gone.
Validity has no sliding window.

| from → to | trigger | guards | writes |
|---|---|---|---|
| ∅ → Valid | `GET /v1/auth/callback` (`internal/handlers/auth.go:68-142`) | `pkce` cookie present (5 min, unsigned); `state` equals the cookie half (`:81-85`); code non-empty; ID token verifies. **No nonce.** | `FindOrCreateUser` (may insert a user), INSERT session; no tx across the two |
| Expired → Valid | any request carrying the cookie, **including public OptionalAuth GETs** (`internal/middleware/auth.go:89-104`) | refresh token present and IdP refresh OK | UPDATE tokens and expiry (error ignored, `:99`); Set-Cookie |
| Expired → Gone | same, when refresh fails or there is no refresh token (`:106-109`) | | DELETE session |
| Valid → Gone | `POST /v1/auth/logout` (`internal/handlers/auth.go:150-157`) | cookie present | DELETE session |

Nothing sweeps expired sessions; a session whose browser never returns stays
forever (findings Q9). Cookies are `HttpOnly; SameSite=Lax` and not `Secure` in
Go (`internal/handlers/auth.go:16-25`), so Nginx or Cloudflare must add it.

Race for the spec: two requests on one Expired session both refresh. If the IdP
rotates refresh tokens, the second refresh fails and DELETEs the session the
first one just renewed. Model it as two processes sharing a session row and an
IdP that invalidates the old refresh token on use.

**User** (`cms_users`). States: ∅, Editor, Admin. There is no disabled state and
no delete route.

| from → to | trigger | guards | writes |
|---|---|---|---|
| ∅ → Admin or Editor | first callback or bearer request for a new `sub` (`internal/database/users.go:206-273`) | tx with `SELECT COUNT(*) … FOR UPDATE`: an empty table makes the user Admin, otherwise Editor. Concurrent first logins of the same `sub` collide on `uq_cms_users_sub` → `user_error`. | INSERT user; may link `author_id` by email |
| Editor ↔ Admin | `PATCH /v1/users/{id}` (`internal/handlers/users.go:63-99`) | admin. **No last-admin or self-demotion guard**; a same-role PATCH still writes. | UPDATE role; takes effect on the next request (the role is read per request) |
| any → any | every bearer-token request | | UPDATE `last_login_at` (`internal/middleware/auth.go:136`) |

Invariant to check: at least one Admin exists. It **fails** (an admin can demote themselves).

---

## 9. Newsletter issue and deliveries

**Issue** (`newsletters.status`, `internal/models/newsletter.go:9-12`): Draft,
Scheduled, Sending, Sent. Sending and Sent are locked against edits
(`internal/database/newsletters.go:81-82`).

| from → to | trigger | guards | writes | tx |
|---|---|---|---|---|
| ∅ → Draft | `POST /v1/newsletters` | editor or admin | INSERT | single |
| Draft/Scheduled → same | `PUT /v1/newsletters/{id}` (`newsletters.go:163-205`) | not locked | UPDATE content | yes, FOR UPDATE |
| Draft/Scheduled → Scheduled | `POST …/schedule` | not locked; `send_at` in the future | UPDATE status, `scheduled_for` | yes |
| Scheduled → Draft | `DELETE …/schedule` (`:226-233`) | none on status (draft → draft also writes) | UPDATE | yes |
| Draft/Scheduled → ∅ | `DELETE /v1/newsletters/{id}` | not locked | DELETE, cascades deliveries | yes |
| Scheduled → Sending | worker `StartDueNewsletter` (`internal/database/newsletter_send.go:52-117`) | FOR UPDATE; due and at most 12 h late | INSERT IGNORE one pending delivery per confirmed subscriber; UPDATE status | yes |
| Sending → Sent | worker, when nothing is pending or sending (`:304-321`) | lease held | UPDATE status, `sent_at`, `recipient_count` | yes |
| (any) → test copy | `POST …/test` (`internal/handlers/newsletters.go:327-389`) | **no status check, no lease, no cap check**; counts toward the daily cap | test delivery row, mail | no |

**Send lease** (on the issue row: `send_lease_owner`, `send_lease_until`).
Only the slot that `SlotGate.Active` says Nginx is serving sends
(`internal/newsletter/slot.go:32-49`, marker file; any error means stand by).
Acquire needs an expired lease or the same owner (`newsletter_send.go:145-174`),
and every claim re-checks the lease under FOR UPDATE (`:186-195`, `:244`).

**Delivery** (per subscriber per issue). States: Pending, Sending, Sent, Failed(attempts).

| from → to | rule |
|---|---|
| Pending → Sending | `ClaimNewsletterDelivery`, same tx as the lease check, **before** SMTP (`:238-299`) |
| Sending → Sent | `FinishNewsletterDelivery` after SMTP accepts (`:350`). No lease check here. |
| Sending → Pending | transient failure, attempts < 3 (`:353-355`) |
| Sending → Failed | attempts exhausted, or **on the next lease acquisition after a crash**: every row still Sending is marked failed "interrupted mid-send" and never resent (`:166-168`) |

Properties to check:

- **At most once per (issue, subscriber).** This is the headline TLA+ target: two slots, a lease with expiry, a crash between SMTP accept and Finish, and a slow former holder whose Finish lands after takeover. The design gives at-most-once (a crash after SMTP accepts ends as Failed and is never re-sent).
- Daily cap of 1500 over a rolling 24 h, across all issues and test sends (`:283-285`). Rate 2/s (`internal/newsletter/worker.go:23-32`).

**Subscriber** (`newsletter_subscribers.status`): Confirmed, Unsubscribed,
Bounced, plus ∅ (erased). Bounced is only ever written by the legacy import;
no bounce processing exists.

| from → to | trigger | guard | tx |
|---|---|---|---|
| ∅ → Confirmed | `POST /v1/newsletter-subscribers/subscribe` (single opt-in; 5/min per IP; honeypot) | `INSERT … ON DUPLICATE KEY UPDATE id=id` (a no-op write for existing rows), then lists | yes, retried on deadlock |
| Confirmed → Unsubscribed | `POST /v1/newsletter/unsubscribe` (`internal/database/newsletter_unsubscribe.go:121-164`) | row lock; must be Confirmed | yes |
| Unsubscribed → Confirmed | `POST /v1/newsletter/resubscribe` | must be Unsubscribed (Bounced stays Bounced) | yes |
| any → ∅ | `DELETE /v1/newsletter-subscribers/{id}` (admin) | deliveries keep their rows with `subscriber_id` set NULL | yes |

Tracking: `GET /v1/newsletter/o/{token}` increments `open_count` on every load,
and the issue total only on the first open. `GET /v1/newsletter/c/{token}/{link}`
locks delivery, link and issue rows and also counts as an open
(`internal/database/newsletter_tracking.go:116-206`). Both are public GETs that write.

---

## 10. Classified

`classifieds.status`: Pending, Approved, Rejected. "Expired" is derived from
`end_date < CURDATE()` and never stored (`internal/database/classifieds.go:14-18`, `:82`).

| from → to | trigger | guard | writes |
|---|---|---|---|
| ∅ → Pending | `POST /v1/classifieds` (public, 5/min per IP) | field validation | INSERT (with submitter IP); goroutine posts to Slack with a detached 10 s context (`internal/handlers/classifieds.go:121-141`) |
| any → Approved/Rejected | `PATCH /v1/classifieds/{id}` (any editor) | **none on the current status** | UPDATE status, `decided_*`, `decided_via='cms'` |
| Pending → Approved/Rejected | Slack button `POST /v1/integrations/slack/classifieds` | HMAC within 5 min (`internal/handlers/slack.go:202-231`); status = Pending, read then written with no lock (`:140-153`) | UPDATE, `decided_via='slack'`; activity |
| any → ∅ | `DELETE /v1/classifieds/{id}` (admin) | | hard DELETE |

Race for the spec: a CMS decision and a Slack click, or two Slack clicks,
interleaving on one Pending row. The last writer wins.

---

## 11. Poll

Stored `cms_polls.status`: Draft, Active, Closed. Derived (`internal/database/polls.go:390-408`):
Draft, Scheduled (Active, starts later), Live, Ended (Active, `ends_at` passed),
Superseded (Active but not newest), Closed. The live poll is the newest Active
poll whose window contains now (`LivePollID`, `:355-375`).

| from → to | trigger | guard | tx |
|---|---|---|---|
| ∅ → Draft/Active | `POST /v1/polls` | validation; activating a poll that starts now closes the other running polls (`:433-436`, `:583-590`) | yes |
| any → any | `PATCH /v1/polls/{id}` | the same close-others rule; when the poll becomes live, the legacy `cms_settings.poll_title` is synced | yes |
| Active → Closed | scheduler (`internal/database/scheduling.go:103-145`) | FOR UPDATE | yes |
| any → ∅ | `DELETE /v1/polls/{id}` | **no live check**; options cascade | no |
| vote | `POST /v1/poll` (5/min per IP) | Live window, option exists; conditional `UPDATE vote_count = vote_count + 1` (`:682-691`) | single statement |

There is no per-voter dedupe beyond the IP rate limit. `cms_settings.poll_title`
and `cms_poll_counts` are legacy: they are read only by `MigrateLegacyPoll`,
which runs at boot when `cms_polls` is empty (`:155-197`).

Invariant to check: at most one poll is Live. Two concurrent activations can
overlap; confirm whether the close-others step serialises them.

---

## 12. Quiz

`cms_quizzes.status`: Draft, Published; `edit_version` is an optimistic lock.

| from → to | trigger | guard | tx |
|---|---|---|---|
| ∅ → Draft/Published | `POST /v1/quizzes` | signed in | no |
| Draft ↔ Published, edits | `PATCH /v1/quizzes/{id}` (`internal/database/quizzes.go:182-223`) | `edit_version` match (409 if stale); a published slug is frozen; a structural change needs an explicit counts reset (DELETE `cms_quiz_answer_counts`) | yes, FOR UPDATE |
| any → ∅ | `DELETE /v1/quizzes/{id}` | `edit_version` match; counts cascade | no |
| answer | `POST /v1/quiz/{id}/answers` (60/min per IP) | Published; `definition_version` matches; indexes in range | yes, FOR UPDATE on the quiz row: every answer serialises on it |

Cross-entity guard: an article cannot go live while it embeds an unpublished
quiz, except through the scheduler (section 1, findings S9).

---

## 13. Wordangle day

A `wordangle_words` row has `puzzle_date` (Queued, or Live when it is today)
or `retired_on` (Seen). `word` and `puzzle_date` are both unique.

| from → to | trigger | guard | writes |
|---|---|---|---|
| ∅ → Live(today) | **public** `GET /v1/wordangle/days/{today}` when today has no row (`internal/handlers/wordangle.go:70-79`) | none; INSERT IGNORE makes the race benign | generation pass: loads the whole table and the word list, then INSERT |
| ∅ → Queued | `POST /v1/wordangle/generate` (signed in) | fills empty days in the window | INSERT IGNORE per day |
| Queued → Queued' | `PUT /v1/wordangle/days/{date}` (future) | not before today; ≤ max days ahead; valid word | tx: DELETE the old row, INSERT the new one |
| Live → Seen + Live' | `PUT /v1/wordangle/days/{today}` | as above | tx: UPDATE the old row to `retired_on`, `puzzle_date = NULL`; INSERT |

---

## Priorities for phase 3

1. Newsletter send: lease, slots, crash between SMTP and Finish (section 9). This is the costliest one to get wrong.
2. Article lifecycle with taxonomy counts and the scheduler on two slots (sections 1 and 6). TLC should reproduce findings S2.
3. Session refresh race (section 8).
4. Embedding reconciler liveness (section 5), findings S1.
5. Live-poll uniqueness (section 11) and classified moderation races (section 10).
