------------------------ MODULE ClassifiedModeration ------------------------
(* A CMS decision and a Slack click on one pending classified.               *)
(* Code: handlers/slack.go (check, then SetClassifiedStatus),                *)
(*       database/classifieds.go (UPDATE with no status guard).              *)
CONSTANT Conditional   \* TRUE (proposed): Slack's UPDATE has WHERE status = 'pending'
VARIABLES status, via, slack
vars == <<status, via, slack>>

Init == status = "pending" /\ via = "none" /\ slack = "idle"

Cms == /\ status' \in {"approved", "rejected"} /\ via' = "cms" /\ UNCHANGED slack
SlackCheck ==
  /\ slack = "idle" /\ slack' = IF status = "pending" THEN "write" ELSE "done"
  /\ UNCHANGED <<status, via>>
SlackWrite ==
  /\ slack = "write" /\ slack' = "done"
  /\ IF Conditional /\ status # "pending" THEN UNCHANGED <<status, via>>
     ELSE status' \in {"approved", "rejected"} /\ via' = "slack"

Next == Cms \/ SlackCheck \/ SlackWrite
Spec == Init /\ [][Next]_vars

\* slack.go: a stale click "must not silently reverse a decision" from the CMS.
SlackNeverOverrulesCms == [][via = "cms" => via' # "slack"]_vars
=============================================================================
