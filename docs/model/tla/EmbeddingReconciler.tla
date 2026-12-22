------------------------- MODULE EmbeddingReconciler -------------------------
(* Keeping article_embeddings in step with the text. One reconciler runs at  *)
(* a time (GET_LOCK), racing editors' saves.                                 *)
(* Code: database/article_embeddings.go (StaleEmbeddingArticles,             *)
(*       SaveArticleEmbedding), embeddings/reconciler.go (pass).             *)
(* cand is the set of rows with mod_date >= updated_at, newest save first.   *)
EXTENDS Naturals, Sequences

CONSTANTS
  Articles, Window, MaxSaves,
  MarkChecked,   \* TRUE (#284): an unchanged row in the window is marked checked
  StampRead      \* TRUE (proposed): updated_at := when the text was READ.
                 \* FALSE (today and #284): when the vector was saved

VARIABLES
  text, emb,            \* text version now, and the version embedded
  cand, saves,
  pc, snap, resaved     \* the pass: text read, and rows saved since the read
vars == <<text, emb, cand, saves, pc, snap, resaved>>

Drop(q, S) == SelectSeq(q, LAMBDA a : a \notin S)
InWindow   == {cand[i] : i \in 1..(IF Len(cand) < Window THEN Len(cand) ELSE Window)}
NoSnap     == [a \in {} |-> 0]

Init ==
  /\ text = [a \in Articles |-> 0] /\ emb = [a \in Articles |-> 0]
  /\ cand = <<>> /\ saves = 0
  /\ pc = "idle" /\ snap = NoSnap /\ resaved = {}

Save(a) ==   \* every save bumps mod_date, even one that changes no text
  /\ saves < MaxSaves /\ saves' = saves + 1
  /\ \/ text' = [text EXCEPT ![a] = @ + 1]
     \/ UNCHANGED text
  /\ cand' = <<a>> \o Drop(cand, {a})
  /\ resaved' = resaved \cup {a}
  /\ UNCHANGED <<emb, pc, snap>>

Read ==
  /\ pc = "idle" /\ cand # <<>>
  /\ snap' = [a \in InWindow |-> text[a]]
  /\ resaved' = {}
  /\ pc' = "mark"
  /\ UNCHANGED <<text, emb, cand, saves>>

Changed == {a \in DOMAIN snap : snap[a] # emb[a]}

Mark ==   \* markEmbeddingChecked, guarded on the text being what was hashed
  /\ pc = "mark"
  /\ cand' = IF MarkChecked
             THEN Drop(cand, {a \in DOMAIN snap \ Changed : text[a] = snap[a]})
             ELSE cand
  /\ pc' = IF Changed = {} THEN "idle" ELSE "save"
  /\ UNCHANGED <<text, emb, saves, snap, resaved>>

SaveVectors ==   \* after the sidecar answers, which can take seconds
  /\ pc = "save"
  /\ emb' = [a \in Articles |-> IF a \in Changed THEN snap[a] ELSE emb[a]]
  /\ cand' = Drop(cand, IF StampRead THEN Changed \ resaved ELSE Changed)
  /\ pc' = "idle"
  /\ UNCHANGED <<text, saves, snap, resaved>>

Pass == Read \/ Mark \/ SaveVectors
Next == Pass \/ \E a \in Articles : Save(a)
Spec == Init /\ [][Next]_vars /\ WF_vars(Pass)

\* A row whose embedding is out of date is still in line to be fixed.
StaleIsCandidate == \A a \in Articles : emb[a] # text[a] => \E i \in 1..Len(cand) : cand[i] = a
\* Once editors stop, every embedding catches up and stays caught up.
CatchesUp == <>[](emb = text)
=============================================================================
