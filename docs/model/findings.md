# Findings

Found by reading `server/` while building the model. Checked against `main` and
the open PRs on 2026-12-22. IDs are the original ones, so PRs that cite them
still make sense. The first version, with every low-value item, is in commit
`fbd2ed7`.

## Open: no fix, test or check yet

| # | problem | what would close it |
|---|---|---|
| S8 | **Two articles can end up with one slug.** A rename checks that the slug is free and then writes it. The lock is per article and per slot, and the slug index is deliberately not unique. | Take create's slug lock on rename too, with a test of two concurrent renames. |
| S7 | **Editing can change an archived article.** PUT and PATCH fall back to an archived row when no live one has the slug, and the UPDATE does not check. Restoring then publishes the edit. | Use `articleWhereArchived(false)` in both, with a test. |
| S11 | **Two requests renewing one expired session can sign the user out**, if the identity provider accepts each refresh token once. The second refresh fails and deletes the session the first just renewed. #298 fixes timeouts, not this. | Delete only if the row still holds the refresh token that failed. Test with a fake provider that rotates tokens. |
| S3 | **With no OIDC issuer configured, 36 editorial routes need no login**, and the startup log says those routes are not registered. Production sets it, so this is a trap for other setups. | Refuse to start, or do not register them. `contract.txt` lists the login each route should have. |
| S12 | **The last admin can be demoted**, by themselves included. | Refuse it in `PatchUser`. |
| S10 | **Deleting media can break an article saved at the same moment.** The in-use check and the delete are separate steps. | Rare. Check again after deleting the row, before removing the file. |
| S13 | **Newsletter test sends skip the daily cap but count toward it**, so tests can hold up a real issue. | Decide whether tests should stop at the cap. |
| S14 | **The session cookie is not marked `Secure` in Go**, and the login has no nonce. PKCE and `state` are checked. | Set `Secure` when the site runs on HTTPS. |
| S15 | **A Slack click and a CMS decision on one classified can overwrite each other.** | Nothing while Slack moderation is off. |
| D-5, D-9 | **`cms_activity` and expired `cms_sessions` are never trimmed.** Both are small. | A periodic delete, when convenient. |

## Fixed by a PR that has not merged

| PR | findings | how it stays fixed |
|---|---|---|
| #284 | S1: edits could be hidden from the embedding reconciler | tests (need a database) |
| #285 | S2: two definitions of a section's article count | tests (need a database) |
| #287 | S4, S5, N2: author links leaked a transaction, raced on ids, and ran a query per author | tests (need a database) |
| #288, on top of #287 | S6, S9: article edits were not one transaction; the scheduler ignored the quiz rule | tests (need a database); `contract.txt` for the transaction |
| #290 | D-1 to D-4: unused functions and SQL files | `contract.txt` for unused functions |

Two notes for those PRs:

- #288 leaves `database.ReplaceArticleAuthors` and `handlers.quizShortcodeID`
  used only by tests.
- `ResetSettingsCache` and `InvalidatePopularTags` stay in the contract's
  unused list after #290. Tests in other packages call them, so they cannot
  move into a `_test.go` file.

## Covered better elsewhere

The purge queue is no longer described here. #289 changed it, #293, #294 and
#301 test its timing and its rules directly, and #299 tests which edits purge.
