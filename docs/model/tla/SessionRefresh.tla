--------------------------- MODULE SessionRefresh ---------------------------
(* Parallel requests carrying one expired session cookie.                    *)
(* Code: middleware/auth.go (resolveUser), database/sessions.go.             *)
(* The identity provider never revokes anything here, so any deleted session *)
(* is a user logged out for no reason.                                       *)
EXTENDS Naturals

CONSTANTS
  Reqs,
  Rotates,   \* TRUE: the provider invalidates a refresh token once used
  Mode       \* "today"; "compareDelete": DELETE only if the row still has the
             \* token that failed; "lock": one refresh at a time per session,
             \* re-reading the row once the lock is held

VARIABLES present, valid, rowTok, idpTok, pc, tok, lock
vars == <<present, valid, rowTok, idpTok, pc, tok, lock>>

Init ==
  /\ present = TRUE /\ valid = FALSE /\ rowTok = 1 /\ idpTok = 1
  /\ pc = [r \in Reqs |-> "read"] /\ tok = [r \in Reqs |-> 0] /\ lock = "free"

Goto(r, l) == pc' = [pc EXCEPT ![r] = l]

Read(r) ==
  /\ pc[r] = "read"
  /\ Mode = "lock" => lock = "free"
  /\ tok' = [tok EXCEPT ![r] = rowTok]
  /\ IF ~present THEN Goto(r, "rejected") /\ UNCHANGED lock
     ELSE IF valid THEN Goto(r, "ok") /\ UNCHANGED lock
     ELSE Goto(r, "refresh") /\ lock' = IF Mode = "lock" THEN r ELSE lock
  /\ UNCHANGED <<present, valid, rowTok, idpTok>>

Refresh(r) ==   \* the HTTP call to the provider
  /\ pc[r] = "refresh"
  /\ IF tok[r] = idpTok
     THEN /\ idpTok' = IF Rotates THEN idpTok + 1 ELSE idpTok
          /\ tok' = [tok EXCEPT ![r] = idpTok']
          /\ Goto(r, "update")
     ELSE Goto(r, "delete") /\ UNCHANGED <<idpTok, tok>>
  /\ UNCHANGED <<present, valid, rowTok, lock>>

Update(r) ==   \* touches no row, silently, if the session is gone
  /\ pc[r] = "update"
  /\ IF present THEN valid' = TRUE /\ rowTok' = tok[r] ELSE UNCHANGED <<valid, rowTok>>
  /\ Goto(r, "ok") /\ lock' = "free"
  /\ UNCHANGED <<present, idpTok, tok>>

Delete(r) ==
  /\ pc[r] = "delete"
  /\ present' = IF Mode = "compareDelete" /\ rowTok # tok[r] THEN present ELSE FALSE
  /\ Goto(r, "rejected") /\ lock' = "free"
  /\ UNCHANGED <<valid, rowTok, idpTok, tok>>

Next == \E r \in Reqs : Read(r) \/ Refresh(r) \/ Update(r) \/ Delete(r)
Spec == Init /\ [][Next]_vars

NoSpuriousLogout == present
NobodyRejected   == \A r \in Reqs : pc[r] # "rejected"
=============================================================================
