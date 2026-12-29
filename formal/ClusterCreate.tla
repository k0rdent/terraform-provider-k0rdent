----------------------------- MODULE ClusterCreate -----------------------------
EXTENDS Naturals

CONSTANTS Plant, RecoveryTransport, PersistentFailure, ChangeFails, CheckPlans
ASSUME /\ Plant \in {"none", "orphan", "duplicate", "convergence", "skip-confirm-uid", "skip-early-guard",
                     "hold-untransferred", "keep-admitted-after-rejection", "keep-foreign-readback", "keep-answered-refusal", "skip-catalog",
                     "skip-scale", "scale-any-uid", "scale-drops-token", "stopped-takeover-keeps-row", "refuse-stopped-takeover",
                     "retry-sends-first", "tainted-drops-uid", "destroy-any-uid", "late-create-is-own", "tokenless-sends-first",
                     "replace-repaired", "replace-changed", "failure-stays"}
       /\ RecoveryTransport \in BOOLEAN
       /\ PersistentFailure \in BOOLEAN
       /\ ChangeFails \in BOOLEAN
       /\ CheckPlans \in BOOLEAN

Attempts == 3
OtherUID == 3
Gone == 4
Forbidden == 5
\* A plan's pools is the worker count it asks for. The first apply asks for
\* FirstPools, and a later one can ask for another count. target is the count of
\* a scale that's still running, and 0 when there's none.
FirstPools == 2
PoolCounts == {FirstPools, 3}
Empty == [state |-> "absent", uid |-> 0, tag |-> FALSE, pools |-> 0, target |-> 0]
Foreign == [state |-> "active", uid |-> 0, tag |-> FALSE, pools |-> FirstPools, target |-> 0]

\* takeover: a read found the cluster by its token. Only the platform's answer to
\* a create shows that this apply made it.
\* faults: a takeover was interrupted, or its scale was refused. That happens once per trace.
VARIABLES phase, remote, candidate, held, recovery, outstanding, remaining, readbackUID, plan, takeover, priorOutstanding, faults
vars == <<phase, remote, candidate, held, recovery, outstanding, remaining, readbackUID, plan, takeover, priorOutstanding, faults>>

FollowUp(p) == IF "followUp" \in DOMAIN p THEN p.followUp ELSE "ordinary"
WithFollowUp(p, mode) ==
    [field \in DOMAIN p \cup {"followUp"} |-> IF field = "followUp" THEN mode ELSE p[field]]
TokenlessPlan == WithFollowUp([provider |-> FALSE, path |-> "create", pools |-> FirstPools], "tokenless")
Tokenless == FollowUp(plan) \in {"tokenless", "replacement"}
\* The create after a replacement makes the trace's second cluster. "replacement"
\* follows a tainted create that had no token, "renewed" a failed one that had one.
Renewed(p) == FollowUp(p) \in {"replacement", "renewed"}
KeepRenewed(p) == IF FollowUp(plan) = "renewed" THEN WithFollowUp(p, "renewed") ELSE p

\* The deferred provider guard sees errors from earlier checks, including
\* planAdoptOnly's tainted create. It runs even on null plan or state.
\* replaced-adoption means refresh already saw a different UID under the
\* held ID. Even a matching token cannot authorize this adoption.
\* Known invalid counts or a required omitted pool fail a fresh create.
\* When a null-prior retry finds an existing row, the same check warns.
CatalogOutcome(p) ==
    IF "catalogEvidence" \notin DOMAIN p THEN "allow"
    ELSE CASE p.catalogEvidence = "unknown" -> "defer"
           [] p.catalogExisting -> "warn"
           [] OTHER -> "refuse"

Decision(p, retry) ==
    LET early == p.path \in {"create", "delete", "noop", "adopt"}
        guard == p.provider /\ ~(retry /\ Plant = "skip-early-guard" /\ early)
    IN CASE CatalogOutcome(p) = "refuse" /\ Plant # "skip-catalog" -> "plan-error"
         [] p.path \in {"prior-error", "cluster-error", "replaced-adoption"} -> "plan-error"
         [] guard /\ p.path = "delete" -> "blocked-delete"
         [] guard /\ p.path \in {"create", "unknown", "replace"} -> "blocked-create-replace"
         [] ~guard /\ p.path = "create" -> "check"
         [] p.path = "resume" -> "waiting"
         [] OTHER -> "plan-only"

\* Each ModifyPlan invocation samples the current provider setting.
\* The path describes the response after guardPlan. Replacement and
\* unknown include allow_replace, so the ordinary guard needn't refuse.
Paths == {"create", "delete", "replace", "unknown", "resume", "noop",
          "adopt", "cluster-error", "prior-error", "replaced-adoption"}
CatalogEvidence == {"outside-bounds", "missing-required", "unknown"}
CatalogPlans == [provider : BOOLEAN, path : {"create"}, pools : {FirstPools},
                 catalogExisting : BOOLEAN, catalogEvidence : CatalogEvidence]
             \cup [provider : BOOLEAN, path : {"replace"}, pools : {FirstPools},
                   catalogExisting : {FALSE}, catalogEvidence : CatalogEvidence]
PlannedPools(uid, retry) == IF retry /\ uid = 0 THEN PoolCounts ELSE {FirstPools}
Plans(uid, retry) ==
    LET plans == IF CheckPlans
                 THEN [provider : BOOLEAN, path : IF uid = 0
                                                  THEN {"create", "cluster-error", "prior-error"}
                                                  ELSE Paths \ {"create"}, pools : PlannedPools(uid, retry)]
                 ELSE [provider : {FALSE}, path : {IF uid = 0 THEN "create" ELSE "resume"},
                       pools : PlannedPools(uid, retry)]
    \* Another count matters only on a path that reaches the comparison.
    IN {p \in plans : p.pools = FirstPools \/ Decision(p, retry) = "check"}
       \cup (IF CheckPlans THEN {p \in CatalogPlans : (p.path = "create") <=> (uid = 0)} ELSE {})

\* Every create reads its ID first, also one without a token.
FirstStep == IF Plant = "tokenless-sends-first" THEN "send" ELSE "check"

Init ==
    /\ plan \in Plans(0, FALSE) \cup {TokenlessPlan}
    /\ phase = IF Tokenless THEN FirstStep ELSE Decision(plan, FALSE)
    /\ remote \in (IF Tokenless THEN {Empty} ELSE {Empty, Foreign})
    /\ candidate = 0
    /\ takeover = FALSE
    /\ faults = 0
    /\ held = 0
    /\ recovery = FALSE
    /\ outstanding = 0
    /\ priorOutstanding = 0
    /\ remaining = Attempts
    /\ readbackUID = 0

Owns == remote.uid > 0
MayClaim == Owns /\ remote.tag
CanAdmit == remote = Empty \/ (Plant = "duplicate" /\ remote.uid = 1)
Admit(prior) == [state |-> "creating",
                 uid |-> IF Renewed(plan) THEN 2 ELSE remote.uid + 1,
                 tag |-> ~Tokenless /\ Plant # "orphan",
                 pools |-> IF prior THEN FirstPools ELSE plan.pools,
                 target |-> 0]

\* Each create apply reads its ID before its first POST. Nothing there sends the
\* POST, the configured token takes the object over whatever its pools are, and
\* anything else is refused without a POST. A create without a token takes nothing.
LookupFirst ==
    /\ phase = "check"
    /\ CASE remote = Empty -> /\ phase' = "send"
                              /\ UNCHANGED <<candidate, takeover>>
         [] MayClaim /\ ~(Plant = "refuse-stopped-takeover" /\ faults = 1) ->
                /\ phase' = "waiting"
                /\ candidate' = remote.uid
                /\ takeover' = TRUE
         [] OTHER -> /\ phase' = "refused"
                     /\ UNCHANGED <<candidate, takeover>>
    /\ UNCHANGED <<remote, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, priorOutstanding, faults>>

Send ==
    /\ phase = "send"
    /\ phase' = "wire"
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

\* A 409 says that something holds the ID. The lookup after it decides.
Receive ==
    /\ phase = "wire"
    /\ IF CanAdmit
          THEN /\ remote' = Admit(FALSE)
               /\ phase' = "waiting"
               /\ candidate' = remote'.uid
          ELSE /\ phase' = "lookup"
               /\ UNCHANGED <<remote, candidate>>
    /\ UNCHANGED <<held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

LoseAnswer ==
    /\ ~Tokenless
    /\ phase = "wire"
    /\ phase' = "lookup"
    /\ \/ /\ CanAdmit
          /\ remote' = Admit(FALSE)
          /\ UNCHANGED outstanding
       \/ /\ ~recovery \/ ~RecoveryTransport \/ remaining > 1 \/ remote # Empty
          /\ remote' = remote
          /\ outstanding' \in {outstanding, outstanding + 1}
    /\ UNCHANGED <<candidate, held, recovery, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

\* An earlier apply's request can land after this apply's own lost its answer, and
\* with another count. So whatever a lookup finds goes through the takeover, which
\* compares it.
Lookup ==
    /\ phase = "lookup"
    /\ CASE MayClaim -> /\ phase' = "waiting"
                        /\ candidate' = remote.uid
                        /\ takeover' = (Plant # "late-create-is-own")
                        /\ UNCHANGED remaining
         [] remote # Empty -> /\ phase' = "refused"
                               /\ UNCHANGED <<candidate, takeover, remaining>>
         [] remaining > 1 -> /\ phase' = "send"
                              /\ remaining' = remaining - 1
                              /\ UNCHANGED <<candidate, takeover>>
         [] OTHER -> /\ phase' = IF recovery THEN "exhausted" ELSE "stopped"
                     /\ UNCHANGED <<candidate, takeover, remaining>>
    /\ UNCHANGED <<remote, held, recovery, outstanding>>
    /\ UNCHANGED <<readbackUID, plan, priorOutstanding, faults>>

\* An in-flight admission can outlive the process that sent it.
KillRunner ==
    /\ ~recovery /\ ~Tokenless
    /\ phase \in {"check", "send", "wire", "lookup", "waiting", "readback"}
    /\ phase' = "stopped"
    /\ candidate' = 0
    /\ outstanding' = outstanding + (IF phase = "wire" THEN 1 ELSE 0)
    /\ UNCHANGED <<remote, held, recovery, remaining>>
    /\ readbackUID' = 0
    /\ UNCHANGED <<plan, takeover, priorOutstanding, faults>>

\* A graceful interruption can return the known UID to Terraform. That holds for
\* the apply that made the cluster. StopTakeover covers one that took it over.
KeepInterrupted ==
    /\ ~recovery /\ ~Tokenless /\ ~takeover
    /\ phase \in {"waiting", "readback"}
    /\ candidate > 0
    /\ readbackUID \in {0, remote.uid}
       \/ (readbackUID = OtherUID /\ Plant = "keep-foreign-readback")
       \/ (readbackUID \in {Gone, Forbidden} /\ Plant = "keep-answered-refusal")
    /\ phase' = "stopped"
    /\ held' = candidate
    /\ candidate' = 0
    /\ UNCHANGED <<remote, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

DeliverLate ==
    /\ outstanding > 0
    /\ outstanding' = outstanding - 1
    /\ priorOutstanding' = IF priorOutstanding > 0 THEN priorOutstanding - 1 ELSE 0
    /\ IF CanAdmit THEN remote' \in {remote, Admit(priorOutstanding > 0)} ELSE remote' = remote
    /\ UNCHANGED <<phase, candidate, held, recovery, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, faults>>

StartApply(nextPlan) ==
    /\ plan' = nextPlan
    /\ phase' = IF Plant = "retry-sends-first" /\ FollowUp(nextPlan) = "durable"
                THEN "send" ELSE Decision(nextPlan, TRUE)
    /\ readbackUID' = 0
    /\ takeover' = FALSE
    \* Only an admitted create or resume starts the next apply.
    /\ recovery' = (Decision(nextPlan, TRUE) \in {"check", "waiting"})
    /\ remaining' = Attempts
    /\ priorOutstanding' = outstanding
    /\ UNCHANGED <<outstanding, faults>>

\* The refresh proves a cancelled create at once, so its plan is a replacement and
\* no wait. A create that failed can still be waited for while the window is open.
Reapply ==
    /\ ~recovery
    /\ phase = "stopped"
    /\ \E nextPlan \in Plans(held, TRUE):
           /\ nextPlan.path = "resume" => remote.state # "cancelled"
           /\ StartApply(nextPlan)
    /\ candidate' = held
    /\ UNCHANGED <<remote, held>>

\* One same-configuration retry after a durable-token rejection. The same
\* lookup used by a fresh apply must take the visible cluster over.
ReapplyRejectedReadback ==
    /\ phase = "identity-unconfirmed"
    /\ FollowUp(plan) = "ordinary"
    /\ ~plan.provider
    /\ held = 0 /\ MayClaim
    /\ StartApply(WithFollowUp([plan EXCEPT !.path = "create"], "durable"))
    /\ candidate' = held
    /\ UNCHANGED <<remote, held>>

\* The next plain apply after a stopped takeover. Terraform taints a row that a
\* create saved beside an error, and this apply would first delete its cluster.
\* A stopped takeover saves no row, so held is 0 here unless a plant changes that.
ReapplyTakeover ==
    /\ phase = "takeover-stopped"
    /\ \E pools \in PoolCounts: StartApply(KeepRenewed([provider |-> FALSE, path |-> "create", pools |-> pools]))
    /\ remote' = IF held # 0 /\ remote.uid = held THEN Empty ELSE remote
    /\ held' = 0
    /\ candidate' = 0

\* A refused scale leaves the cluster active with its old count. ChangeFails stands
\* for a change that ends in `failed`. The platform's scale doesn't, but its group
\* and pool label changes do.
PlatformProgress ==
    /\ Owns
    /\ LET to(state) == [remote EXCEPT !.state = state]
           refused == [remote EXCEPT !.state = "active", !.target = 0]
           outcomes == CASE remote.state = "creating" ->
                               {to("active"), to("provisional")} \cup
                               (IF PersistentFailure THEN {to("failed")} ELSE {})
                             [] remote.state = "provisional" -> {to("active")}
                             [] remote.state = "cancelling" -> {to("cancelled"), to("active")}
                             [] remote.state = "updating" ->
                               {[refused EXCEPT !.pools = remote.target]} \cup
                               (IF faults = 0 THEN {refused} ELSE {}) \cup
                               (IF ChangeFails THEN {[refused EXCEPT !.state = "change-failed"]} ELSE {})
                             [] OTHER -> {}
       IN /\ remote' \in outcomes
          /\ faults' = IF remote.state = "updating" /\ remote'.pools # remote.target THEN 1 ELSE faults
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding>>

CancelOperation ==
    /\ remote.state = "creating"
    /\ remote' = [remote EXCEPT !.state = "cancelling"]
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

ObserveReady ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "active"
    /\ phase' = "readback"
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

\* The held ID is stable. A final read can still report another UID or
\* receive a complete refusal. The tokenless scenario follows an answered
\* create through taint and at most one replacement.
ReadbackIdentity ==
    /\ phase = "readback"
    /\ readbackUID = 0
    /\ readbackUID' \in CASE FollowUp(plan) = "replacement" -> {remote.uid}
                         [] Tokenless -> {remote.uid, OtherUID}
                         [] OTHER -> {remote.uid, OtherUID, Gone, Forbidden}
    /\ UNCHANGED <<phase, remote, candidate, held, recovery, outstanding, remaining, plan, takeover, priorOutstanding, faults>>

\* A takeover sends the changes that are still open. The model has one, the
\* worker count. An answered create needs none: its request had the plan's count.
NeedsScale == takeover /\ remote.pools # plan.pools

BeginScale ==
    /\ phase = "readback"
    /\ candidate = remote.uid /\ readbackUID = candidate
    /\ remote.state = "active"
    /\ NeedsScale /\ Plant # "skip-scale"
    /\ phase' = "scale"
    /\ readbackUID' = 0
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<plan, takeover, priorOutstanding, faults>>

\* The write permit reads the cluster once more. The scale names only the ID, so
\* another cluster that takes the ID after this read would get it. The model
\* leaves that out, as ClusterDestroy does for a DELETE.
CheckScale ==
    /\ phase = "scale"
    /\ readbackUID' \in {remote.uid, OtherUID}
    /\ phase' = IF readbackUID' = candidate \/ Plant = "scale-any-uid" THEN "scale-wire" ELSE "identity-unconfirmed"
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<plan, takeover, priorOutstanding, faults>>

Scaled == [remote EXCEPT !.state = "updating", !.target = plan.pools,
                         !.tag = @ /\ Plant # "scale-drops-token"]

\* PoolScale covers a lost answer and a resend, which use the same code.
SendScale ==
    /\ phase = "scale-wire"
    /\ remote' = Scaled
    /\ phase' = "scaling"
    /\ readbackUID' = 0
    /\ UNCHANGED <<candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<plan, takeover, priorOutstanding, faults>>

RowAfterStop == IF Plant = "stopped-takeover-keeps-row" THEN candidate ELSE 0

\* A finished scale goes back to the final read. One that the platform refused or
\* failed ends the apply with an error and no row.
FinishScale ==
    /\ phase = "scaling"
    /\ remote.state \in {"active", "change-failed"}
    /\ LET finished == remote.state = "active" /\ remote.pools = plan.pools
       IN /\ phase' = IF finished THEN "readback" ELSE "takeover-stopped"
          /\ held' = IF finished THEN held ELSE RowAfterStop
          /\ candidate' = IF finished THEN candidate ELSE 0
    /\ UNCHANGED <<remote, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

\* A takeover can end at any step, by an interrupt, a kill or a timeout. A scale
\* on the wire may still reach the platform.
StopTakeover ==
    /\ takeover /\ faults = 0
    /\ phase \in {"waiting", "readback", "scale", "scale-wire", "scaling"}
    /\ remote' \in IF phase = "scale-wire" THEN {remote, Scaled} ELSE {remote}
    /\ phase' = "takeover-stopped"
    /\ held' = RowAfterStop
    /\ candidate' = 0
    /\ readbackUID' = 0
    /\ faults' = 1
    /\ UNCHANGED <<recovery, outstanding, remaining, plan, takeover, priorOutstanding>>

ConfirmReady ==
    /\ phase = "readback"
    /\ candidate = remote.uid
    /\ remote.state = "active"
    /\ readbackUID # 0
    /\ readbackUID = candidate \/ Plant = "skip-confirm-uid"
    /\ ~NeedsScale \/ Plant = "skip-scale"
    /\ Plant # "convergence" \/ ~recovery
    /\ phase' = "done"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

\* A conflicting readback leaves no row for a durable token, so the next
\* lookup can take the cluster over. A tokenless create keeps its verified UID
\* with an error, which taints the row. A final 404 clears the row. A 403
\* preserves the verified UID but leaves readiness unconfirmed. A takeover never
\* finished then, so it saves no row for any of them.
RejectReadback ==
    /\ phase = "readback"
    /\ readbackUID \in {OtherUID, Gone, Forbidden}
    /\ phase' = CASE readbackUID = Gone -> "readback-gone"
                  [] readbackUID = Forbidden -> "readback-forbidden"
                  [] Tokenless -> "tainted"
                  [] OTHER -> "identity-unconfirmed"
    /\ held' = IF (phase' = "readback-forbidden" /\ (~takeover \/ Plant = "stopped-takeover-keeps-row")) \/
                    (phase' = "tainted" /\ Plant # "tainted-drops-uid") \/
                    (phase' = "identity-unconfirmed" /\
                    (Plant = "hold-untransferred" \/ (Plant = "keep-admitted-after-rejection" /\ ~takeover)))
               THEN candidate ELSE 0
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining, readbackUID, plan, takeover, priorOutstanding, faults>>

\* At destroy time the ID can still expose the held UID or name a different
\* cluster. Only the matching UID is deleted before a new create.
ReuseTaintedID ==
    /\ phase \in {"tainted", "replacing"} /\ remote.uid = held
    /\ remote' = Foreign
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining, readbackUID, plan, takeover, priorOutstanding, faults>>

\* Terraform drops private data when it plans a tainted row as a create.
\* The UID still guards the delete, even if the cluster was repaired after planning.
DestroyTainted ==
    /\ phase = "tainted"
    /\ IF remote.uid = held \/ Plant = "destroy-any-uid"
          THEN /\ remote' = Empty
               /\ plan' = WithFollowUp(plan, "replacement")
          ELSE /\ UNCHANGED <<remote, plan>>
    /\ phase' = FirstStep
    /\ held' = 0
    /\ candidate' = 0
    /\ readbackUID' = 0
    /\ UNCHANGED <<recovery, outstanding, remaining, takeover, priorOutstanding, faults>>

\* The create is what failed, so the apply ends with an error and keeps the row,
\* also for a cluster that an earlier apply asked for.
CreateFailed == {"failed", "cancelled"}
RecordFailure ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state \in CreateFailed
    /\ phase' = "failed"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

\* A cluster whose change failed had been ready. It gets no row, because the next
\* plan would replace it.
RefuseFailedChange ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "change-failed"
    /\ phase' = IF Plant = "replace-changed" THEN "failed" ELSE "takeover-stopped"
    /\ held' = IF Plant = "replace-changed" THEN candidate ELSE 0
    /\ candidate' = 0
    /\ UNCHANGED <<remote, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

Replaceable == CreateFailed \cup (IF Plant = "replace-changed" THEN {"change-failed"} ELSE {})

\* The next normal plan replaces the held cluster once its create provably failed.
\* One trace replaces once. The replacement of a create without a token is
\* DestroyTainted.
PlanReplacement ==
    /\ phase = "failed" \/ (phase = "stopped" /\ ~recovery)
    /\ Plant # "failure-stays"
    /\ ~Tokenless /\ ~Renewed(plan)
    /\ held > 0 /\ remote.uid = held /\ remote.state \in Replaceable
    /\ \E pools \in PoolCounts:
           plan' = WithFollowUp([provider |-> FALSE, path |-> "create", pools |-> pools], "renewed")
    /\ phase' = "replacing"
    /\ candidate' = 0
    /\ readbackUID' = 0
    /\ takeover' = FALSE
    /\ recovery' = TRUE
    /\ remaining' = Attempts
    /\ priorOutstanding' = outstanding
    /\ UNCHANGED <<remote, held, outstanding, faults>>

\* Somebody can bring the cluster back between the plan and its delete.
RepairFailed ==
    /\ phase = "replacing"
    /\ remote.uid = held /\ remote.state \in CreateFailed
    /\ remote' = [remote EXCEPT !.state = "active"]
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining, readbackUID, plan, takeover, priorOutstanding, faults>>

\* Only an untainted row has the "same failed create" guarantee. Its plan
\* carries the private failure record to the delete. A repair or a new UID
\* stops the apply and leaves the row in state.
ReplaceFailed ==
    /\ phase = "replacing"
    /\ LET deletes == \/ remote.uid = held /\ remote.state \in Replaceable
                      \/ remote.uid = held /\ Plant = "replace-repaired"
                      \/ Plant = "destroy-any-uid"
       IN /\ remote' = IF deletes THEN Empty ELSE remote
          /\ phase' = IF deletes THEN "check" ELSE "overtaken"
          /\ held' = IF deletes THEN 0 ELSE held
    /\ UNCHANGED <<candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, takeover, priorOutstanding, faults>>

\* The apply after that finds nothing to replace. Its refresh keeps the row of the
\* same cluster, and drops the row over another one, so a create comes first.
ReapplyOvertaken ==
    /\ phase = "overtaken"
    /\ IF remote.uid = held
          THEN StartApply([provider |-> FALSE, path |-> "resume", pools |-> remote.pools])
          ELSE StartApply(KeepRenewed([provider |-> FALSE, path |-> "create", pools |-> plan.pools]))
    /\ held' = IF remote.uid = held THEN held ELSE 0
    /\ candidate' = held'
    /\ UNCHANGED remote

ClientStep == LookupFirst \/ Send \/ Receive \/ LoseAnswer \/ Lookup \/ ObserveReady \/
              ReadbackIdentity \/ ConfirmReady \/ RejectReadback \/ RecordFailure \/ RefuseFailedChange \/ DestroyTainted \/ ReplaceFailed \/
              BeginScale \/ CheckScale \/ SendScale \/ FinishScale
Next == ClientStep \/ KillRunner \/ KeepInterrupted \/ DeliverLate \/ Reapply \/ ReapplyRejectedReadback \/
        StopTakeover \/ ReapplyTakeover \/ PlanReplacement \/ RepairFailed \/ ReapplyOvertaken \/ ReuseTaintedID \/ PlatformProgress \/ CancelOperation

Spec ==
    /\ Init /\ [][Next]_vars
    /\ WF_vars(ClientStep)
    /\ WF_vars(DeliverLate)
    /\ WF_vars(PlatformProgress)
    /\ WF_vars(ReapplyTakeover)
    /\ WF_vars(phase \in {"failed", "overtaken"} /\ (PlanReplacement \/ ReapplyOvertaken))
\* These are fair: after the stop, the user runs the apply its error asks for.

TypeOK ==
    /\ phase \in {"check", "send", "wire", "lookup", "waiting", "readback", "stopped",
                   "done", "refused", "replacing", "overtaken", "scale", "scale-wire", "scaling", "takeover-stopped", "exhausted", "failed", "identity-unconfirmed",
                   "readback-gone", "readback-forbidden", "tainted", "plan-error", "blocked-delete", "blocked-create-replace", "plan-only"}
    /\ LET ordinary == [provider : BOOLEAN, path : Paths, pools : PoolCounts] \cup CatalogPlans
       IN plan \in ordinary \cup {WithFollowUp(p, "durable") : p \in ordinary}
                  \cup {WithFollowUp([provider |-> FALSE, path |-> "create", pools |-> n], "renewed") : n \in PoolCounts}
                  \cup {TokenlessPlan, WithFollowUp(TokenlessPlan, "replacement")}
    /\ remote \in [state : {"absent", "creating", "provisional", "failed",
                            "cancelling", "cancelled", "updating", "change-failed", "active"}, uid : 0..2, tag : BOOLEAN,
                  pools : {0} \cup PoolCounts, target : {0} \cup PoolCounts]
    /\ candidate \in 0..2
    /\ held \in 0..2
    /\ recovery \in BOOLEAN
    /\ outstanding \in 0..(3 * Attempts)
    /\ priorOutstanding \in 0..outstanding
    /\ remaining \in 1..Attempts
    /\ readbackUID \in 0..Forbidden
    /\ takeover \in BOOLEAN
    /\ faults \in 0..1

PlanStops == {"plan-error", "blocked-delete", "blocked-create-replace", "plan-only"}
AdoptionProtection ==
    /\ CASE CatalogOutcome(plan) = "refuse" -> phase = "plan-error"
         [] plan.path \in {"cluster-error", "prior-error", "replaced-adoption"} -> phase = "plan-error"
         [] plan.provider /\ plan.path = "delete" -> phase = "blocked-delete"
         [] plan.provider /\ plan.path \in {"create", "replace", "unknown"} ->
                phase = "blocked-create-replace"
         [] plan.path = "create" /\ ~plan.provider -> phase \notin PlanStops
         [] plan.path = "resume" -> recovery /\ phase \notin PlanStops
         [] OTHER -> phase = "plan-only"
    /\ (phase \in PlanStops => ~recovery)

CatalogRefusalStopsApply ==
    CatalogOutcome(plan) = "refuse" =>
        phase \notin {"check", "send", "wire", "lookup", "waiting", "readback", "scale", "scale-wire", "scaling"}

\* Both clusters and instance groups may tell peering about a VPC owner
\* being created with a platform-assigned ID. The provider keeps this hint
\* only in the current plan's region and project. It permits deferring the
\* lookup of a missing remote until apply.
PlanScopes == {"near", "far"}
PendingVPCOwner(creating, scopeKnown, idUnknown, scope) ==
    IF creating /\ scopeKnown /\ idUnknown THEN {scope} ELSE {}
MayDeferRemoteLookup(pending, scope, samePlan) ==
    samePlan /\ scope \in pending

PendingVPCPlanIsolation ==
    \A scopeKnown, idUnknown, samePlan \in BOOLEAN:
        \A ownerScope, peerScope \in PlanScopes:
            LET creating == plan.path = "create"
                pending == PendingVPCOwner(creating, scopeKnown, idUnknown, ownerScope)
            IN MayDeferRemoteLookup(pending, peerScope, samePlan) <=>
                   (creating /\ scopeKnown /\ idUnknown /\ samePlan /\ ownerScope = peerScope)

RecoveryNeeded == phase \in PlanStops \/ phase \in {"stopped", "refused", "exhausted", "identity-unconfirmed", "takeover-stopped"} \/ recovery
NoOrphan == Owns /\ RecoveryNeeded => (held = remote.uid \/ MayClaim)
NoDuplicate == remote.uid <= (IF Renewed(plan) THEN 2 ELSE 1)
\* A write goes out only after a read that showed the claimed UID and the token.
ScaleNeedsIdentity ==
    phase = "scale-wire" => takeover /\ readbackUID = candidate /\ candidate = remote.uid /\ MayClaim
ReadyMatchesPlan == phase = "done" => remote.pools = plan.pools /\ remote.target = 0
StoppedTakeoverLeavesNoRow ==
    takeover /\ phase \in {"stopped", "takeover-stopped", "identity-unconfirmed", "readback-gone", "readback-forbidden"} => held = 0
\* No run deletes a cluster that has a durable token and was ever ready. The model
\* has two deletes: the replacement of a tainted create that had no token, and of
\* the held cluster while it's failed in its create.
TokenClusterNeverDeleted ==
    [][Owns /\ remote' = Empty => \/ phase = "tainted" /\ Tokenless
                                  \/ phase = "replacing" /\ remote.uid = held /\ remote.state \in CreateFailed]_vars
\* A create without a proof goes out only after a read that found the ID free.
SendNeedsFreeID == phase = "send" /\ Tokenless => remote = Empty
ConfirmedSameUID == phase = "done" => (readbackUID = held /\ held = remote.uid)
RejectedReadbackOwnership ==
    phase = "identity-unconfirmed" => held = 0 /\ MayClaim
InterruptedReadbackOwnership ==
    phase = "stopped" => readbackUID \in {0, held}
DurableRetryClaims ==
    FollowUp(plan) = "durable" =>
        MayClaim /\ (phase = "check" \/ (takeover /\ (phase = "takeover-stopped" \/ candidate = remote.uid)))
TaintedReplacementOwnership ==
    /\ (phase = "tainted" => held = candidate /\ held > 0 /\ ~remote.tag)
    /\ (FollowUp(plan) = "replacement" => remote = Empty \/ remote.uid = 2)
DeleteUsesHeldUID ==
    [][(phase \in {"tainted", "replacing"} /\ remote' = Empty) => remote.uid = held]_vars
CreateDone == phase = "done" /\ remote.state = "active" /\ Owns /\ held = remote.uid /\ remote.pools = plan.pools
Converged ==
    \/ CreateDone
    \/ phase = "failed" /\ remote.state = "cancelled" /\ Owns /\ held = remote.uid
    \/ phase = "refused" /\ remote = Foreign /\ held = 0

ReadbackIsStable == readbackUID \notin {OtherUID, Gone, Forbidden}
NextApplyConverges == ([]ReadbackIsStable) => (recovery ~> Converged)
\* Successful recovery assumes the cluster can finish and readback keeps its UID.
StoppedTakeoverRecovers ==
    ([]ReadbackIsStable /\ [](remote.state \notin {"cancelled", "failed", "change-failed"}))
    => (phase = "takeover-stopped" ~> CreateDone)
\* The apply after a failed create ends with a new cluster, or with the old one if
\* somebody brought it back, unless the new create is stopped or fails as well.
SecondCreateRuns ==
    /\ remote # Foreign
    /\ Renewed(plan) => remote.state \notin CreateFailed \cup {"change-failed"}
         \/ phase = "replacing"
FailedCreateIsReplaced ==
    ([]ReadbackIsStable /\ []SecondCreateRuns) => (phase = "failed" /\ ~Tokenless ~> CreateDone)
SafeReadbackRefusal ==
    \/ phase = "identity-unconfirmed" /\ readbackUID = OtherUID /\ RejectedReadbackOwnership
    \/ phase = "readback-gone" /\ readbackUID = Gone /\ held = 0
    \/ phase = "readback-forbidden" /\ readbackUID = Forbidden /\ candidate > 0 /\ held = (IF takeover THEN 0 ELSE candidate)
NextApplySettles == recovery ~> (Converged \/ SafeReadbackRefusal)
=============================================================================
