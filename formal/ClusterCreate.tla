----------------------------- MODULE ClusterCreate -----------------------------
EXTENDS Naturals

CONSTANTS Plant, RecoveryTransport, PersistentFailure
ASSUME /\ Plant \in {"none", "orphan", "duplicate", "convergence", "skip-confirm-uid"}
       /\ RecoveryTransport \in BOOLEAN
       /\ PersistentFailure \in BOOLEAN

Attempts == 3
OtherUID == 3
Empty == [state |-> "absent", uid |-> 0, tag |-> FALSE]
Foreign == [state |-> "active", uid |-> 0, tag |-> FALSE]

VARIABLES phase, remote, candidate, held, recovery, outstanding, remaining, readbackUID
vars == <<phase, remote, candidate, held, recovery, outstanding, remaining, readbackUID>>

Init ==
    /\ phase = "send"
    /\ remote \in {Empty, Foreign}
    /\ candidate = 0
    /\ held = 0
    /\ recovery = FALSE
    /\ outstanding = 0
    /\ remaining = Attempts
    /\ readbackUID = 0

Owns == remote.uid > 0
MayClaim == Owns /\ remote.tag
CanAdmit == remote = Empty \/ (Plant = "duplicate" /\ remote.uid = 1)
Admit == [state |-> "creating", uid |-> remote.uid + 1, tag |-> Plant # "orphan"]

Send ==
    /\ phase = "send"
    /\ phase' = "wire"
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

Receive ==
    /\ phase = "wire"
    /\ IF CanAdmit
          THEN /\ remote' = Admit
               /\ phase' = "waiting"
               /\ candidate' = remote'.uid
          ELSE /\ phase' = "lookup"
               /\ UNCHANGED <<remote, candidate>>
    /\ UNCHANGED <<held, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

LoseAnswer ==
    /\ phase = "wire"
    /\ phase' = "lookup"
    /\ \/ /\ CanAdmit
          /\ remote' = Admit
          /\ UNCHANGED outstanding
       \/ /\ ~recovery \/ ~RecoveryTransport \/ remaining > 1 \/ remote # Empty
          /\ remote' = remote
          /\ outstanding' \in {outstanding, outstanding + 1}
    /\ UNCHANGED <<candidate, held, recovery, remaining>>
    /\ UNCHANGED readbackUID

Lookup ==
    /\ phase = "lookup"
    /\ CASE MayClaim -> /\ phase' = "waiting"
                        /\ candidate' = remote.uid
                        /\ UNCHANGED remaining
         [] remote # Empty -> /\ phase' = "refused"
                               /\ UNCHANGED <<candidate, remaining>>
         [] remaining > 1 -> /\ phase' = "send"
                              /\ remaining' = remaining - 1
                              /\ UNCHANGED candidate
         [] OTHER -> /\ phase' = IF recovery THEN "exhausted" ELSE "stopped"
                     /\ UNCHANGED <<candidate, remaining>>
    /\ UNCHANGED <<remote, held, recovery, outstanding>>
    /\ UNCHANGED readbackUID

\* An in-flight admission can outlive the process that sent it.
KillRunner ==
    /\ ~recovery
    /\ phase \in {"send", "wire", "lookup", "waiting", "readback"}
    /\ phase' = "stopped"
    /\ candidate' = 0
    /\ outstanding' = outstanding + (IF phase = "wire" THEN 1 ELSE 0)
    /\ UNCHANGED <<remote, held, recovery, remaining>>
    /\ UNCHANGED readbackUID

\* A graceful interruption can return the known UID to Terraform.
KeepInterrupted ==
    /\ ~recovery
    /\ phase \in {"waiting", "readback"}
    /\ candidate > 0
    /\ phase' = "stopped"
    /\ held' = candidate
    /\ candidate' = 0
    /\ UNCHANGED <<remote, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

DeliverLate ==
    /\ outstanding > 0
    /\ outstanding' = outstanding - 1
    /\ IF CanAdmit THEN remote' \in {remote, Admit} ELSE remote' = remote
    /\ UNCHANGED <<phase, candidate, held, recovery, remaining>>
    /\ UNCHANGED readbackUID

Reapply ==
    /\ ~recovery
    /\ phase = "stopped"
    /\ phase' = IF held = 0 THEN "send" ELSE "waiting"
    /\ readbackUID' = 0
    /\ candidate' = held
    /\ recovery' = TRUE
    /\ remaining' = Attempts
    /\ UNCHANGED <<remote, held, outstanding>>

PlatformProgress ==
    /\ Owns
    /\ LET outcomes == CASE remote.state = "creating" ->
                               {"active", "provisional"} \cup
                               (IF PersistentFailure THEN {"failed"} ELSE {})
                             [] remote.state = "provisional" -> {"active"}
                             [] remote.state = "cancelling" -> {"cancelled", "active"}
                             [] OTHER -> {}
       IN \E state \in outcomes: remote' = [remote EXCEPT !.state = state]
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

CancelOperation ==
    /\ remote.state = "creating"
    /\ remote' = [remote EXCEPT !.state = "cancelling"]
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

ObserveReady ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "active"
    /\ phase' = "readback"
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

\* The held ID is stable. An observation can still report another UID.
ReadbackIdentity ==
    /\ phase = "readback"
    /\ readbackUID = 0
    /\ readbackUID' \in {remote.uid, OtherUID}
    /\ UNCHANGED <<phase, remote, candidate, held, recovery, outstanding, remaining>>

ConfirmReady ==
    /\ phase = "readback"
    /\ candidate = remote.uid
    /\ remote.state = "active"
    /\ readbackUID # 0
    /\ readbackUID = candidate \/ Plant = "skip-confirm-uid"
    /\ Plant # "convergence" \/ ~recovery
    /\ phase' = "done"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

RejectReadback ==
    /\ phase = "readback"
    /\ readbackUID = OtherUID
    /\ phase' = "identity-unconfirmed"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining, readbackUID>>

KeepCancelled ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "cancelled"
    /\ phase' = "kept"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

RecordFailure ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "failed"
    /\ phase' = "failed"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED readbackUID

ClientStep == Send \/ Receive \/ LoseAnswer \/ Lookup \/ ObserveReady \/
              ReadbackIdentity \/ ConfirmReady \/ RejectReadback \/ KeepCancelled \/ RecordFailure
Next == ClientStep \/ KillRunner \/ KeepInterrupted \/ DeliverLate \/ Reapply \/
        PlatformProgress \/ CancelOperation

Spec ==
    /\ Init /\ [][Next]_vars
    /\ WF_vars(ClientStep)
    /\ WF_vars(DeliverLate)
    /\ WF_vars(PlatformProgress)

TypeOK ==
    /\ phase \in {"send", "wire", "lookup", "waiting", "readback", "stopped",
                   "done", "kept", "refused", "exhausted", "failed", "identity-unconfirmed"}
    /\ remote \in [state : {"absent", "creating", "provisional", "failed",
                            "cancelling", "cancelled", "active"}, uid : 0..2, tag : BOOLEAN]
    /\ candidate \in 0..2
    /\ held \in 0..2
    /\ recovery \in BOOLEAN
    /\ outstanding \in 0..(2 * Attempts)
    /\ remaining \in 1..Attempts
    /\ readbackUID \in 0..OtherUID

RecoveryNeeded == phase \in {"stopped", "refused", "exhausted", "identity-unconfirmed"} \/ recovery
NoOrphan == Owns /\ RecoveryNeeded => (held = remote.uid \/ MayClaim)
NoDuplicate == remote.uid <= 1
ConfirmedSameUID == phase = "done" => (readbackUID = held /\ held = remote.uid)
Converged ==
    \/ phase = "done" /\ remote.state = "active" /\ Owns /\ held = remote.uid
    \/ phase = "kept" /\ remote.state = "cancelled" /\ Owns /\ held = remote.uid
    \/ phase = "refused" /\ remote = Foreign /\ held = 0

ReadbackIsStable == readbackUID # OtherUID
NextApplyConverges == ([]ReadbackIsStable) => (recovery ~> Converged)
SafeReadbackRefusal == phase = "identity-unconfirmed" /\ held = candidate /\ readbackUID = OtherUID
NextApplySettles == recovery ~> (Converged \/ SafeReadbackRefusal)
=============================================================================
