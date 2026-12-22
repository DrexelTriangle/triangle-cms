# State machines: articles, media, sessions

The three areas phase 3 was scoped to, checked against `main` on 2026-12-22.
Functions are named without line numbers. PRs that are still open are marked.

What every one of them has to allow for:

- **Two slots.** Blue and green both serve requests and both run the scheduler
  and the reconcilers. In-memory locks and caches belong to one slot.
- **MaxScale.** Writes go to the primary, reads may land on a replica, and row
  counts after a write are not reliable.
- **`GET_LOCK(name, 0)`** is a try-lock: the slot that loses skips its pass.

## Article

There is no status column. The state comes from four dates.

| state | `pub_date` | `scheduled_pub_date` | `archived_at` |
|---|---|---|---|
| Draft | NULL | NULL | NULL |
| Scheduled | NULL | set | NULL |
| Live | set, not in the future | NULL | NULL |
| Archived | as before | as before | set |

`last_pub_date` keeps the old date while an article is back in draft.

| transition | by | notes |
|---|---|---|
| create | `PostArticles` | holds `GET_LOCK` on the slug; refuses to go live with an unpublished quiz |
| edit, publish, unpublish, schedule | `PatchArticle`, `PutArticle` | in-memory lock per article, so per slot; same quiz rule. PATCH to draft parks the date; PUT drops it |
| Scheduled → Live | `PublishDueArticles`, every minute on both slots | one UPDATE that repeats the condition, so each article is published once. Skips the quiz rule until #288 |
| archive, restore | `DeleteArticle`, `RestoreArticle` | restoring a live article makes it public at once |

Before #288, each edit is several separate commits: the row, the authors, the
category index, the section counts. #288 makes them one transaction, and
`contract.txt` shows whether that stays true. #285 recounts sections instead of
adding and subtracting.

**Still open:** a rename can race to a slug that is already being taken (S8),
and an edit can land on an archived article (S7).

## Media

| transition | by | notes |
|---|---|---|
| upload, fetch | `POST /v1/media`, `/v1/media/fetch` | file first, then the row. File names contain a hash of the bytes, so a retry reuses the file; a failed insert leaves it on disk |
| delete | `DeleteMediaItem` | check that no article uses it, delete the row, delete the file: three steps, no lock (S10) |
| render sizes | imaging reconciler, every minute | `GET_LOCK` keeps it to one slot. Files first, then the row, then the old files are removed |
| render fails | same | after 3 attempts, or at once if the original is unusable. Final until the recipe changes |
| clean up | same | removes the files of deleted media, then the row, so a crash in between is retried |

**Still open:** S10.

## Session

| transition | by | notes |
|---|---|---|
| sign in | `AuthCallback` | checks `state` and PKCE |
| expired → renewed | `resolveUser`, on any request with the cookie, public pages included | asks the identity provider for new tokens, then updates the row |
| expired → deleted | same | when there is no refresh token or the provider refuses. After #298 a timeout keeps the session; a refused connection or a 5xx still ends it |
| sign out | `AuthLogout` | deletes the row |

Nothing removes expired sessions whose browser never comes back.

**Still open:** two requests can renew one session at the same time (S11).

## Would a TLA+ spec help?

Probably not for these three. After #285, #287 and #288 the article steps are
single statements or transactions, and #285 and #287 test them against a real
database with concurrent writers. What is left (S7, S8, S10, S11) is known, and
each needs a fix and a test that runs the two steps in the bad order. A spec
would describe the same race again without checking the Go code.
