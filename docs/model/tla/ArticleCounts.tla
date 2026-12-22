---------------------------- MODULE ArticleCounts ----------------------------
(* site_taxonomy.article_count against the articles it should count.         *)
(* "campus" is a subsection of "news", so news counts campus articles too.   *)
(* Code: handlers.go (PostArticles, PatchArticle, DeleteArticle, restore),   *)
(*       database/scheduling.go, database/taxonomy.go.                       *)
(* Mode:                                                                     *)
(*   "today"     +1/-1 on the exact category, drafts included (main)         *)
(*   "unlocked"  recount after the write, no lock (first commit of #285)     *)
(*   "locked"    recount under FOR UPDATE, after the write commits (#285)    *)
(*   "inTx"      the same recount inside the write's tx. No branch does this *)
(*               yet: it needs #285 and #288 combined, and #288 leaves       *)
(*               archive, restore and the scheduler outside a transaction.   *)
EXTENDS Integers, FiniteSets

CONSTANTS Articles, Writers, Mode

Sections  == {"news", "campus"}
Counts(s) == IF s = "news" THEN {"news", "campus"} ELSE {"campus"}
None      == [st |-> "none", arch |-> FALSE, cat |-> "news"]

VARIABLES
  art,                 \* committed article rows
  count,               \* site_taxonomy.article_count
  pc, todo, seen,      \* per writer: sections to recount, counts read
  buf                  \* per writer: uncommitted row, "inTx" only

vars == <<art, count, pc, todo, seen, buf>>
NoBuf == [a |-> "none", new |-> None]
Zero  == [s \in Sections |-> 0]

IsLive(r) == r.st = "live" /\ ~r.arch
CountIn(A, s) == Cardinality({a \in Articles : IsLive(A[a]) /\ A[a].cat \in Counts(s)})

\* Every edit an article row can go through, as (old, new) with its +1/-1s.
Edits(r) ==
  IF r.st = "none"
  THEN {[st |-> x, arch |-> FALSE, cat |-> c] : x \in {"draft", "sched", "live"}, c \in Sections}
  ELSE IF r.arch THEN {[r EXCEPT !.arch = FALSE]}
  ELSE {[r EXCEPT !.st = x] : x \in {"draft", "sched", "live"}}   \* PATCH, or the scheduler
       \cup {[r EXCEPT !.cat = c] : c \in Sections}
       \cup {[r EXCEPT !.arch = TRUE]}

Bit(b) == IF b THEN 1 ELSE 0
Delta(o, n, s) ==
  CASE o.st = "none"      -> Bit(n.cat = s)
    [] n.arch /\ ~o.arch  -> -Bit(o.cat = s)
    [] o.arch /\ ~n.arch  -> Bit(n.cat = s)
    [] OTHER              -> Bit(n.cat = s) - Bit(o.cat = s)

Affected(o, n) == {s \in Sections : o.cat \in Counts(s) \/ n.cat \in Counts(s)}

Init ==
  /\ art = [a \in Articles |-> None] /\ count = Zero
  /\ pc = [w \in Writers |-> "idle"] /\ todo = [w \in Writers |-> {}]
  /\ seen = [w \in Writers |-> Zero] /\ buf = [w \in Writers |-> NoBuf]

Write(w) ==
  /\ pc[w] = "idle"
  /\ \E a \in Articles : \E n \in Edits(art[a]) :
       /\ n # art[a]
       /\ \A v \in Writers : buf[v].a # a            \* the row lock
       /\ IF Mode = "today"
          THEN /\ art' = [art EXCEPT ![a] = n]
               /\ count' = [s \in Sections |-> count[s] + Delta(art[a], n, s)]
               /\ UNCHANGED <<pc, todo, buf>>
          ELSE /\ todo' = [todo EXCEPT ![w] = Affected(art[a], n)]
               /\ pc' = [pc EXCEPT ![w] = IF Mode = "unlocked" THEN "count" ELSE "lock"]
               /\ IF Mode = "inTx"
                  THEN buf' = [buf EXCEPT ![w] = [a |-> a, new |-> n]] /\ UNCHANGED art
                  ELSE art' = [art EXCEPT ![a] = n] /\ UNCHANGED buf
               /\ UNCHANGED count
  /\ UNCHANGED seen

\* SELECT ... FOR UPDATE on the affected rows, in slug order (so no deadlock).
Lock(w) ==
  /\ pc[w] = "lock"
  /\ \A v \in Writers \ {w} : pc[v] \in {"count", "store"} => todo[v] \cap todo[w] = {}
  /\ pc' = [pc EXCEPT ![w] = "count"]
  /\ UNCHANGED <<art, count, todo, seen, buf>>

\* READ COMMITTED: committed rows plus the writer's own.
Count(w) ==
  /\ pc[w] = "count"
  /\ LET mine == [a \in Articles |-> IF buf[w].a = a THEN buf[w].new ELSE art[a]]
     IN seen' = [seen EXCEPT ![w] = [s \in Sections |-> CountIn(mine, s)]]
  /\ pc' = [pc EXCEPT ![w] = "store"]
  /\ UNCHANGED <<art, count, todo, buf>>

Store(w) ==   \* and commit
  /\ pc[w] = "store"
  /\ count' = [s \in Sections |-> IF s \in todo[w] THEN seen[w][s] ELSE count[s]]
  /\ art' = [a \in Articles |-> IF buf[w].a = a THEN buf[w].new ELSE art[a]]
  /\ pc' = [pc EXCEPT ![w] = "idle"] /\ todo' = [todo EXCEPT ![w] = {}]
  /\ seen' = [seen EXCEPT ![w] = Zero] /\ buf' = [buf EXCEPT ![w] = NoBuf]

Next == \E w \in Writers : Write(w) \/ Lock(w) \/ Count(w) \/ Store(w)
Spec == Init /\ [][Next]_vars

Right == \A s \in Sections : count[s] = CountIn(art, s)
\* The count is right whenever no save is in progress.
RightWhenQuiet == (\A w \in Writers : pc[w] = "idle") => Right
\* The count is right in every committed state, so a crash cannot skew it.
AlwaysRight == Right
=============================================================================
