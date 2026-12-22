--------------------------- MODULE NewsletterSend ---------------------------
(* One newsletter issue, already in "sending", worked by two slots.          *)
(* Code: server/internal/newsletter/worker.go (Tick, deliver),               *)
(*       server/internal/database/newsletter_send.go (Acquire, Claim, Finish),*)
(*       server/internal/mailer/gmail.go (which errors are retried).         *)
(* Each action is one DB transaction, one send, or one marker-file read.     *)
(* Not modelled: daily cap, test sends, unsubscribes mid-issue.              *)
EXTENDS Naturals, FiniteSets

CONSTANTS
  Slots, Subs,
  MaxAttempts,     \* database.MaxDeliveryAttempts
  MaxCrashes, MaxSwitches,
  MaxStalls,       \* times a live holder may pause past its 2 min lease
  RetryAmbiguous,  \* TRUE: an error after which the mail may have gone out
                   \* is retried (gmail.go does this for a 5xx)
  GuardFinish      \* TRUE: Finish only moves a row that is still "sending",
                   \* except to record "sent". FALSE is today's code.

VARIABLES
  issue, owner, leaseLive,   \* newsletters row
  row, attempts,             \* newsletter_deliveries rows
  accepted,                  \* ghost: copies Gmail really took
  active,                    \* slot named by the marker file
  pc, cur, curAtt, result,   \* per worker
  crashes, switches, stalls

vars == <<issue, owner, leaseLive, row, attempts, accepted, active,
          pc, cur, curAtt, result, crashes, switches, stalls>>
db   == <<issue, owner, leaseLive, row, attempts>>
env  == <<active, crashes, switches, stalls>>
loc  == <<cur, curAtt, result>>

Goto(s, l) == pc' = [pc EXCEPT ![s] = l]

Init ==
  /\ issue = "sending" /\ owner = "none" /\ leaseLive = FALSE
  /\ row = [d \in Subs |-> "pending"]
  /\ attempts = [d \in Subs |-> 0]
  /\ accepted = [d \in Subs |-> 0]
  /\ active \in Slots
  /\ pc = [s \in Slots |-> "idle"]
  /\ cur = [s \in Slots |-> "none"]
  /\ curAtt = [s \in Slots |-> 0]
  /\ result = [s \in Slots |-> "none"]
  /\ crashes = 0 /\ switches = 0 /\ stalls = 0

\* maySend() at the top of Tick.
TickGate(s) ==
  /\ pc[s] = "idle" /\ active = s /\ issue = "sending"
  /\ Goto(s, "acquire")
  /\ UNCHANGED <<db, accepted, env, loc>>

\* AcquireNewsletterSend: anything still "sending" belonged to a dead holder.
Acquire(s) ==
  /\ pc[s] = "acquire"
  /\ IF issue = "sending" /\ (owner \in {"none", s} \/ ~leaseLive)
     THEN /\ row' = [d \in Subs |-> IF row[d] = "sending" THEN "failed" ELSE row[d]]
          /\ owner' = s /\ leaseLive' = TRUE
          /\ Goto(s, "loop")
     ELSE /\ Goto(s, "idle") /\ UNCHANGED <<row, owner, leaseLive>>
  /\ UNCHANGED <<issue, attempts, accepted, env, loc>>

\* maySend() before every copy.
LoopGate(s) ==
  /\ pc[s] = "loop"
  /\ Goto(s, IF active = s THEN "claim" ELSE "release")
  /\ UNCHANGED <<db, accepted, env, loc>>

\* ClaimNewsletterDelivery, including completeNewsletterSend.
Claim(s) ==
  /\ pc[s] = "claim"
  /\ IF ~(issue = "sending" /\ owner = s /\ leaseLive)
     THEN Goto(s, "release") /\ UNCHANGED <<db, loc>>
     ELSE IF \E d \in Subs : row[d] = "pending"
     THEN \E d \in Subs :
            /\ row[d] = "pending"
            /\ row' = [row EXCEPT ![d] = "sending"]
            /\ attempts' = [attempts EXCEPT ![d] = @ + 1]
            /\ cur' = [cur EXCEPT ![s] = d]
            /\ curAtt' = [curAtt EXCEPT ![s] = attempts[d] + 1]
            /\ Goto(s, "send")
            /\ UNCHANGED <<issue, owner, leaseLive, result>>
     ELSE /\ IF \E d \in Subs : row[d] = "sending"
             THEN UNCHANGED <<issue, owner, leaseLive>>
             ELSE issue' = "sent" /\ owner' = "none" /\ leaseLive' = FALSE
          /\ Goto(s, "release")
          /\ UNCHANGED <<row, attempts, loc>>
  /\ UNCHANGED <<accepted, env>>

\* Sender.Send. took = did Gmail take it, r = how deliver() classifies it.
Outcomes ==
  { [took |-> 1, r |-> "sent"],
    [took |-> 0, r |-> "deferred"],     \* refused connection, 401, 403, 429
    [took |-> 0, r |-> "rejected"],     \* 400 (failedPrecondition is deferred)
    [took |-> 1, r |-> "rejected"],     \* dropped after the request was written
    [took |-> 1, r |-> IF RetryAmbiguous THEN "deferred" ELSE "rejected"] }

Send(s) ==
  /\ pc[s] = "send"
  /\ \E o \in Outcomes :
       /\ accepted' = [accepted EXCEPT ![cur[s]] = @ + o.took]
       /\ result' = [result EXCEPT ![s] = o.r]
  /\ Goto(s, "finish")
  /\ UNCHANGED <<db, env, cur, curAtt>>

\* FinishNewsletterDelivery. The write itself may fail, leaving "sending".
Finish(s) ==
  /\ pc[s] = "finish"
  /\ LET d  == cur[s]
         to == CASE result[s] = "sent" -> "sent"
                 [] result[s] = "deferred" /\ curAtt[s] < MaxAttempts -> "pending"
                 [] OTHER -> "failed"
     IN \/ row' = IF GuardFinish /\ to # "sent" /\ row[d] # "sending"
                  THEN row ELSE [row EXCEPT ![d] = to]
        \/ UNCHANGED row
  /\ Goto(s, IF result[s] = "deferred" THEN "release" ELSE "loop")
  /\ cur' = [cur EXCEPT ![s] = "none"]
  /\ curAtt' = [curAtt EXCEPT ![s] = 0]
  /\ result' = [result EXCEPT ![s] = "none"]
  /\ UNCHANGED <<issue, owner, leaseLive, attempts, accepted, env>>

Release(s) ==
  /\ pc[s] = "release"
  /\ IF owner = s THEN owner' = "none" /\ leaseLive' = FALSE
                  ELSE UNCHANGED <<owner, leaseLive>>
  /\ Goto(s, "idle")
  /\ UNCHANGED <<issue, row, attempts, accepted, env, loc>>

\* A restarted process has a new owner name, so its old lease is nobody's.
Crash(s) ==
  /\ crashes < MaxCrashes /\ pc[s] # "idle"
  /\ crashes' = crashes + 1
  /\ owner' = IF owner = s THEN "dead" ELSE owner
  /\ Goto(s, "idle")
  /\ cur' = [cur EXCEPT ![s] = "none"]
  /\ curAtt' = [curAtt EXCEPT ![s] = 0]
  /\ result' = [result EXCEPT ![s] = "none"]
  /\ UNCHANGED <<issue, leaseLive, row, attempts, accepted, active, switches, stalls>>

\* The lease runs out: always for a dead holder, for a live one only if it
\* stalls (VM pause, DB outage): one send is capped well below the lease.
Expire ==
  /\ leaseLive
  /\ \/ owner = "dead" /\ UNCHANGED stalls
     \/ owner \in Slots /\ stalls < MaxStalls /\ stalls' = stalls + 1
  /\ leaseLive' = FALSE
  /\ UNCHANGED <<issue, owner, row, attempts, accepted, active, pc, loc, crashes, switches>>

\* deploy.sh / rollback.sh rewrites the marker.
Switch ==
  /\ switches < MaxSwitches
  /\ switches' = switches + 1
  /\ active' \in Slots \ {active}
  /\ UNCHANGED <<db, accepted, pc, loc, crashes, stalls>>

Step(s) == TickGate(s) \/ Acquire(s) \/ LoopGate(s) \/ Claim(s)
           \/ Send(s) \/ Finish(s) \/ Release(s)
DeadLeaseExpires == owner = "dead" /\ Expire

Next == (\E s \in Slots : Step(s) \/ Crash(s)) \/ Expire \/ Switch
Spec == Init /\ [][Next]_vars
        /\ \A s \in Slots : WF_vars(Step(s))
        /\ WF_vars(DeadLeaseExpires)

-----------------------------------------------------------------------------
TypeOK ==
  /\ issue \in {"sending", "sent"}
  /\ owner \in Slots \cup {"none", "dead"}
  /\ row \in [Subs -> {"pending", "sending", "sent", "failed"}]
  /\ \A d \in Subs : attempts[d] <= MaxAttempts

\* Nobody gets the same issue twice.
AtMostOnce == \A d \in Subs : accepted[d] <= 1
\* A row marked sent really went out.
SentIsTrue == \A d \in Subs : row[d] = "sent" => accepted[d] >= 1
\* A finished issue has no copy left waiting: no worker looks at it again.
NoStranded == issue = "sent" => \A d \in Subs : row[d] \notin {"pending", "sending"}
\* Every issue finishes.
Completes == <>(issue = "sent")
=============================================================================
