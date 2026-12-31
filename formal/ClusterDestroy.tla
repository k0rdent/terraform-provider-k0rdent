----------------------------- MODULE ClusterDestroy ----------------------------
EXTENDS Naturals, FiniteSets

CONSTANT Plant
ASSUME Plant \in {"none", "orphan", "double-delete", "convergence", "skip-uid-check",
                  "id-reuse-in-flight"}

Pools == {"cpu", "gpu"}
BusyStates == {"busy", "cancelling"}
Deletable == {"active", "failed"}

\* The row's cluster has UID 1, and the UID alone says whose cluster it is. The
\* model leaves the tags out. TestClusterTagLoss checks in Go that a cluster that
\* lost its create token is still deleted once, and
\* TestDestroySendsNothingToAnotherClusterUnderTheID that another UID gets nothing.

\* remote.fails counts teardowns that settled failed. The fake fails a cluster's
\* first teardown once when its name asks for it (fakeapi/main.go#clusterFailsTeardown).
\* asks.refused counts this run's refused DELETEs that didn't follow a wait for a
\* busy operation under on_destroy_busy = "wait", and waited marks the next DELETE
\* as one that does. A cancel counts as an ask. asks.lost counts the DELETEs whose
\* answer was lost (retry_delete_answers.go#deleteAnswers.unanswered). A refusal
\* gets another DELETE while both together stay under MaxAsks, and a cancel while
\* the refusals do (outage_wait.go#maxDeleteAsks, clusterDelete.ask and
\* clusterDelete.mayAskAgain): waiting out an operation doesn't count.
\* A lost answer gets another DELETE, behind a read that shows the same cluster
\* not deleting, while the lost ones stay under MaxAsks (delete_outage.go#outage.owes,
\* managedDelete). Later tries wait for an outage to end, which takes time the
\* model leaves out, so the run stops there (clusterDelete.confirmUnanswered).
VARIABLES phase, remote, tracked, recovery, late, policy, interrupted, asks, waited
vars == <<phase, remote, tracked, recovery, late, policy, interrupted, asks, waited>>

MaxAsks == 3
NoAsks == [refused |-> 0, lost |-> 0]

\* The provider's UID check (cluster_cancel.go#clusterDelete.observe, clusterAnother).
\* Plant "skip-uid-check" removes it.
HeldUID == IF tracked THEN 1 ELSE 0
Another == remote.uid # HeldUID /\ Plant # "skip-uid-check"

Init ==
    /\ phase = "preread"
    /\ remote \in {[state |-> "active", uid |-> 1, pools |-> Pools, admissions |-> 0, fails |-> 0],
                   [state |-> "busy", uid |-> 1, pools |-> Pools, admissions |-> 0, fails |-> 0],
                   [state |-> "active", uid |-> 2, pools |-> Pools, admissions |-> 0, fails |-> 0]}
    /\ tracked = TRUE
    /\ recovery = FALSE
    /\ late = FALSE
    /\ policy \in {"wait", "cancel"}
    /\ interrupted = FALSE
    /\ asks = NoAsks /\ waited = FALSE

\* This edge includes destroy-time refresh. A foreign observation leaves the
\* old row and UID in state so the delete preread can diagnose that mismatch.
ReadBeforeDelete ==
    /\ phase = "preread"
    /\ phase' = CASE remote.state = "absent" \/ Another -> "commit"
                     [] remote.state = "deleting" -> "wait-delete"
                     [] OTHER -> "send"
    /\ UNCHANGED <<remote, tracked, recovery, late, policy, interrupted, asks, waited>>

DispatchDelete ==
    /\ phase = "send"
    /\ phase' = "wire"
    /\ UNCHANGED <<remote, tracked, recovery, late, policy, interrupted, asks, waited>>

\* DELETE names the ID only, and the fake admits it for whatever cluster holds the
\* ID (fakeapi/main.go#state.deleteCluster). There is no UID check at the server.
CanAdmit == remote.state \in Deletable \/
    (Plant = "double-delete" /\ remote.state = "deleting" /\ remote.admissions = 1)

Admitted == [remote EXCEPT !.state = "deleting", !.admissions = @ + 1]

\* A 404 ends the delete with nothing to read (clusterDelete.send, isNotFound).
AnswerDelete ==
    /\ phase = "wire"
    /\ remote' = IF CanAdmit THEN Admitted ELSE remote
    /\ phase' = CASE CanAdmit -> "wait-delete"
                     [] remote.state = "absent" -> "commit"
                     [] OTHER -> "confirm"
    /\ asks' = IF phase' = "confirm" /\ ~waited THEN [asks EXCEPT !.refused = @ + 1] ELSE asks
    /\ waited' = FALSE
    /\ UNCHANGED <<tracked, recovery, late, policy, interrupted>>

LoseDeleteAnswer ==
    /\ phase = "wire" /\ ~recovery
    /\ remote' \in IF CanAdmit THEN {remote, Admitted} ELSE {remote}
    /\ phase' = "confirm-lost"
    /\ asks' = [asks EXCEPT !.lost = @ + 1]
    /\ waited' = FALSE
    /\ UNCHANGED <<tracked, recovery, late, policy, interrupted>>

\* After a lost answer the read before the next DELETE lets it go to the same
\* cluster, busy or not, unless it's being deleted (ownership_pin.go#verifyLive).
\* Once the lost ones reach MaxAsks, the run stops with the lost answer's error
\* (cluster_delete.go#clusterDelete.confirmUnanswered, then clusterDelete.send).
ConfirmDelete ==
    /\ phase \in {"confirm", "confirm-lost"}
    /\ LET next == CASE remote.state = "absent" \/ Another -> "commit"
                       [] remote.state = "deleting" -> "wait-delete"
                       [] phase = "confirm-lost" -> IF asks.lost < MaxAsks THEN "send" ELSE "stopped"
                       [] remote.state = "busy" /\ policy = "cancel" -> "cancel"
                       [] remote.state \in BusyStates -> "wait-busy"
                       [] asks.refused + asks.lost >= MaxAsks -> "stopped"
                       [] OTHER -> "send"
       IN phase' = next
    /\ UNCHANGED <<remote, tracked, recovery, late, policy, interrupted, asks, waited>>

\* The cancel goes out whatever the budget, and counts as an ask. Once that
\* spends the budget the run stops without the DELETE (clusterDelete.afterConflict,
\* deleteCancelsFirst, then the loop in clusterDelete.ask). It leaves the cluster
\* cancelled, failed or settled, which the next run deletes.
RequestCancel ==
    /\ phase = "cancel"
    /\ remote' = IF remote.state = "busy" THEN [remote EXCEPT !.state = "cancelling"] ELSE remote
    /\ phase' = IF asks.refused >= MaxAsks THEN "stopped" ELSE "wait-busy"
    /\ UNCHANGED <<tracked, recovery, late, policy, interrupted, asks, waited>>

WaitBusy ==
    /\ phase = "wait-busy"
    /\ remote.state \notin BusyStates
    /\ phase' = "preread"
    /\ waited' = (policy = "wait")
    /\ UNCHANGED <<remote, tracked, recovery, late, policy, interrupted, asks>>

\* A different UID during the wait means the held cluster is gone
\* (cluster_wait.go#clusterResource.waitForDeleted, errHeldClusterGone).
WaitDelete ==
    /\ phase = "wait-delete"
    /\ remote.state = "absent" \/ Another
    /\ Plant # "convergence"
    /\ phase' = "commit"
    /\ UNCHANGED <<remote, tracked, recovery, late, policy, interrupted, asks, waited>>

CommitAbsent ==
    /\ phase = "commit"
    /\ phase' = "done"
    /\ tracked' = FALSE
    /\ UNCHANGED <<remote, recovery, late, policy, interrupted, asks, waited>>

\* `failed` while waiting ends the run with a diagnostic and nothing committed
\* (cluster_lifecycle.go delete table, failsTerminally). The next run deletes again.
TeardownFailedStop ==
    /\ phase = "wait-delete"
    /\ remote.state = "failed" /\ ~Another
    /\ phase' = "stopped"
    /\ UNCHANGED <<remote, tracked, recovery, late, policy, interrupted, asks, waited>>

Interrupt ==
    /\ ~interrupted /\ phase \notin {"stopped", "done"}
    /\ phase' = "stopped"
    /\ late' = (phase = "wire")
    /\ interrupted' = TRUE
    /\ UNCHANGED <<remote, tracked, recovery, policy, asks, waited>>

Reapply ==
    /\ phase = "stopped"
    /\ phase' = "preread"
    /\ recovery' = TRUE
    /\ asks' = NoAsks /\ waited' = FALSE
    /\ UNCHANGED <<remote, tracked, late, policy, interrupted>>

DeliverLate ==
    /\ late
    /\ late' = FALSE
    /\ remote' \in IF CanAdmit THEN {remote, Admitted} ELSE {remote}
    /\ UNCHANGED <<phase, tracked, recovery, policy, interrupted, asks, waited>>

FinishPriorOperation ==
    /\ remote.state \in BusyStates
    /\ remote' = [remote EXCEPT !.state = IF @ = "busy" THEN "active" ELSE "failed"]
    /\ UNCHANGED <<phase, tracked, recovery, late, policy, interrupted, asks, waited>>

FinishTeardown ==
    /\ remote.state = "deleting"
    /\ remote' = [remote EXCEPT !.state = "absent", !.uid = 0,
                     !.pools = IF Plant = "orphan" THEN {"gpu"} ELSE {}]
    /\ UNCHANGED <<phase, tracked, recovery, late, policy, interrupted, asks, waited>>

\* The fake's one-shot failure: the cluster settles failed with its pools kept, and
\* a later DELETE on the same UID is admitted (fakeapi/kinds.go#kind[T].read).
FailTeardown ==
    /\ remote.state = "deleting" /\ remote.fails = 0
    /\ remote' = [remote EXCEPT !.state = "failed", !.fails = 1]
    /\ UNCHANGED <<phase, tracked, recovery, late, policy, interrupted, asks, waited>>

\* Someone else creates a cluster under the freed ID. Assumption: not while a DELETE
\* sent for the old UID is still on its way, because DELETE names only the ID and
\* has no precondition the provider could set. Plant "id-reuse-in-flight" drops it.
ForeignCreate ==
    /\ remote.state = "absent"
    /\ Plant = "id-reuse-in-flight" \/ (~late /\ phase \notin {"send", "wire"})
    /\ remote' = [state |-> "active", uid |-> 2, pools |-> Pools, admissions |-> 0, fails |-> 0]
    /\ UNCHANGED <<phase, tracked, recovery, late, policy, interrupted, asks, waited>>

ClientStep == ReadBeforeDelete \/ DispatchDelete \/ AnswerDelete \/ LoseDeleteAnswer
    \/ ConfirmDelete \/ RequestCancel \/ WaitBusy \/ WaitDelete \/ CommitAbsent
    \/ TeardownFailedStop

Next == ClientStep \/ Interrupt \/ Reapply \/ DeliverLate \/ FinishPriorOperation
    \/ FinishTeardown \/ FailTeardown \/ ForeignCreate

Spec == Init /\ [][Next]_vars /\ WF_vars(ClientStep) /\ WF_vars(Reapply)
    /\ WF_vars(FinishPriorOperation) /\ WF_vars(FinishTeardown)
\* Reapply is fair: after a stop, the user runs the next apply the diagnostic asks for.

TypeOK ==
    /\ phase \in {"preread", "send", "wire", "confirm", "confirm-lost", "cancel", "wait-busy",
                  "wait-delete", "commit", "stopped", "done"}
    /\ remote \in [state : {"active", "busy", "cancelling", "failed", "deleting", "absent"},
                   uid : 0..2, pools : SUBSET Pools, admissions : 0..3, fails : 0..1]
    /\ tracked \in BOOLEAN /\ recovery \in BOOLEAN /\ late \in BOOLEAN
    /\ interrupted \in BOOLEAN /\ asks \in [refused : 0..MaxAsks, lost : 0..MaxAsks] /\ waited \in BOOLEAN
    /\ policy \in {"wait", "cancel"}

NoOrphan == /\ remote.state = "absent" => remote.pools = {}
            /\ remote.uid = 1 => tracked
\* Each admitted DELETE after the first needs a failed teardown before it.
NoDoubleDelete == remote.admissions <= remote.fails + 1
NoForeignDelete == remote.uid = 2 => remote.admissions = 0
NextApplyConverges == recovery ~> (phase = "done" /\ ~tracked /\ remote.uid # 1)

===============================================================================
