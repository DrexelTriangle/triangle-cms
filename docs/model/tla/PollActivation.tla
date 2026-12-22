--------------------------- MODULE PollActivation ---------------------------
(* Two editors each create a poll that goes live now.                        *)
(* Code: database/polls.go (CreatePoll, closeRunningPollsTx).                *)
(* ASSUMPTION: the lock rules below are a hand-written summary of InnoDB, not*)
(* something taken from this repo. GapLocks = TRUE is REPEATABLE READ, which *)
(* CreatePoll gets by passing nil options; FALSE is READ COMMITTED.          *)
(* Not modelled: UpdatePoll, polls queued behind a start date, and           *)
(* ReconcileDuePolls, which closes an extra live poll within a minute.       *)
EXTENDS Naturals, FiniteSets

CONSTANTS Txs, GapLocks
VARIABLES status, pc, closing
vars == <<status, pc, closing>>
Polls == Txs \cup {"old"}

Init ==
  /\ status \in {[p \in Polls |-> IF p = "old" THEN x ELSE "none"] : x \in {"active", "closed"}}
  /\ pc = [t \in Txs |-> "close"] /\ closing = [t \in Txs |-> {}]

Active == {p \in Polls : status[p] = "active"}

Close(t) ==   \* UPDATE ... WHERE status = 'active': row locks, plus gaps under RR
  /\ pc[t] = "close"
  /\ \A u \in Txs \ {t} : closing[u] \cap Active = {} /\ pc[u] # "commit"
  /\ closing' = [closing EXCEPT ![t] = Active]
  /\ pc' = [pc EXCEPT ![t] = "insert"]
  /\ UNCHANGED status

Blocked(t) == GapLocks /\ \E u \in Txs \ {t} : pc[u] \in {"insert", "commit"}

Insert(t) ==
  /\ pc[t] = "insert" /\ ~Blocked(t)
  /\ pc' = [pc EXCEPT ![t] = "commit"]
  /\ UNCHANGED <<status, closing>>

Deadlock(t) ==   \* each waits on the other's gap lock: InnoDB rolls one back
  /\ pc[t] = "insert" /\ Blocked(t)
  /\ pc' = [pc EXCEPT ![t] = "aborted"] /\ closing' = [closing EXCEPT ![t] = {}]
  /\ UNCHANGED status

Commit(t) ==
  /\ pc[t] = "commit"
  /\ status' = [p \in Polls |-> IF p = t THEN "active"
                                ELSE IF p \in closing[t] THEN "closed" ELSE status[p]]
  /\ pc' = [pc EXCEPT ![t] = "done"] /\ closing' = [closing EXCEPT ![t] = {}]

Next == \E t \in Txs : Close(t) \/ Insert(t) \/ Deadlock(t) \/ Commit(t)
Spec == Init /\ [][Next]_vars

AtMostOneActive == Cardinality(Active) <= 1
=============================================================================
