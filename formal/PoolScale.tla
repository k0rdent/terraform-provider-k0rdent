------------------------------- MODULE PoolScale -------------------------------
EXTENDS Integers

CONSTANTS Plant, DurableReplacement
ASSUME /\ Plant \in {"none", "orphan", "double-delete", "convergence", "skip-guard",
                     "skip-replacement"}
       /\ DurableReplacement \in BOOLEAN

\* A negative demand denotes a pool omitted from the new sparse configuration.
\* Each row gives the kind, original counts, desired counts, original management
\* of the GPU pool, whether it exists, and the cluster API's scale-from-zero gate.
Scenario(kind, cpu, gpu, wantCPU, wantGPU, managed, exists, affected) ==
    [kind |-> kind, cpu |-> cpu, gpu |-> gpu, wantCPU |-> wantCPU, wantGPU |-> wantGPU,
     managed |-> managed, exists |-> exists, affected |-> affected]

Scenarios == {
    Scenario("group",   1, 1, 1, 2, FALSE, TRUE,  FALSE), \* Add a live pool to management
    Scenario("group",   1, 1, 2, -1, TRUE, TRUE,  FALSE), \* Drop a pool while another grows
    Scenario("group",   1, 1, 2, 0, TRUE,  TRUE,  FALSE), \* Shrink and grow require replacement
    Scenario("group",   1, 1, 1, 0, FALSE, TRUE,  FALSE), \* Adding a smaller live pool replaces
    Scenario("group",   1, 0, 1, 1, TRUE,  TRUE,  FALSE), \* An empty reservation cannot grow
    Scenario("group",   1, 0, 1, 1, FALSE, FALSE, FALSE), \* Reject a pool missing from the type
    Scenario("cluster", 1, 1, 1, 0, TRUE,  TRUE,  TRUE),  \* Supported shrink to zero
    Scenario("cluster", 1, 0, 2, 1, TRUE,  TRUE,  TRUE),  \* Mixed-pool guard before writes
    Scenario("cluster", 1, 0, 2, 1, TRUE,  TRUE,  FALSE)  \* Fixed API allows the same change
}

VARIABLES phase, remote, scenario, intent, late, recovery, written, managed, lostOwnership
vars == <<phase, remote, scenario, intent, late, recovery, written, managed, lostOwnership>>

Init ==
    /\ phase = "plan"
    /\ scenario \in Scenarios
    /\ remote = [state |-> "active", uid |-> 1, cpu |-> scenario.cpu,
                  gpu |-> scenario.gpu, admissions |-> 0, deletes |-> 0]
    /\ intent = "none" /\ late = "none"
    /\ recovery = FALSE /\ written = FALSE
    /\ managed = scenario.managed
    /\ lostOwnership = FALSE

WantsGPU == scenario.wantGPU >= 0
TargetGPU == IF WantsGPU THEN scenario.wantGPU ELSE scenario.gpu
MissingPool == WantsGPU /\ ~scenario.exists
GroupEmptyRefusal == scenario.kind = "group" /\ ~MissingPool /\
                     WantsGPU /\ scenario.gpu = 0 /\ scenario.wantGPU > 0
MixedGuard == scenario.kind = "cluster" /\ scenario.affected /\
              scenario.gpu = 0 /\ scenario.wantGPU > 0
SafeRefusal == MissingPool \/ GroupEmptyRefusal \/ MixedGuard
Matches == remote.cpu = scenario.wantCPU /\ remote.gpu = TargetGPU
Max(a, b) == IF a > b THEN a ELSE b
\* A group pool only grows in place. The provider sends grown pools only
\* (resource_instance_group.go#retainedPoolChanges), and the fake refuses a size at or
\* below the settled count with 422 (fakeapi/main.go#state.scaleInstanceGroup).
Shrinks == scenario.kind = "group" /\ (remote.cpu > scenario.wantCPU \/ remote.gpu > TargetGPU)

Plan ==
    /\ phase = "plan"
    /\ intent' = CASE remote.state = "absent" -> "create"
                   [] remote.uid = 2 /\ lostOwnership /\ ~DurableReplacement -> "refuse"
                   [] remote.state # "active" -> "none"
                   [] MissingPool \/ (MixedGuard /\ Plant # "skip-guard") -> "refuse"
                   [] Matches -> "none"
                   [] scenario.kind = "group" /\ WantsGPU /\ remote.gpu > TargetGPU /\
                      (Plant # "skip-replacement" \/ remote.cpu >= scenario.wantCPU) -> "delete"
                   [] OTHER -> "scale"
    /\ phase' = CASE intent' = "refuse" -> "refused"
                   [] intent' # "none" -> "send"
                   [] remote.state = "active" -> "commit"
                   [] OTHER -> "observe"
    /\ UNCHANGED <<remote, scenario, late, recovery, written, managed, lostOwnership>>

Dispatch ==
    /\ phase = "send"
    /\ phase' = "wire"
    /\ written' = TRUE
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, managed, lostOwnership>>

Admitted(command) ==
    CASE command = "scale" /\ remote.state = "active" /\ ~Matches /\ ~GroupEmptyRefusal ->
             [remote EXCEPT !.state = "scaling", !.admissions = @ + 1]
      [] command = "delete" /\ remote.uid = 1 /\
          (remote.state = "active" \/ (Plant = "double-delete" /\ remote.state = "deleting" /\ remote.deletes = 1)) ->
             [remote EXCEPT !.state = "deleting", !.admissions = @ + 1, !.deletes = @ + 1]
      [] command = "create" /\ remote.state = "absent" ->
             [remote EXCEPT !.state = "creating", !.uid = 2, !.admissions = @ + 1]
      [] OTHER -> remote

Answer ==
    /\ phase = "wire"
    /\ remote' = Admitted(intent)
    /\ phase' = IF intent = "scale" /\ GroupEmptyRefusal THEN "refused" ELSE "observe"
    /\ lostOwnership' = (lostOwnership /\ ~(intent = "create" /\ remote.state = "absent"))
    /\ UNCHANGED <<scenario, intent, late, recovery, written, managed>>

LoseAnswer ==
    /\ phase = "wire" /\ ~recovery
    /\ remote' \in {remote, Admitted(intent)}
    /\ phase' = "plan"
    /\ lostOwnership' = (lostOwnership \/ intent = "create")
    /\ UNCHANGED <<scenario, intent, late, recovery, written, managed>>

Observe ==
    /\ phase = "observe"
    /\ remote.state \in {"active", "absent"}
    /\ phase' = "plan"
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, lostOwnership>>

Commit ==
    /\ phase = "commit"
    /\ Plant # "convergence" \/ remote.admissions = 0
    /\ phase' = "done"
    /\ managed' = WantsGPU
    /\ lostOwnership' = FALSE
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written>>

Interrupt ==
    /\ ~recovery /\ phase \notin {"stopped", "done", "refused"}
    /\ phase' = "stopped"
    /\ late' = IF phase = "wire" THEN intent ELSE "none"
    /\ lostOwnership' = (lostOwnership \/ remote.uid = 2 \/ (phase = "wire" /\ intent = "create"))
    /\ UNCHANGED <<remote, scenario, intent, recovery, written, managed>>

Reapply ==
    /\ phase = "stopped"
    /\ phase' = "plan"
    /\ recovery' = TRUE
    /\ UNCHANGED <<remote, scenario, intent, late, written, managed, lostOwnership>>

DeliverLate ==
    /\ late # "none"
    /\ remote' \in {remote, Admitted(late)}
    /\ late' = "none"
    /\ UNCHANGED <<phase, scenario, intent, recovery, written, managed, lostOwnership>>

FinishOperation ==
    /\ remote.state \in {"scaling", "creating"}
    /\ remote' = IF scenario.kind = "group" /\ remote.state = "scaling"
                 THEN [remote EXCEPT !.state = "active", !.cpu = Max(@, scenario.wantCPU),
                                     !.gpu = Max(@, TargetGPU)]
                 ELSE [remote EXCEPT !.state = "active", !.cpu = scenario.wantCPU, !.gpu = TargetGPU]
    /\ UNCHANGED <<phase, scenario, intent, late, recovery, written, managed, lostOwnership>>

FinishDelete ==
    /\ remote.state = "deleting"
    /\ remote' = [remote EXCEPT !.state = "absent", !.uid = 0, !.cpu = 0,
                  !.gpu = IF Plant = "orphan" THEN @ ELSE 0]
    /\ UNCHANGED <<phase, scenario, intent, late, recovery, written, managed, lostOwnership>>

ClientStep == Plan \/ Dispatch \/ Answer \/ Observe \/ Commit
Next == ClientStep \/ LoseAnswer \/ Interrupt \/ Reapply \/ DeliverLate \/ FinishOperation \/ FinishDelete
Spec == Init /\ [][Next]_vars /\ WF_vars(ClientStep) /\ WF_vars(FinishOperation) /\ WF_vars(FinishDelete)

TypeOK ==
    /\ phase \in {"plan", "send", "wire", "observe", "commit", "stopped", "done", "refused"}
    /\ remote \in [state : {"active", "scaling", "deleting", "absent", "creating"},
                   uid : 0..2, cpu : 0..2, gpu : 0..2, admissions : 0..3, deletes : 0..2]
    /\ scenario \in Scenarios
    /\ intent \in {"none", "delete", "create", "scale", "refuse"}
    /\ late \in {"none", "delete", "create", "scale"}
    /\ recovery \in BOOLEAN /\ written \in BOOLEAN /\ managed \in BOOLEAN
    /\ lostOwnership \in BOOLEAN

NoOrphan == /\ remote.state = "absent" => remote.cpu = 0 /\ remote.gpu = 0
            /\ remote.uid = 2 /\ lostOwnership => DurableReplacement
NoDoubleDelete == remote.deletes <= 1
GuardBeforeWrites == (MixedGuard \/ MissingPool) => ~written
ProjectionMatches == phase = "done" => Matches /\ managed = WantsGPU
\* A shrink of a group replaces it. A scale sent while a pool must shrink skips that.
ScaleOnlyGrows == phase = "wire" /\ intent = "scale" => ~Shrinks
NextApplyConverges == (recovery /\ ~SafeRefusal) ~> (phase = "done" /\ Matches)
NextApplySettles == (recovery /\ SafeRefusal) ~> (phase = "refused" /\ remote.admissions = 0)

===============================================================================
