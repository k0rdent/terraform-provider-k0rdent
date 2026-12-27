----------------------------- MODULE ClusterCreate -----------------------------
EXTENDS Naturals

CONSTANTS Plant, RecoveryTransport, PersistentFailure, CheckPlans
ASSUME /\ Plant \in {"none", "orphan", "duplicate", "convergence", "skip-confirm-uid", "skip-early-guard",
                     "hold-untransferred", "keep-admitted-after-rejection", "keep-foreign-readback", "keep-answered-refusal", "skip-catalog",
                     "drop-refused-token", "drop-refused-receipt", "refuse-matching-pools",
                     "retry-pools-differ", "tainted-drops-uid", "destroy-any-uid"}
       /\ RecoveryTransport \in BOOLEAN
       /\ PersistentFailure \in BOOLEAN
       /\ CheckPlans \in BOOLEAN

Attempts == 3
OtherUID == 3
Gone == 4
Forbidden == 5
Empty == [state |-> "absent", uid |-> 0, tag |-> FALSE, priorReceipt |-> FALSE]
Foreign == [state |-> "active", uid |-> 0, tag |-> FALSE, priorReceipt |-> FALSE]

VARIABLES phase, remote, candidate, held, recovery, outstanding, remaining, readbackUID, plan, lookupFirstClaim, priorOutstanding
vars == <<phase, remote, candidate, held, recovery, outstanding, remaining, readbackUID, plan, lookupFirstClaim, priorOutstanding>>

FollowUp(p) == IF "followUp" \in DOMAIN p THEN p.followUp ELSE "ordinary"
WithFollowUp(p, mode) ==
    [field \in DOMAIN p \cup {"followUp"} |-> IF field = "followUp" THEN mode ELSE p[field]]
TokenlessPlan == WithFollowUp([provider |-> FALSE, path |-> "create", poolsMatch |-> TRUE], "tokenless")
Tokenless == FollowUp(plan) \in {"tokenless", "replacement"}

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
CatalogPlans == [provider : BOOLEAN, path : {"create"}, poolsMatch : {TRUE},
                 catalogExisting : BOOLEAN, catalogEvidence : CatalogEvidence]
             \cup [provider : BOOLEAN, path : {"replace"}, poolsMatch : {TRUE},
                   catalogExisting : {FALSE}, catalogEvidence : CatalogEvidence]
PoolChecks(uid, retry) == IF retry /\ uid = 0 THEN BOOLEAN ELSE {TRUE}
Plans(uid, retry) ==
    LET plans == IF CheckPlans
                 THEN [provider : BOOLEAN, path : IF uid = 0
                                                  THEN {"create", "cluster-error", "prior-error"}
                                                  ELSE Paths \ {"create"}, poolsMatch : PoolChecks(uid, retry)]
                 ELSE [provider : {FALSE}, path : {IF uid = 0 THEN "create" ELSE "resume"},
                       poolsMatch : PoolChecks(uid, retry)]
    \* A pool mismatch matters only on a path that reaches the comparison.
    IN {p \in plans : p.poolsMatch \/ Decision(p, retry) = "check"}
       \cup (IF CheckPlans THEN {p \in CatalogPlans : (p.path = "create") <=> (uid = 0)} ELSE {})

Init ==
    /\ plan \in Plans(0, FALSE) \cup {TokenlessPlan}
    /\ phase = IF Tokenless THEN "send" ELSE Decision(plan, FALSE)
    /\ remote \in (IF Tokenless THEN {Empty} ELSE {Empty, Foreign})
    /\ candidate = 0
    /\ lookupFirstClaim = FALSE
    /\ held = 0
    /\ recovery = FALSE
    /\ outstanding = 0
    /\ priorOutstanding = 0
    /\ remaining = Attempts
    /\ readbackUID = 0

Owns == remote.uid > 0
TokenMatches == Owns /\ remote.tag
\* The current apply can recognize its own admitted receipt. A token alone
\* cannot take over a previous apply's object when its pool IDs or counts differ.
DifferentClaimPools == TokenMatches /\ remote.priorReceipt /\ ~plan.poolsMatch
MayClaimWith(poolsMatch) == TokenMatches /\ (~remote.priorReceipt \/ poolsMatch)
MayClaim == MayClaimWith(plan.poolsMatch)
CanAdmit == remote = Empty \/ (Plant = "duplicate" /\ remote.uid = 1)
Admit(prior) == [state |-> "creating",
                 uid |-> IF FollowUp(plan) = "replacement" THEN 2 ELSE remote.uid + 1,
                 tag |-> ~Tokenless /\ Plant # "orphan",
                 priorReceipt |-> prior]

AfterPoolRefusal ==
    CASE Plant = "drop-refused-token" -> [remote EXCEPT !.tag = FALSE]
      [] Plant = "drop-refused-receipt" -> [remote EXCEPT !.priorReceipt = FALSE]
      [] OTHER -> remote

\* With a durable create token, each create apply reads the token's ID before
\* its first POST. Nothing there sends the POST, the configured token claims
\* the object, and anything else is refused without a POST.
LookupFirst ==
    /\ phase = "check"
    /\ lookupFirstClaim' = MayClaim
    /\ CASE remote = Empty -> /\ phase' = "send"
                              /\ UNCHANGED candidate
         [] DifferentClaimPools -> /\ phase' = "pool-refused"
                                   /\ UNCHANGED candidate
         [] MayClaim -> /\ phase' = "waiting"
                        /\ candidate' = remote.uid
         [] OTHER -> /\ phase' = "refused"
                     /\ UNCHANGED candidate
    /\ remote' = IF phase' = "pool-refused" THEN AfterPoolRefusal ELSE remote
    /\ UNCHANGED <<held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, priorOutstanding>>

Send ==
    /\ phase = "send"
    /\ phase' = "wire"
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

Receive ==
    /\ phase = "wire"
    /\ IF CanAdmit
          THEN /\ remote' = Admit(FALSE)
               /\ phase' = "waiting"
               /\ candidate' = remote'.uid
          ELSE /\ phase' = "lookup"
               /\ UNCHANGED <<remote, candidate>>
    /\ UNCHANGED <<held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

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
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

Lookup ==
    /\ phase = "lookup"
    /\ CASE DifferentClaimPools -> /\ phase' = "pool-refused"
                                     /\ UNCHANGED <<candidate, remaining>>
         [] MayClaim -> /\ phase' = "waiting"
                        /\ candidate' = remote.uid
                        /\ UNCHANGED remaining
         [] remote # Empty -> /\ phase' = "refused"
                               /\ UNCHANGED <<candidate, remaining>>
         [] remaining > 1 -> /\ phase' = "send"
                              /\ remaining' = remaining - 1
                              /\ UNCHANGED candidate
         [] OTHER -> /\ phase' = IF recovery THEN "exhausted" ELSE "stopped"
                     /\ UNCHANGED <<candidate, remaining>>
    /\ remote' = IF phase' = "pool-refused" THEN AfterPoolRefusal ELSE remote
    /\ UNCHANGED <<held, recovery, outstanding>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

\* An in-flight admission can outlive the process that sent it.
KillRunner ==
    /\ ~recovery /\ ~Tokenless
    /\ phase \in {"check", "send", "wire", "lookup", "waiting", "readback"}
    /\ phase' = "stopped"
    /\ candidate' = 0
    /\ outstanding' = outstanding + (IF phase = "wire" THEN 1 ELSE 0)
    /\ UNCHANGED <<remote, held, recovery, remaining>>
    /\ readbackUID' = 0
    /\ UNCHANGED <<plan, lookupFirstClaim, priorOutstanding>>

\* A graceful interruption can return the known UID to Terraform.
KeepInterrupted ==
    /\ ~recovery /\ ~Tokenless
    /\ phase \in {"waiting", "readback"}
    /\ candidate > 0
    /\ readbackUID \in {0, remote.uid}
       \/ (readbackUID = OtherUID /\ Plant = "keep-foreign-readback")
       \/ (readbackUID \in {Gone, Forbidden} /\ Plant = "keep-answered-refusal")
    /\ phase' = "stopped"
    /\ held' = candidate
    /\ candidate' = 0
    /\ UNCHANGED <<remote, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

DeliverLate ==
    /\ outstanding > 0
    /\ outstanding' = outstanding - 1
    /\ priorOutstanding' = IF priorOutstanding > 0 THEN priorOutstanding - 1 ELSE 0
    /\ IF CanAdmit THEN remote' \in {remote, Admit(priorOutstanding > 0)} ELSE remote' = remote
    /\ UNCHANGED <<phase, candidate, held, recovery, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim>>

StartApply(nextPlan, refuseAgain) ==
    /\ plan' = nextPlan
    /\ phase' = IF refuseAgain THEN "pool-refused" ELSE Decision(nextPlan, TRUE)
    /\ readbackUID' = 0
    /\ candidate' = held
    /\ lookupFirstClaim' = FALSE
    \* Only an admitted create or resume starts the next apply.
    /\ recovery' = (Decision(nextPlan, TRUE) \in {"check", "waiting"})
    /\ remaining' = Attempts
    /\ priorOutstanding' = outstanding
    /\ remote' = IF Owns THEN [remote EXCEPT !.priorReceipt = TRUE] ELSE remote
    /\ UNCHANGED <<held, outstanding>>

Reapply ==
    /\ ~recovery
    /\ phase = "stopped"
    /\ \E nextPlan \in Plans(held, TRUE): StartApply(nextPlan, FALSE)

\* One same-configuration retry after a durable-token rejection. The same
\* lookup used by a fresh apply must claim the matching visible receipt.
ReapplyRejectedReadback ==
    /\ phase = "identity-unconfirmed"
    /\ FollowUp(plan) = "ordinary"
    /\ ~plan.provider
    /\ held = 0 /\ MayClaim
    /\ StartApply(WithFollowUp([plan EXCEPT !.path = "create", !.poolsMatch = (Plant # "retry-pools-differ")], "durable"), FALSE)

\* The user fixes node_pool and applies again with the same create token.
ReapplyMatchingPools ==
    /\ phase = "pool-refused"
    /\ StartApply([plan EXCEPT !.poolsMatch = TRUE], Plant = "refuse-matching-pools")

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
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

CancelOperation ==
    /\ remote.state = "creating"
    /\ remote' = [remote EXCEPT !.state = "cancelling"]
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

ObserveReady ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "active"
    /\ phase' = "readback"
    /\ UNCHANGED <<remote, candidate, held, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

\* The held ID is stable. A final read can still report another UID or
\* receive a complete refusal. The tokenless scenario follows an answered
\* create through taint and at most one replacement.
ReadbackIdentity ==
    /\ phase = "readback"
    /\ readbackUID = 0
    /\ readbackUID' \in CASE FollowUp(plan) = "replacement" -> {remote.uid}
                         [] Tokenless -> {remote.uid, OtherUID}
                         [] OTHER -> {remote.uid, OtherUID, Gone, Forbidden}
    /\ UNCHANGED <<phase, remote, candidate, held, recovery, outstanding, remaining, plan, lookupFirstClaim, priorOutstanding>>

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
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

\* A conflicting readback leaves no row for a durable token, so the next
\* lookup can claim the receipt. A tokenless create keeps its verified UID
\* with an error, which taints the row. A final 404 clears the row. A 403
\* preserves the verified UID but leaves readiness unconfirmed.
RejectReadback ==
    /\ phase = "readback"
    /\ readbackUID \in {OtherUID, Gone, Forbidden}
    /\ phase' = CASE readbackUID = Gone -> "readback-gone"
                  [] readbackUID = Forbidden -> "readback-forbidden"
                  [] Tokenless -> "tainted"
                  [] OTHER -> "identity-unconfirmed"
    /\ held' = IF phase' = "readback-forbidden" \/
                    (phase' = "tainted" /\ Plant # "tainted-drops-uid") \/
                    (phase' = "identity-unconfirmed" /\
                    (Plant = "hold-untransferred" \/ (Plant = "keep-admitted-after-rejection" /\ ~lookupFirstClaim)))
               THEN candidate ELSE 0
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining, readbackUID, plan, lookupFirstClaim, priorOutstanding>>

\* At destroy time the ID can still expose the held UID or name a different
\* cluster. Only the matching UID is deleted before a new create.
ReuseTaintedID ==
    /\ phase = "tainted" /\ remote.uid = held
    /\ remote' = Foreign
    /\ UNCHANGED <<phase, candidate, held, recovery, outstanding, remaining, readbackUID, plan, lookupFirstClaim, priorOutstanding>>

DestroyTainted ==
    /\ phase = "tainted"
    /\ IF remote.uid = held \/ Plant = "destroy-any-uid"
          THEN /\ remote' = Empty
               /\ plan' = WithFollowUp(plan, "replacement")
          ELSE /\ UNCHANGED <<remote, plan>>
    /\ phase' = "send"
    /\ held' = 0
    /\ candidate' = 0
    /\ readbackUID' = 0
    /\ UNCHANGED <<recovery, outstanding, remaining, lookupFirstClaim, priorOutstanding>>

KeepCancelled ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "cancelled"
    /\ phase' = "kept"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

RecordFailure ==
    /\ phase = "waiting"
    /\ candidate = remote.uid
    /\ remote.state = "failed"
    /\ phase' = "failed"
    /\ held' = candidate
    /\ UNCHANGED <<remote, candidate, recovery, outstanding, remaining>>
    /\ UNCHANGED <<readbackUID, plan, lookupFirstClaim, priorOutstanding>>

ClientStep == LookupFirst \/ Send \/ Receive \/ LoseAnswer \/ Lookup \/ ObserveReady \/
              ReadbackIdentity \/ ConfirmReady \/ RejectReadback \/ KeepCancelled \/ RecordFailure \/ DestroyTainted
Next == ClientStep \/ KillRunner \/ KeepInterrupted \/ DeliverLate \/ Reapply \/ ReapplyRejectedReadback \/
        ReapplyMatchingPools \/ ReuseTaintedID \/ PlatformProgress \/ CancelOperation

Spec ==
    /\ Init /\ [][Next]_vars
    /\ WF_vars(ClientStep)
    /\ WF_vars(DeliverLate)
    /\ WF_vars(PlatformProgress)
    /\ WF_vars(ReapplyMatchingPools)

TypeOK ==
    /\ phase \in {"check", "send", "wire", "lookup", "waiting", "readback", "stopped",
                   "done", "kept", "refused", "pool-refused", "exhausted", "failed", "identity-unconfirmed",
                   "readback-gone", "readback-forbidden", "tainted", "plan-error", "blocked-delete", "blocked-create-replace", "plan-only"}
    /\ LET ordinary == [provider : BOOLEAN, path : Paths, poolsMatch : BOOLEAN] \cup CatalogPlans
       IN plan \in ordinary \cup {WithFollowUp(p, "durable") : p \in ordinary}
                  \cup {TokenlessPlan, WithFollowUp(TokenlessPlan, "replacement")}
    /\ remote \in [state : {"absent", "creating", "provisional", "failed",
                            "cancelling", "cancelled", "active"}, uid : 0..2, tag : BOOLEAN, priorReceipt : BOOLEAN]
    /\ candidate \in 0..2
    /\ held \in 0..2
    /\ recovery \in BOOLEAN
    /\ outstanding \in 0..(2 * Attempts)
    /\ priorOutstanding \in 0..outstanding
    /\ remaining \in 1..Attempts
    /\ readbackUID \in 0..Forbidden
    /\ lookupFirstClaim \in BOOLEAN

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
        phase \notin {"check", "send", "wire", "lookup", "waiting", "readback"}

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

RecoveryNeeded == phase \in PlanStops \/ phase \in {"stopped", "refused", "exhausted", "identity-unconfirmed"} \/ recovery
\* A mismatched plan can encounter the prior receipt before its pool check,
\* after a refusal, or after its retries run out and the old request lands.
\* The same configuration can still claim that receipt with matching pools.
RecoverableRefusal ==
    /\ phase = "pool-refused" \/ (~plan.poolsMatch /\ phase \in {"check", "send", "wire", "lookup", "exhausted"})
    /\ remote.priorReceipt
    /\ MayClaimWith(TRUE)
NoOrphan ==
    /\ (phase = "pool-refused" => RecoverableRefusal)
    /\ (Owns /\ RecoveryNeeded => (held = remote.uid \/ MayClaim \/ RecoverableRefusal))
NoDuplicate == remote.uid <= (IF FollowUp(plan) = "replacement" THEN 2 ELSE 1)
SafePoolRefusal == phase = "pool-refused" => held = 0
ConfirmedSameUID == phase = "done" => (readbackUID = held /\ held = remote.uid)
RejectedReadbackOwnership ==
    phase = "identity-unconfirmed" => held = 0 /\ MayClaim
InterruptedReadbackOwnership ==
    phase = "stopped" => readbackUID \in {0, held}
DurableRetryClaims ==
    FollowUp(plan) = "durable" =>
        remote.priorReceipt /\ MayClaim /\ (phase = "check" \/ (lookupFirstClaim /\ candidate = remote.uid))
TaintedReplacementOwnership ==
    /\ (phase = "tainted" => held = candidate /\ held > 0 /\ ~remote.tag)
    /\ (FollowUp(plan) = "replacement" => remote = Empty \/ remote.uid = 2)
TaintedDeleteUsesHeldUID ==
    [][(phase = "tainted" /\ remote' = Empty) => remote.uid = held]_vars
CreateDone == phase = "done" /\ remote.state = "active" /\ Owns /\ held = remote.uid
Converged ==
    \/ CreateDone
    \/ phase = "kept" /\ remote.state = "cancelled" /\ Owns /\ held = remote.uid
    \/ phase = "refused" /\ remote = Foreign /\ held = 0

ReadbackIsStable == readbackUID \notin {OtherUID, Gone, Forbidden}
NextApplyConverges == ([]ReadbackIsStable) => (recovery ~> Converged)
\* Successful recovery assumes the cluster can finish and readback keeps its UID.
PoolRefusalRecovers ==
    ([]ReadbackIsStable /\ [](remote.state \notin {"cancelled", "failed"}))
    => (phase = "pool-refused" ~> CreateDone)
SafeReadbackRefusal ==
    \/ phase = "identity-unconfirmed" /\ readbackUID = OtherUID /\ RejectedReadbackOwnership
    \/ phase = "readback-gone" /\ readbackUID = Gone /\ held = 0
    \/ phase = "readback-forbidden" /\ readbackUID = Forbidden /\ held = candidate /\ held > 0
NextApplySettles == recovery ~> (Converged \/ SafeReadbackRefusal)
=============================================================================
