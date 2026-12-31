------------------------------- MODULE PoolScale -------------------------------
EXTENDS Integers, TLC

CONSTANTS Plant, DurableReplacement
ASSUME /\ Plant \in {"none", "orphan", "double-delete", "convergence", "skip-replacement",
                     "write-adoption", "ignore-direction", "grow-by-difference", "skip-catalog", "keep-unanswered"}
       /\ DurableReplacement \in BOOLEAN

\* A negative demand denotes a pool omitted from the new sparse configuration.
\* Each row gives the kind, original counts, desired counts, original management
\* of the GPU pool, and whether it exists.
Scenario(kind, cpu, gpu, wantCPU, wantGPU, managed, exists) ==
    [kind |-> kind, cpu |-> cpu, gpu |-> gpu, wantCPU |-> wantCPU, wantGPU |-> wantGPU,
     managed |-> managed, exists |-> exists]

\* Keep the original replay records stable. These extra cases pair a prior
\* projection with a settled read. -1 means the prior map lacks the key. live
\* is the underlying count, visible to apply only when confirmed.
ClusterRead(prior, live, want, confirmed, cpuTarget) ==
    [kind |-> "cluster", cpu |-> 1, gpu |-> live, wantCPU |-> cpuTarget,
     wantGPU |-> want, managed |-> prior >= 0, exists |-> TRUE,
     prior |-> prior, confirmed |-> confirmed]

\* Preflight and admission see one worker. Only the final GET can differ.
SparseResize(result) ==
    [kind |-> "cluster", cpu |-> 1, gpu |-> 1, wantCPU |-> 1, wantGPU |-> 2,
     managed |-> FALSE, exists |-> TRUE, prior |-> -1,
     confirmed |-> TRUE, dispatchRead |-> result]

\* Model a completed metadata PATCH on a verified UID. confirmed keeps
\* these scenarios with the focused Go contracts, outside the scale replay.
MetadataEdit(kind, busy) ==
    [kind |-> kind, cpu |-> 1, gpu |-> 1, wantCPU |-> 1, wantGPU |-> 1,
     managed |-> TRUE, exists |-> TRUE, confirmed |-> TRUE,
     metadata |-> busy, resultCPU |-> 0]

\* The original growth answer is lost. The resend is refused, and a read
\* sees either the target or a short result, whoever's growth it was.
RefusedGrowth(result) ==
    Scenario("group", 1, 1, 3, 1, TRUE, TRUE) @@
        ("confirmed" :> TRUE @@ "refusedGrowth" :> result)

\* Plan validation sees only known inputs. A replacement checks the full
\* create configuration, while an in-place update checks changed overrides.
\* A null-prior plan with an existing row warns. Its apply is outside this model.
CatalogCase(kind, path, evidence, gpuTarget) ==
    Scenario(kind, 1, 1, 2, gpuTarget, TRUE, TRUE) @@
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
    \* The final read finds three workers. Sending the target of two would shrink the pool.
    SparseResize("reversed"),
    ClusterRead(-1, 2, 2, TRUE,  1), \* Adopt the live count
    ClusterRead(-1, 0, 2, TRUE,  1), \* Grow an unrecorded empty pool
    ClusterRead(1, 1, 2, TRUE,  1),  \* Resize with live evidence
    ClusterRead(1, 1, 2, FALSE, 1),  \* Resize whose last read omits the pool
    ClusterRead(1, 1, 1, FALSE, 2),  \* Only the confirmed CPU pool grows
    Scenario("group",   1, 1, 1, 2, FALSE, TRUE), \* Add a live pool to management
    Scenario("group",   1, 1, 2, -1, TRUE, TRUE), \* Drop a pool while another grows
    Scenario("group",   1, 1, 2, 0, TRUE,  TRUE), \* Shrink and grow require replacement
    Scenario("group",   1, 1, 1, 0, FALSE, TRUE), \* Adding a smaller live pool replaces
    Scenario("group",   1, 0, 1, 1, TRUE,  TRUE), \* An empty reservation cannot grow
    Scenario("group",   1, 0, 1, 1, FALSE, FALSE), \* Reject a pool missing from the type
    Scenario("cluster", 1, 1, 1, 0, TRUE,  TRUE), \* Shrink to zero
    Scenario("cluster", 1, 0, 2, 1, TRUE,  TRUE)  \* Grow an empty pool beside another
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
Sparse == scenario.kind = "cluster" /\ ~scenario.managed /\ scenario.wantGPU > 0
Confirmed == IF "confirmed" \in DOMAIN scenario THEN scenario.confirmed ELSE TRUE
ChecksDispatch == "dispatchRead" \in DOMAIN scenario
Reverses == IF ChecksDispatch THEN scenario.dispatchRead = "reversed" ELSE FALSE
RefusedResend == "refusedGrowth" \in DOMAIN scenario
SafeRefusal == CatalogOutcome(scenario) = "refuse" \/ Reverses \/ MissingPool \/ GroupEmptyRefusal
Matches == remote.cpu = scenario.wantCPU /\ remote.gpu = TargetGPU
Max(a, b) == IF a > b THEN a ELSE b
\* This model covers count-only group changes. The provider sends grown pools only
\* (resource_instance_group.go#retainedPoolChanges), and the fake refuses a size at or
\* below the settled count with 422 (fakeapi/main.go#state.scaleInstanceGroup).
Shrinks == scenario.kind = "group" /\ (remote.cpu > scenario.wantCPU \/ remote.gpu > TargetGPU)

Plan ==
    /\ phase = "plan"
    /\ intent' = CASE CatalogOutcome(scenario) = "refuse" /\ Plant # "skip-catalog" -> "refuse"
                   [] CatalogOutcome(scenario) = "warn" -> "none"
                   [] MetadataOnly -> "metadata"
                   [] remote.state = "absent" -> "create"
                   [] remote.uid = 2 /\ lostOwnership /\ ~DurableReplacement -> "refuse"
                   [] remote.state # "active" -> "none"
                   [] MissingPool -> "refuse"
                   [] ~Sparse /\ Matches -> "none"
                   [] scenario.kind = "group" /\ WantsGPU /\ remote.gpu > TargetGPU /\
                      (Plant # "skip-replacement" \/ remote.cpu >= scenario.wantCPU) -> "delete"
                   [] OTHER -> "scale"
    /\ phase' = CASE CatalogOutcome(scenario) = "warn" -> "plan-only"
                   [] intent' = "refuse" -> "refused"
                   [] intent' = "scale" /\ scenario.kind = "cluster" -> "preflight"
                   [] intent' # "none" -> "send"
                   [] remote.state = "active" -> "commit"
                   [] OTHER -> "observe"
    /\ UNCHANGED <<remote, scenario, late, recovery, written, managed, lostOwnership, answered>>

Preflight ==
    /\ phase = "preflight"
    /\ intent' = IF Sparse /\ Confirmed /\ Matches /\ Plant # "write-adoption" THEN "none" ELSE "scale"
    /\ phase' = CASE intent' = "none" -> "commit"
                  [] intent' = "scale" /\ ChecksDispatch -> "admission"
                  [] OTHER -> "send"
    /\ UNCHANGED <<remote, scenario, late, recovery, written, managed, lostOwnership, answered>>

\* Admission still sees the preflight count. Read again before any write.
Admission ==
    /\ phase = "admission"
    /\ phase' = "reread"
    /\ UNCHANGED <<remote, scenario, intent, late, recovery, written, managed, lostOwnership, answered>>

DispatchRead ==
    /\ phase = "reread"
    /\ LET count == IF scenario.dispatchRead = "reversed" THEN 3 ELSE remote.gpu
           allow == count <= scenario.wantGPU \/ Plant = "ignore-direction"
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
    /\ phase \in {"plan", "preflight", "admission", "reread", "send", "wire", "observe", "commit",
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
NoGrowthPastTarget == RefusedResend => remote.cpu <= scenario.wantCPU
NoWriteAfterCatalogRefusal == CatalogOutcome(scenario) = "refuse" =>
    ~written /\ remote.admissions = 0 /\ remote.deletes = 0
ExistingCreatePlanOnly == CatalogOutcome(scenario) = "warn" =>
    phase \in {"plan", "plan-only"} /\ intent = "none" /\ ~written /\ remote.admissions = 0 /\ remote.deletes = 0
KeptReplacementAnswered == phase = "stopped" /\ intent = "create" /\ remote.uid = 2 /\ ~lostOwnership => answered
NoWriteForMissingPool == MissingPool => ~written
AdoptionWithoutWrites == Sparse /\ Confirmed /\ scenario.gpu = scenario.wantGPU /\
                         scenario.cpu = scenario.wantCPU => ~written
\* A plan for a pool that state doesn't record must still reach apply.
PlanContinues == [][(phase = "plan" /\ Sparse /\ phase' # "stopped")
                    => IF written /\ phase' = "plan"
                       THEN FinishOperation \/ DeliverLate
                       ELSE IF written /\ remote.state = "scaling"
                       THEN phase' = "observe" /\ intent' = "none"
                       ELSE phase' = "preflight"]_vars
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
