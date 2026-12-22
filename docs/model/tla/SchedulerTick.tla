---------------------------- MODULE SchedulerTick ----------------------------
(* The article half of RunScheduler on two slots, with no advisory lock.     *)
(* Code: database/scheduling.go (PublishDueArticles, RunScheduler),          *)
(*       handlers/cdn_purge.go (PurgePublishedArticles).                     *)
(* One article embeds a quiz. It must not go live while that is unpublished. *)
EXTENDS Naturals

CONSTANTS
  Slots,
  GatedSlots,       \* slots whose release has the quiz gate (#288)
  QuizCanUnpublish, \* TRUE: an admin may unpublish the quiz mid-tick
  MaxCrashes

VARIABLES st, quiz, pc, publishes, badLive, purged, crashes
vars == <<st, quiz, pc, publishes, badLive, purged, crashes>>

Init ==
  /\ st = "due" /\ quiz \in {"draft", "published"}
  /\ pc = [s \in Slots |-> "idle"]
  /\ publishes = 0 /\ badLive = FALSE /\ purged = FALSE /\ crashes = 0

Read(s) ==   \* SELECT the due ids, then the quiz gate if this release has it
  /\ pc[s] = "idle" /\ st = "due"
  /\ s \in GatedSlots => quiz = "published"
  /\ pc' = [pc EXCEPT ![s] = "update"]
  /\ UNCHANGED <<st, quiz, publishes, badLive, purged, crashes>>

Update(s) ==   \* UPDATE ... WHERE id IN (ids) AND still due
  /\ pc[s] = "update"
  /\ IF st = "due"
     THEN /\ st' = "live" /\ publishes' = publishes + 1
          /\ badLive' = (badLive \/ quiz = "draft")
     ELSE UNCHANGED <<st, publishes, badLive>>
  /\ pc' = [pc EXCEPT ![s] = "purge"]
  /\ UNCHANGED <<quiz, purged, crashes>>

Purge(s) ==   \* onPublished gets every id read, even one the other slot took
  /\ pc[s] = "purge"
  /\ purged' = (purged \/ st = "live")
  /\ pc' = [pc EXCEPT ![s] = "idle"]
  /\ UNCHANGED <<st, quiz, publishes, badLive, crashes>>

\* Only a crash before the purge is queued. The queue is in memory too, and
\* since #289 it waits while the public site is down; that part is not modelled.
Crash(s) ==
  /\ crashes < MaxCrashes /\ pc[s] # "idle"
  /\ crashes' = crashes + 1 /\ pc' = [pc EXCEPT ![s] = "idle"]
  /\ UNCHANGED <<st, quiz, publishes, badLive, purged>>

Unschedule ==   \* an editor pulls it back to draft
  /\ st = "due" /\ st' = "draft"
  /\ UNCHANGED <<quiz, pc, publishes, badLive, purged, crashes>>

QuizEdit ==
  /\ \/ quiz = "draft" /\ quiz' = "published"
     \/ QuizCanUnpublish /\ quiz = "published" /\ quiz' = "draft"
  /\ UNCHANGED <<st, pc, publishes, badLive, purged, crashes>>

Step(s) == Read(s) \/ Update(s) \/ Purge(s)
Next == (\E s \in Slots : Step(s) \/ Crash(s)) \/ Unschedule \/ QuizEdit
Spec == Init /\ [][Next]_vars /\ \A s \in Slots : WF_vars(Step(s))

PublishedOnce == publishes <= 1
QuizGateHolds == ~badLive
\* purged means the purge was queued, not that Cloudflare got it.
PurgeFollows  == (st = "live") ~> purged
=============================================================================
