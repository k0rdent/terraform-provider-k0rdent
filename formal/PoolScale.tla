------------------------------- MODULE PoolScale -------------------------------
EXTENDS Integers, TLC

CONSTANTS Plant, DurableReplacement
ASSUME /\ Plant \in {"none", "orphan", "double-delete", "convergence", "skip-guard",
                     "skip-replacement", "trust-carried", "skip-warning", "early-metadata",
                     "warn-as-zero", "write-adoption", "trust-omission", "trust-preflight", "ignore-direction",
                     "grow-by-difference", "skip-catalog", "keep-unanswered"}
       /\ DurableReplacement \in BOOLEAN

\* A negative demand denotes a pool omitted from the new sparse configuration.
\* Each row gives the kind, original counts, desired counts, original management
\* of the GPU pool, whether it exists, and the cluster API's scale-from-zero gate.
Scenario(kind, cpu, gpu, wantCPU, wantGPU, managed, exists, affected) ==
    [kind |-> kind, cpu |-> cpu, gpu |-> gpu, wantCPU |-> wantCPU, wantGPU |-> wantGPU,
     managed |-> managed, exists |-> exists, affected |-> affected]

\* Keep the original replay records stable. These extra cases pair a prior
\* projection with a settled read. Omission persists through a retry.
\* -1 means the prior map lacks the key. live is the underlying count,
\* visible to apply only when confirmed. Unknown versions count as affected.
ClusterRead(prior, live, want, confirmed, rebind, affected, cpuTarget) ==
    [kind |-> "cluster", cpu |-> 1, gpu |-> live, wantCPU |-> cpuTarget,
     wantGPU |-> want, managed |-> prior >= 0, exists |-> TRUE, affected |-> affected,
     prior |-> prior, confirmed |-> confirmed, rebind |-> rebind]

\* TestSparseScaleLosesCountBeforeDispatch sees one worker at preflight
\* and admission. Only the final GET can lose the count.
SparseResize(result) ==
    [kind |-> "cluster", cpu |-> 1, gpu |-> 1, wantCPU |-> 1, wantGPU |-> 2,
     managed |-> FALSE, exists |-> TRUE, affected |-> TRUE, prior |-> -1,
     confirmed |-> TRUE, rebind |-> FALSE, dispatchRead |-> result]

\* Model a completed metadata PATCH on a verified UID. confirmed keeps
\* these scenarios with the focused Go contracts, outside the scale replay.
MetadataEdit(kind, busy) ==
    [kind |-> kind, cpu |-> 1, gpu |-> 1, wantCPU |-> 1, wantGPU |-> 1,
     managed |-> TRUE, exists |-> TRUE, affected |-> FALSE, confirmed |-> TRUE,
     metadata |-> busy, resultCPU |-> 0]

\* The original growth answer is lost. The resend is refused, and a read
\* sees either the target or a short result, whoever's growth it was.
RefusedGrowth(result) ==
    Scenario("group", 1, 1, 3, 1, TRUE, TRUE, FALSE) @@
        ("confirmed" :> TRUE @@ "refusedGrowth" :> result)

\* Plan validation sees only known inputs. A replacement checks the full
\* create configuration, while an in-place update checks changed overrides.
\* A null-prior plan with an existing row warns. Its apply is outside this model.
CatalogCase(kind, path, evidence, gpuTarget) ==
    Scenario(kind, 1, 1, 2, gpuTarget, TRUE, TRUE, FALSE) @@
        ("catalogPath" :> path @@ "catalogEvidence" :> evidence)

CatalogOutcome(s) ==
    IF "catalogPath" \notin DOMAIN s THEN "allow"
    ELSE LET pair == <<s.catalogPath, s.catalogEvidence>>
         IN CASE pair = <<"fresh-create", "unknown">> -> "defer"
              [] pair = <<"existing-update", "unchanged">> -> "allow"
              [] pair = <<"existing-create", "outside-bounds">> -> "warn"
              [] pair \in {<<"existing-update", "outside-bounds">>, <<"replacement", "outside-bounds">>,
                           <<"replacement", "missing-required">>, <<"fresh-create", "outside-bounds">>} -> "refuse"

Scenarios == {
    CatalogCase("group", "existing-update", "outside-bounds", 1),
    CatalogCase("cluster", "existing-update", "outside-bounds", 1),
    CatalogCase("group", "replacement", "outside-bounds", 0),
    CatalogCase("group", "replacement", "missing-required", 0),
    CatalogCase("group", "fresh-create", "outside-bounds", 1),
    CatalogCase("group", "existing-create", "outside-bounds", 1),
    CatalogCase("group", "existing-update", "unchanged", 1),
    CatalogCase("group", "fresh-create", "unknown", 1),
    RefusedGrowth("target"), RefusedGrowth("short"),
    MetadataEdit("cluster", TRUE), MetadataEdit("group", TRUE),
    MetadataEdit("cluster", FALSE), MetadataEdit("group", FALSE),
    SparseResize("positive"),
    SparseResize("zero"),
    SparseResize("omitted"),
    \* The final read finds three workers. Sending the target of two would shrink the pool.
    SparseResize("reversed"),
    \* TestEmptyPoolScaleGuardWithSparseState keeps the system pool at one.
    ClusterRead(-1, 2, 2, TRUE,  FALSE, TRUE, 1),  \* Adopt the live count
    ClusterRead(-1, 0, 2, TRUE,  FALSE, TRUE, 1),  \* Confirmed zero
    ClusterRead(-1, 2, 2, FALSE, FALSE, TRUE, 1),  \* Workers omitted
    ClusterRead(-1, 0, 1, FALSE, FALSE, TRUE, 1),  \* Import with a metadata edit
    ClusterRead(1, 1, 2, FALSE, FALSE, TRUE, 1),  \* Carried count
    ClusterRead(1, 1, 2, TRUE,  FALSE, TRUE, 1),  \* Same resize with live evidence
    ClusterRead(1, 1, 1, FALSE, TRUE,  TRUE, 1),  \* Binding change alone
    ClusterRead(1, 1, 1, FALSE, FALSE, TRUE, 2),  \* Only the confirmed CPU pool grows
    ClusterRead(1, 1, 2, FALSE, FALSE, FALSE, 1), \* Guard disabled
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

VARIABLES phase, remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered
vars == <<phase, remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

Init ==
    /\ scenario \in Scenarios
    /\ phase = IF "refusedGrowth" \in DOMAIN scenario THEN "growth-answer" ELSE "plan"
    /\ LET fresh == IF "catalogPath" \in DOMAIN scenario
                     THEN scenario.catalogPath = "fresh-create" ELSE FALSE
       IN remote = [state |-> IF fresh THEN "absent" ELSE "active",
                    uid |-> IF fresh THEN 0 ELSE 1, cpu |-> IF fresh THEN 0 ELSE scenario.cpu,
                    gpu |-> IF fresh THEN 0 ELSE scenario.gpu, admissions |-> 0, deletes |-> 0]
    /\ intent = "none" /\ late = "none"
    /\ recovery = FALSE /\ written = FALSE
    /\ managed = scenario.managed
    /\ lostOwnership = FALSE
    /\ answered = FALSE

MetadataOnly == "metadata" \in DOMAIN scenario
WantsGPU == scenario.wantGPU >= 0
TargetGPU == IF WantsGPU THEN scenario.wantGPU ELSE scenario.gpu
MissingPool == WantsGPU /\ ~scenario.exists
GroupEmptyRefusal == scenario.kind = "group" /\ ~MissingPool /\
                     WantsGPU /\ scenario.gpu = 0 /\ scenario.wantGPU > 0
Prior == IF "prior" \in DOMAIN scenario THEN scenario.prior ELSE scenario.gpu
Sparse == scenario.kind = "cluster" /\ ~scenario.managed /\ scenario.wantGPU > 0
Confirmed == IF "confirmed" \in DOMAIN scenario THEN scenario.confirmed ELSE TRUE
Rebind == IF "rebind" \in DOMAIN scenario THEN scenario.rebind ELSE FALSE
\* refuseEmptyPoolScale discards a carried count on resize or upgrade.
Have == IF Confirmed THEN remote.gpu
        ELSE IF Sparse /\ Plant = "trust-omission" THEN scenario.wantGPU
        ELSE IF (scenario.wantGPU # Prior \/ Rebind) /\ Plant # "trust-carried"
             THEN 0 ELSE Prior
Block == scenario.affected /\ scenario.wantGPU > 0 /\ Have <= 0
\* Keep expected refusals independent of the implementation fault switches.
MixedGuard == scenario.kind = "cluster" /\ scenario.affected /\ Confirmed /\
              scenario.gpu = 0 /\ scenario.wantGPU > 0
NeedsProof == scenario.affected /\ scenario.wantGPU > 0 /\ ~Confirmed /\
              (Rebind \/ Prior # scenario.wantGPU)
ChecksDispatch == "dispatchRead" \in DOMAIN scenario
LosesCount == IF ChecksDispatch THEN scenario.dispatchRead \in {"zero", "omitted"} ELSE FALSE
Reverses == IF ChecksDispatch THEN scenario.dispatchRead = "reversed" ELSE FALSE
RefusedResend == "refusedGrowth" \in DOMAIN scenario
SafeRefusal == CatalogOutcome(scenario) = "refuse" \/ Reverses \/ LosesCount \/ MissingPool \/ GroupEmptyRefusal \/ MixedGuard \/ NeedsProof
Matches == remote.cpu = scenario.wantCPU /\ remote.gpu = TargetGPU
Max(a, b) == IF a > b THEN a ELSE b
\* This model covers count-only group changes. The provider sends grown pools only
\* (resource_instance_group.go#retainedPoolChanges), and the fake refuses a size at or
\* below the settled count with 422 (fakeapi/main.go#state.scaleInstanceGroup).
Shrinks == scenario.kind = "group" /\ (remote.cpu > scenario.wantCPU \/ remote.gpu > TargetGPU)

PlanPhase ==
    IF ~scenario.affected \/ scenario.wantGPU <= 0 \/ Plant = "skip-warning"
    THEN "preflight"
    ELSE IF Prior < 0 /\ Plant # "warn-as-zero" THEN "conditional"
         ELSE IF Prior <= 0 THEN "warned" ELSE "preflight"

Plan ==
    /\ phase = "plan"
    /\ intent' = CASE CatalogOutcome(scenario) = "refuse" /\ Plant # "skip-catalog" -> "refuse"
                   [] CatalogOutcome(scenario) = "warn" -> "none"
                   [] MetadataOnly -> "metadata"
                   [] remote.state = "absent" -> "create"
                   [] remote.uid = 2 /\ lostOwnership /\ ~DurableReplacement -> "refuse"
                   [] remote.state # "active" -> "none"
                   [] MissingPool -> "refuse"
                   [] ~Sparse /\ Matches /\ ~Rebind -> "none"
                   [] scenario.kind = "group" /\ WantsGPU /\ remote.gpu > TargetGPU /\
                      (Plant # "skip-replacement" \/ remote.cpu >= scenario.wantCPU) -> "delete"
                   [] OTHER -> "scale"
    /\ phase' = CASE CatalogOutcome(scenario) = "warn" -> "plan-only"
                   [] intent' = "refuse" -> "refused"
                   [] intent' = "scale" /\ scenario.kind = "cluster" -> PlanPhase
                   [] intent' # "none" -> "send"
                   [] remote.state = "active" -> "commit"
                   [] OTHER -> "observe"
    /\ UNCHANGED <<remote, scenario, late, recovery, written, managed, lostOwnership, answered>>

Preflight ==
    /\ phase \in {"warned", "conditional", "preflight"}
    /\ intent' = CASE Block /\ Plant # "skip-guard" -> "refuse"
                   [] Sparse /\ Confirmed /\ Matches /\ Plant # "write-adoption" -> "none"
                   [] OTHER -> "scale"
    /\ phase' = CASE intent' = "refuse" -> "refused"
                  [] intent' = "none" -> "commit"
                  [] intent' = "scale" /\ ChecksDispatch -> "admission"
                  [] OTHER -> "send"
    \* A premature PATCH still counts if the scale itself never reaches the API.
    /\ written' = (written \/ (Plant = "early-metadata" /\ ~Confirmed /\ scenario.gpu = 0))
    /\ UNCHANGED <<remote, scenario, late, recovery, managed, lostOwnership, answered>>

\* Admission still sees the preflight count. Read again before any write.
Admission ==
    /\ phase = "admission"
    /\ phase' = "reread"
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

DispatchRead ==
    /\ phase = "reread"
    /\ LET confirmed == scenario.dispatchRead # "omitted"
           count == CASE scenario.dispatchRead = "zero" -> 0
                      [] scenario.dispatchRead = "reversed" -> 3
                      [] OTHER -> remote.gpu
           sameDirection == count <= scenario.wantGPU \/ Plant = "ignore-direction"
           allow == (Plant = "trust-preflight" /\ LosesCount) \/ (confirmed /\ count > 0 /\ sameDirection)
       IN /\ phase' = IF allow THEN "send" ELSE "refused"
          /\ intent' = IF allow THEN "scale" ELSE "refuse"
    /\ UNCHANGED <<remote, scenario, late, recovery, written, managed, lostOwnership, answered>>

\* Dispatch marks the first non-GET request, including a metadata patch.
\* The remaining writes share one outcome here.
Dispatch ==
    /\ phase = "send"
    /\ phase' = "wire"
    /\ written' = TRUE
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, managed, lostOwnership, answered>>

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
    /\ phase = "wire" /\ ~MetadataOnly
    /\ remote' = Admitted(intent)
    /\ phase' = IF intent = "scale" /\ GroupEmptyRefusal THEN "refused" ELSE "observe"
    /\ lostOwnership' = (lostOwnership /\ ~(intent = "create" /\ remote.state = "absent"))
    \* Only a delivered admission can supply proof for the new UID.
    /\ answered' = (answered \/ (intent = "create" /\ remote.state = "absent"))
    /\ UNCHANGED <<scenario, intent, late, recovery, written, managed>>

LoseAnswer ==
    /\ phase = "wire" /\ ~recovery /\ ~MetadataOnly
    /\ remote' \in {remote, Admitted(intent)}
    /\ phase' = "plan"
    /\ lostOwnership' = (lostOwnership \/ intent = "create")
    /\ UNCHANGED <<scenario, intent, late, recovery, written, managed, answered>>

\* The platform takes an absolute size and refuses one that isn't above the
\* hosts it holds. The fault treats each request as hosts to add instead.
Grown ==
    CASE Plant = "grow-by-difference" ->
             [remote EXCEPT !.cpu = @ + scenario.wantCPU - scenario.cpu, !.admissions = @ + 1]
      [] remote.cpu < scenario.wantCPU ->
             [remote EXCEPT !.cpu = scenario.wantCPU, !.admissions = @ + 1]
      [] OTHER -> remote

\* The request whose answer is lost stays on its way. DeliverLate can hand it
\* to the platform at any later step, even after the growth that replaced it.
LoseGrowthAnswer ==
    /\ phase = "growth-answer"
    /\ phase' = "growth-resend"
    /\ written' = TRUE
    /\ late' = "growth"
    /\ UNCHANGED <<remote, scenario, intent, recovery, managed, lostOwnership, answered>>

RefuseGrowthResend ==
    /\ phase = "growth-resend"
    /\ phase' = "growth-readback"
    /\ remote' = [remote EXCEPT !.cpu = Max(@, IF scenario.refusedGrowth = "target" THEN 3 ELSE 2)]
    /\ recovery' = TRUE
    /\ UNCHANGED <<scenario, intent, late, written, managed, lostOwnership, answered>>

ReadRefusedGrowth ==
    /\ phase = "growth-readback"
    /\ phase' = IF Matches THEN "done" ELSE "refused"
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

\* The next apply decides from the hosts the pool holds. It sets the desired
\* count to that number, which adds none, then sends the target again.
RetryRefusedGrowth ==
    /\ RefusedResend /\ phase = "refused"
    /\ phase' = "growth-correction"
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

CorrectRefusedGrowth ==
    /\ phase = "growth-correction"
    /\ phase' = "growth-send"
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

GrowRemaining ==
    /\ phase = "growth-send"
    /\ phase' = "done"
    /\ remote' = Grown
    /\ UNCHANGED <<scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

\* The synchronous receipt may already report someone else's resize. It
\* settles the metadata change on the same UID without a compensating scale.
MetadataReceipt ==
    /\ phase = "wire" /\ MetadataOnly
    /\ remote' = IF scenario.metadata THEN [remote EXCEPT !.state = "scaling", !.cpu = 2] ELSE remote
    /\ phase' = "metadata-readback"
    /\ UNCHANGED <<scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

\* The known plan value goes into apply state. A later refresh can expose
\* the differing live count. Failed/queued writes use the ordinary path.
MetadataReadback ==
    /\ phase = "metadata-readback"
    /\ remote.uid = 1 /\ remote.state \in {"active", "scaling"}
    /\ phase' = "done"
    /\ scenario' = [scenario EXCEPT !.resultCPU = scenario.wantCPU]
    /\ UNCHANGED <<remote, intent, late, recovery, written, managed, lostOwnership, answered>>

Observe ==
    /\ phase = "observe"
    /\ remote.state \in {"active", "absent"}
    /\ phase' = "plan"
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

Commit ==
    /\ phase = "commit"
    /\ Plant # "convergence" \/ remote.admissions = 0
    /\ phase' = "done"
    /\ managed' = WantsGPU
    /\ lostOwnership' = FALSE
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, answered>>

\* A graceful interruption after an answered replacement retains its UID.
\* A process crash can still lose the returned binding before Core saves it.
KeepInterruptedReplacement ==
    /\ ~recovery
    /\ ~lostOwnership \/ Plant = "keep-unanswered"
    /\ phase \in {"observe", "plan"} /\ intent = "create" /\ remote.uid = 2
    /\ phase' = "stopped"
    /\ lostOwnership' = FALSE
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, answered>>

Interrupt ==
    /\ ~recovery /\ ~MetadataOnly /\ ~RefusedResend /\ CatalogOutcome(scenario) # "warn"
    /\ phase \notin {"stopped", "done", "refused", "plan-only"}
    /\ phase' = "stopped"
    /\ late' = IF phase = "wire" THEN intent ELSE "none"
    /\ lostOwnership' = (lostOwnership \/ remote.uid = 2 \/ (phase = "wire" /\ intent = "create"))
    /\ UNCHANGED <<remote, scenario, intent, recovery, written, managed, answered>>

Reapply ==
    /\ phase = "stopped"
    /\ phase' = "plan"
    /\ recovery' = TRUE
    /\ UNCHANGED <<remote, scenario, intent, late, written, managed, lostOwnership, answered>>

DeliverLate ==
    /\ late # "none"
    /\ remote' \in {remote, IF late = "growth" THEN Grown ELSE Admitted(late)}
    /\ late' = "none"
    /\ UNCHANGED <<phase, scenario, intent, recovery, written, managed, lostOwnership, answered>>

FinishOperation ==
    /\ remote.state \in {"scaling", "creating"}
    /\ remote' = IF MetadataOnly THEN [remote EXCEPT !.state = "active"]
                 ELSE IF scenario.kind = "group" /\ remote.state = "scaling"
                 THEN [remote EXCEPT !.state = "active", !.cpu = Max(@, scenario.wantCPU),
                                     !.gpu = Max(@, TargetGPU)]
                 ELSE [remote EXCEPT !.state = "active", !.cpu = scenario.wantCPU, !.gpu = TargetGPU]
    /\ UNCHANGED <<phase, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

FinishDelete ==
    /\ remote.state = "deleting"
    /\ remote' = [remote EXCEPT !.state = "absent", !.uid = 0, !.cpu = 0,
                  !.gpu = IF Plant = "orphan" THEN @ ELSE 0]
    /\ UNCHANGED <<phase, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

ClientStep == Plan \/ Preflight \/ Admission \/ DispatchRead \/ Dispatch \/ Answer \/ Observe \/ Commit
    \/ MetadataReceipt \/ MetadataReadback
    \/ LoseGrowthAnswer \/ RefuseGrowthResend \/ ReadRefusedGrowth \/ RetryRefusedGrowth \/ CorrectRefusedGrowth \/ GrowRemaining
Next == ClientStep \/ LoseAnswer \/ Interrupt \/ KeepInterruptedReplacement \/ Reapply
    \/ DeliverLate \/ FinishOperation \/ FinishDelete
Spec == Init /\ [][Next]_vars /\ WF_vars(ClientStep) /\ WF_vars(FinishOperation) /\ WF_vars(FinishDelete)

TypeOK ==
    /\ phase \in {"plan", "warned", "conditional", "preflight", "admission", "reread", "send", "wire", "observe", "commit",
                  "stopped", "done", "refused", "plan-only", "metadata-readback", "growth-answer", "growth-resend", "growth-readback", "growth-correction", "growth-send"}
    /\ remote \in [state : {"active", "scaling", "deleting", "absent", "creating"},
                   uid : 0..2, cpu : 0..7, gpu : 0..2, admissions : 0..3, deletes : 0..2]
    /\ IF MetadataOnly /\ phase = "done"
       THEN /\ [scenario EXCEPT !.resultCPU = 0] \in Scenarios
            /\ scenario.resultCPU \in 0..2
       ELSE scenario \in Scenarios
    /\ intent \in {"none", "delete", "create", "scale", "refuse", "metadata"}
    /\ late \in {"none", "delete", "create", "scale", "growth"}
    /\ recovery \in BOOLEAN /\ written \in BOOLEAN /\ managed \in BOOLEAN
    /\ lostOwnership \in BOOLEAN /\ answered \in BOOLEAN

NoOrphan == /\ remote.state = "absent" => remote.cpu = 0 /\ remote.gpu = 0
            /\ remote.uid = 2 /\ lostOwnership => DurableReplacement
NoDoubleDelete == remote.deletes <= 1
NoWriteAfterReversal == Reverses => ~written /\ remote.admissions = 0
NoWriteAfterCountLoss == LosesCount => ~written /\ remote.admissions = 0
NoGrowthPastTarget == RefusedResend => remote.cpu <= scenario.wantCPU
NoWriteAfterCatalogRefusal == CatalogOutcome(scenario) = "refuse" =>
    ~written /\ remote.admissions = 0 /\ remote.deletes = 0
ExistingCreatePlanOnly == CatalogOutcome(scenario) = "warn" =>
    phase \in {"plan", "plan-only"} /\ intent = "none" /\ ~written /\ remote.admissions = 0 /\ remote.deletes = 0
KeptReplacementAnswered == phase = "stopped" /\ intent = "create" /\ remote.uid = 2 /\ ~lostOwnership => answered
GuardBeforeWrites == (MixedGuard \/ NeedsProof \/ MissingPool) => ~written
PlanWarning == phase \in {"warned", "conditional", "preflight"} =>
    /\ ((phase = "conditional") <=> (Sparse /\ scenario.affected))
    /\ ((phase = "warned") <=> (scenario.kind = "cluster" /\ scenario.affected /\ scenario.managed /\
                              Prior = 0 /\ scenario.wantGPU > 0))
AdoptionWithoutWrites == Sparse /\ Confirmed /\ scenario.gpu = scenario.wantGPU /\
                         scenario.cpu = scenario.wantCPU /\ ~Rebind => ~written
\* A guarded update must still reach apply, even when the plan warns.
PlanContinues == [][(phase = "plan" /\ (MixedGuard \/ NeedsProof \/ Sparse) /\ phase' # "stopped")
                    => IF ChecksDispatch /\ written /\ phase' = "plan"
                       THEN FinishOperation \/ DeliverLate
                       ELSE IF ChecksDispatch /\ written /\ remote.state = "scaling"
                       THEN phase' = "observe" /\ intent' = "none"
                       ELSE phase' \in {"warned", "conditional", "preflight"}]_vars
ProjectionMatches == phase = "done" =>
    IF MetadataOnly THEN scenario.resultCPU = scenario.wantCPU ELSE Matches /\ managed = WantsGPU
MetadataLeavesResizeAlone == MetadataOnly =>
    /\ remote.admissions = 0 /\ remote.deletes = 0 /\ remote.uid = 1
    /\ (phase = "done" /\ scenario.metadata => remote.cpu = 2)
MetadataCompletes == MetadataOnly ~> (phase = "done")
\* A count-only shrink of a group replaces it. A scale sent while a pool must shrink skips that.
ScaleOnlyGrows == phase = "wire" /\ intent = "scale" => ~Shrinks
NextApplyConverges == (recovery /\ ~SafeRefusal) ~> (phase = "done" /\ Matches)
NextApplySettles == (recovery /\ SafeRefusal) ~> (phase = "refused" /\ remote.admissions = 0)

===============================================================================
