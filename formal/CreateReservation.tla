-------------------------- MODULE CreateReservation --------------------------
EXTENDS FiniteSets, Naturals

\* Reservations for derived create IDs (internal/createrun), across a plan, its
\* apply and a second CLI process, for two resource addresses in one state.
\* Reservations live in a directory named for one CLI process. A later run
\* recovers from the token and the platform, never from an earlier run's files.

\* The last five constants name conditions the guarantees depend on. The code
\* meets the first two. FALSE is a control that shows why it has to.
\* SharedProbe: two checks of one released lease don't disturb each other. They
\*   take a shared lock (derived_create_run_slots.go#checkCreateLease).
\* SharedHeld: reading an object in state fills its creating slot, so a create of
\*   that ID stops under any provider alias (derived_create_reservation.go#shareHeldCreateID).
\* LongIdle: a live run in another PID namespace or on another host can wait over
\*   seven days between plan and apply, with no provider holding a lease.
\* TokenReuse: another configuration can use this configuration's token.
\* UserDeletes: someone deletes the reservation directory of a live run.
CONSTANTS Plant, SharedProbe, SharedHeld, LongIdle, TokenReuse, UserDeletes
ASSUME Plant \in {"none", "fresh-id", "adopt-any", "quiet-import", "clean-live",
                  "clean-orphan", "pid-only", "no-slots"}

\* Other assumptions:
\* - Terraform's state lock admits one apply at a time and rejects a stale plan.
\* - Only run 1 is killed or loses an answer, so run 2 is the undisturbed apply.
\* - The platform admits one object per ID, and nothing deletes an object here.
\* - flock works, and the OS drops a lock when its process exits.
\* - A PID, its PID namespace and its start time identify one process.
\* - Every object in state has a create receipt. An imported one has none, and
\*   only the provider process that read it knows its ID.
\* - Reads after a 409 show the object. An unreadable one is an error, not a claim.
Runs == {1, 2}
Addrs == {"a", "b"}
Ids == {"a", "b", "a-fresh", "b-fresh"}
Terminal == {"saved", "held", "unwanted", "refused-duplicate", "refused-foreign",
             "refused-import", "refused-files", "refused-lost", "refused-stale", "stopped"}

\* env fixes the layout of one behavior: whether the runs share a data directory
\* and a host, whether run 2 gets run 1's PID, whether both addresses use one
\* token, whether the configuration gains address "b" only after run 1, and
\* whether the kind carries the token in a tag.
VARIABLES env, cli, prov, lease, dir, aged, cleaning, planSlot, creating,
          object, flight, rows, planRows, reported, lostLive
vars == <<env, cli, prov, lease, dir, aged, cleaning, planSlot, creating,
          object, flight, rows, planRows, reported, lostLive>>

IdOf(r, a) ==
    LET base == IF env.sharedToken THEN "a" ELSE a
    IN IF Plant = "fresh-id" /\ r = 2 THEN (IF base = "a" THEN "a-fresh" ELSE "b-fresh") ELSE base

Vacant == [id \in Ids |-> "none"]
Alive(r) == cli[r] \in {"plan", "gap", "apply"}
Live(r) == Alive(r) \/ lease[r] # "none"

Init ==
    /\ env \in [sameDir : BOOLEAN, sameHost : BOOLEAN, pidReused : BOOLEAN,
                sharedToken : BOOLEAN, addedLater : BOOLEAN, tagged : BOOLEAN]
    /\ (env.addedLater => env.sharedToken)
    /\ (env.pidReused => env.sameHost)
    /\ cli = [r \in Runs |-> "new"]
    /\ prov = [r \in Runs |-> [a \in Addrs |-> "idle"]]
    /\ lease = [r \in Runs |-> "none"]
    /\ dir = [r \in Runs |-> "none"]
    /\ aged = [r \in Runs |-> FALSE]
    /\ cleaning = [r \in Runs |-> FALSE]
    /\ planSlot = [r \in Runs |-> Vacant]
    /\ creating = [r \in Runs |-> Vacant]
    /\ object = [id \in Ids |-> [state |-> "absent", addr |-> "none"]]
    /\ flight = {}
    /\ rows = [a \in Addrs |-> "none"]
    /\ planRows = [r \in Runs |-> rows]
    /\ reported = {}
    /\ lostLive = FALSE

HeldRows == [id \in Ids |-> IF \E a \in Addrs : rows[a] = id THEN CHOOSE a \in Addrs : rows[a] = id ELSE "none"]

\* Open names the directory from the CLI's PID and start time and takes a lease.
\* Plant "pid-only" leaves the start time out, so run 2 joins run 1's directory.
StartPlanBy(r) ==
    /\ cli[r] = "new"
    /\ (r = 2 /\ env.pidReused => ~Alive(1) /\ cli[1] # "new")
    /\ cli' = [cli EXCEPT ![r] = "plan"]
    /\ dir' = [dir EXCEPT ![r] = "present"]
    /\ lease' = [lease EXCEPT ![r] = "plan"]
    /\ planRows' = [planRows EXCEPT ![r] = rows]
    /\ prov' = [prov EXCEPT ![r] = [a \in Addrs |-> CASE rows[a] # "none" -> "held"
                                                    [] r = 1 /\ a = "b" /\ env.addedLater -> "unwanted"
                                                    [] OTHER -> "planning"]]
    \* The plan reads every row before the apply starts, so one step stands for it.
    /\ creating' = IF Plant = "pid-only" /\ r = 2 /\ env.pidReused /\ env.sameDir /\ dir[1] = "present"
                   THEN [creating EXCEPT ![2] = creating[1]]
                   ELSE IF SharedHeld THEN [creating EXCEPT ![r] = HeldRows] ELSE creating
    /\ UNCHANGED <<env, aged, cleaning, planSlot, object, flight, rows, reported, lostLive>>

Files(r) == dir[r] = "present"

\* planDerivedCreateID: ReservePlan under the slot's lock. A held ID only warns
\* here. The refusal one provider can already give at plan isn't modeled.
\* A provider alias can be the first to open the run here or in Probe, so a
\* deleted directory comes back empty. Acquire always finds the run open.
PlanReserveBy(r, a) ==
    LET id == IdOf(r, a) IN
    /\ cli[r] = "plan" /\ prov[r][a] = "planning"
    /\ prov' = [prov EXCEPT ![r][a] =
         CASE planSlot[r][id] = "plan" /\ Plant # "no-slots" -> "refused-duplicate"
           [] OTHER -> "planned"]
    /\ dir' = [dir EXCEPT ![r] = "present"]
    /\ planSlot' = IF prov'[r][a] = "planned"
                   THEN [planSlot EXCEPT ![r][id] = "plan"] ELSE planSlot
    /\ UNCHANGED <<env, cli, lease, aged, cleaning, creating, object, flight, rows,
                   planRows, reported, lostLive>>

\* The plan's providers exit, which frees their lease. A refused plan ends the run.
EndPlanBy(r) ==
    /\ cli[r] = "plan" /\ \A a \in Addrs : prov[r][a] \in Terminal \cup {"planned"}
    /\ cli' = [cli EXCEPT ![r] = IF \A a \in Addrs : prov[r][a] \in {"planned", "held", "unwanted"} THEN "gap" ELSE "done"]
    /\ lease' = [lease EXCEPT ![r] = "none"]
    /\ UNCHANGED <<env, prov, dir, aged, cleaning, planSlot, creating, object, flight, rows,
                   planRows, reported, lostLive>>

\* New providers open the run again, and recreate a directory that's gone.
StartApplyBy(r) ==
    /\ cli[r] = "gap" /\ \A other \in Runs \ {r} : cli[other] # "apply"
    /\ IF rows # planRows[r]
       THEN /\ cli' = [cli EXCEPT ![r] = "done"]
            /\ prov' = [prov EXCEPT ![r] = [a \in Addrs |-> "refused-stale"]]
            /\ UNCHANGED <<lease, dir, aged>>
       ELSE /\ cli' = [cli EXCEPT ![r] = "apply"]
            /\ lease' = [lease EXCEPT ![r] = "apply"]
            /\ dir' = [dir EXCEPT ![r] = "present"]
            /\ aged' = [aged EXCEPT ![r] = FALSE]
            /\ UNCHANGED prov
    /\ UNCHANGED <<env, cleaning, planSlot, creating, object, flight, rows, planRows, reported, lostLive>>

\* ReservePlan finds a slot whose lease was released and locks that lease to
\* learn so. One slot's checks are serialized by the slot's own lock.
ProbeBy(r, a) ==
    LET id == IdOf(r, a) IN
    /\ cli[r] = "apply" /\ prov[r][a] = "planned"
    /\ \A other \in Addrs \ {a} : IdOf(r, other) = id => prov[r][other] # "probing"
    /\ dir' = [dir EXCEPT ![r] = "present"]
    /\ prov' = [prov EXCEPT ![r][a] =
         CASE planSlot[r][id] = "none" \/ Plant = "no-slots" -> "replanned"
           [] planSlot[r][id] = "apply" -> "refused-duplicate"
           [] ~SharedProbe /\ (\E other \in Addrs : prov[r][other] = "probing") -> "refused-duplicate"
           [] OTHER -> "probing"]
    /\ planSlot' = IF prov'[r][a] = "replanned" THEN [planSlot EXCEPT ![r][id] = "apply"] ELSE planSlot
    /\ UNCHANGED <<env, cli, lease, aged, cleaning, creating, object, flight, rows, planRows,
                   reported, lostLive>>

EndProbeBy(r, a) ==
    /\ cli[r] = "apply" /\ prov[r][a] = "probing"
    /\ prov' = [prov EXCEPT ![r][a] = IF Files(r) THEN "replanned" ELSE "refused-files"]
    /\ planSlot' = IF Files(r) THEN [planSlot EXCEPT ![r][IdOf(r, a)] = "apply"] ELSE planSlot
    /\ UNCHANGED <<env, cli, lease, dir, aged, cleaning, creating, object, flight, rows,
                   planRows, reported, lostLive>>

\* scopedCreateKey swaps a vacant creating slot for this create's receipt.
AcquireBy(r, a) ==
    LET id == IdOf(r, a) IN
    /\ cli[r] = "apply" /\ prov[r][a] = "replanned"
    /\ prov' = [prov EXCEPT ![r][a] =
         CASE ~Files(r) -> "refused-files"
           [] creating[r][id] # "none" /\ Plant # "no-slots" -> "refused-duplicate"
           [] OTHER -> "reserved"]
    /\ creating' = IF prov'[r][a] = "reserved" THEN [creating EXCEPT ![r][id] = a] ELSE creating
    /\ UNCHANGED <<env, cli, lease, dir, aged, cleaning, planSlot, object, flight, rows,
                   planRows, reported, lostLive>>

\* What a found object lets this create do: only a kind that carries the token
\* in a tag can prove the object is its own.
Verdict(id) ==
    CASE Plant = "adopt-any" -> "answered"
      [] ~env.tagged -> "refused-import"
      [] object[id].state = "ours" \/ TokenReuse -> "answered"
      [] OTHER -> "refused-foreign"

\* A refusal names the ID to the user and frees the creating slot.
Found(r, a) ==
    LET id == IdOf(r, a) IN
    /\ prov' = [prov EXCEPT ![r][a] = Verdict(id)]
    /\ IF Verdict(id) = "answered"
       THEN UNCHANGED <<creating, reported>>
       ELSE /\ creating' = [creating EXCEPT ![r][id] = "none"]
            /\ reported' = IF Plant = "quiet-import" THEN reported ELSE reported \cup {id}

LookupFirstBy(r, a) ==
    /\ prov[r][a] = "reserved"
    /\ IF object[IdOf(r, a)].state = "absent"
       THEN prov' = [prov EXCEPT ![r][a] = "send"] /\ UNCHANGED <<creating, reported>>
       ELSE Found(r, a)
    /\ UNCHANGED <<env, cli, lease, dir, aged, cleaning, planSlot, object, flight, rows, planRows, lostLive>>

\* The provider can outlive a killed CLI and still send.
SendBy(r, a) ==
    /\ prov[r][a] = "send"
    /\ prov' = [prov EXCEPT ![r][a] = "wire"]
    /\ UNCHANGED <<env, cli, lease, dir, aged, cleaning, planSlot, creating, object, flight,
                   rows, planRows, reported, lostLive>>

Admit(id, a) == [object EXCEPT ![id] = [state |-> "ours", addr |-> a]]

\* The platform admits the POST and answers 201, or answers 409 and the create
\* reads what holds the ID.
AnswerBy(r, a) ==
    LET id == IdOf(r, a) IN
    /\ prov[r][a] = "wire"
    /\ IF object[id].state = "absent"
       THEN /\ object' = Admit(id, a)
            /\ prov' = [prov EXCEPT ![r][a] = "answered"]
            /\ UNCHANGED <<creating, reported>>
       ELSE Found(r, a) /\ UNCHANGED object
    /\ UNCHANGED <<env, cli, lease, dir, aged, cleaning, planSlot, flight, rows, planRows, lostLive>>

\* Terraform saves the row. A dead CLI can't.
SaveBy(r, a) ==
    /\ cli[r] = "apply" /\ prov[r][a] = "answered"
    /\ prov' = [prov EXCEPT ![r][a] = "saved"]
    /\ rows' = [rows EXCEPT ![a] = IdOf(r, a)]
    /\ UNCHANGED <<env, cli, lease, dir, aged, cleaning, planSlot, creating, object, flight,
                   planRows, reported, lostLive>>

EndApplyBy(r) ==
    /\ cli[r] = "apply" /\ \A a \in Addrs : prov[r][a] \in Terminal
    /\ cli' = [cli EXCEPT ![r] = "done"]
    /\ lease' = [lease EXCEPT ![r] = "none"]
    /\ UNCHANGED <<env, prov, dir, aged, cleaning, planSlot, creating, object, flight, rows,
                   planRows, reported, lostLive>>

\* The CLI dies at any step. Its providers keep their lease until they exit.
KillCLI ==
    /\ Alive(1)
    /\ cli' = [cli EXCEPT ![1] = "dead"]
    /\ UNCHANGED <<env, prov, lease, dir, aged, cleaning, planSlot, creating, object, flight,
                   rows, planRows, reported, lostLive>>

\* A provider that exits between its POST and the answer leaves the POST in flight.
ExitProvider ==
    /\ cli[1] = "dead" /\ \E a \in Addrs : prov[1][a] # "stopped"
    /\ flight' = flight \cup {<<1, a>> : a \in {x \in Addrs : prov[1][x] = "wire"}}
    /\ prov' = [prov EXCEPT ![1] = [a \in Addrs |-> "stopped"]]
    /\ lease' = [lease EXCEPT ![1] = "none"]
    /\ UNCHANGED <<env, cli, dir, aged, cleaning, planSlot, creating, object, rows, planRows,
                   reported, lostLive>>

\* The run survives but the answer is lost: the error names the ID, and the
\* creating slot stays because the POST may still land.
LoseAnswerFor(a) ==
    /\ cli[1] = "apply" /\ prov[1][a] = "wire"
    /\ prov' = [prov EXCEPT ![1][a] = "refused-lost"]
    /\ flight' = flight \cup {<<1, a>>}
    /\ reported' = reported \cup {IdOf(1, a)}
    /\ UNCHANGED <<env, cli, lease, dir, aged, cleaning, planSlot, creating, object, rows,
                   planRows, lostLive>>

\* A POST in flight lands at any later time, or never.
LandLate ==
    \E post \in flight : LET id == IdOf(post[1], post[2]) IN
        /\ object' = IF object[id].state = "absent" THEN Admit(id, post[2]) ELSE object
        /\ flight' = flight \ {post}
        /\ UNCHANGED <<env, cli, prov, lease, dir, aged, cleaning, planSlot, creating, rows,
                       planRows, reported, lostLive>>

\* Someone else takes a free ID.
AdmitForeign ==
    /\ object["a"].state = "absent"
    /\ object' = [object EXCEPT !["a"] = [state |-> "foreign", addr |-> "none"]]
    /\ UNCHANGED <<env, cli, prov, lease, dir, aged, cleaning, planSlot, creating, flight,
                   rows, planRows, reported, lostLive>>

\* Seven days without a lease refresh.
AgeBy(r) ==
    /\ Files(r) /\ ~aged[r] /\ ~env.sameHost /\ lease[r] = "none"
    /\ (cli[r] = "gap" => LongIdle)
    /\ aged' = [aged EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<env, cli, prov, lease, dir, cleaning, planSlot, creating, object, flight,
                   rows, planRows, reported, lostLive>>

\* createRunExited: on one host the CLI must be gone, elsewhere the run must be
\* old, and in both cases no lease may be locked. Cleanup runs in Open.
Stale(r) ==
    /\ (lease[r] = "none" \/ Plant = "clean-orphan")
    /\ IF env.sameHost THEN ~Alive(r) \/ Plant = "clean-live" ELSE aged[r]

CheckStaleBy(r) ==
    /\ env.sameDir /\ Files(r) /\ ~cleaning[r] /\ Stale(r)
    /\ \E other \in Runs \ {r} : cli[other] \in {"plan", "apply"}
    /\ cleaning' = [cleaning EXCEPT ![r] = TRUE]
    /\ UNCHANGED <<env, cli, prov, lease, dir, aged, planSlot, creating, object, flight, rows,
                   planRows, reported, lostLive>>

Drop(r) ==
    /\ dir' = [dir EXCEPT ![r] = "removed"]
    /\ planSlot' = [planSlot EXCEPT ![r] = Vacant]
    /\ creating' = [creating EXCEPT ![r] = Vacant]

\* The removal follows the check, so the run can have come back in between.
RemoveStaleBy(r) ==
    /\ cleaning[r] /\ Drop(r)
    /\ cleaning' = [cleaning EXCEPT ![r] = FALSE]
    /\ lostLive' = (lostLive \/ Live(r))
    /\ UNCHANGED <<env, cli, prov, lease, aged, object, flight, rows, planRows, reported>>

DeleteFilesBy(r) ==
    /\ UserDeletes /\ Files(r) /\ Live(r) /\ Drop(r)
    /\ UNCHANGED <<env, cli, prov, lease, aged, cleaning, object, flight, rows, planRows,
                   reported, lostLive>>

RunStep(r) ==
    \/ StartPlanBy(r) \/ EndPlanBy(r) \/ StartApplyBy(r) \/ EndApplyBy(r)
    \/ \E a \in Addrs : \/ PlanReserveBy(r, a) \/ ProbeBy(r, a) \/ EndProbeBy(r, a) \/ AcquireBy(r, a)
                        \/ LookupFirstBy(r, a) \/ SendBy(r, a) \/ AnswerBy(r, a) \/ SaveBy(r, a)

StartPlan == \E r \in Runs : StartPlanBy(r)
EndPlan == \E r \in Runs : EndPlanBy(r)
StartApply == \E r \in Runs : StartApplyBy(r)
EndApply == \E r \in Runs : EndApplyBy(r)
Age == \E r \in Runs : AgeBy(r)
CheckStale == \E r \in Runs : CheckStaleBy(r)
RemoveStale == \E r \in Runs : RemoveStaleBy(r)
DeleteFiles == \E r \in Runs : DeleteFilesBy(r)
PlanReserve == \E r \in Runs, a \in Addrs : PlanReserveBy(r, a)
Probe == \E r \in Runs, a \in Addrs : ProbeBy(r, a)
EndProbe == \E r \in Runs, a \in Addrs : EndProbeBy(r, a)
Acquire == \E r \in Runs, a \in Addrs : AcquireBy(r, a)
LookupFirst == \E r \in Runs, a \in Addrs : LookupFirstBy(r, a)
Send == \E r \in Runs, a \in Addrs : SendBy(r, a)
Answer == \E r \in Runs, a \in Addrs : AnswerBy(r, a)
Save == \E r \in Runs, a \in Addrs : SaveBy(r, a)
LoseAnswer == \E a \in Addrs : LoseAnswerFor(a)

ClientStep ==
    \/ StartPlan \/ PlanReserve \/ EndPlan \/ StartApply \/ Probe \/ EndProbe \/ Acquire
    \/ LookupFirst \/ Send \/ Answer \/ Save \/ EndApply \/ CheckStale \/ RemoveStale

Next == ClientStep \/ KillCLI \/ ExitProvider \/ LoseAnswer \/ LandLate \/ AdmitForeign \/ Age \/ DeleteFiles

Spec == Init /\ [][Next]_vars /\ \A r \in Runs : WF_vars(RunStep(r)) /\ WF_vars(ExitProvider)

TypeOK ==
    /\ \A r \in Runs, a \in Addrs : LET phase == prov[r][a] IN
         phase \in {"idle", "planning", "planned", "probing", "replanned", "reserved", "send",
                    "wire", "answered", "saved", "held", "unwanted", "refused-duplicate",
                    "refused-foreign", "refused-import", "refused-files", "refused-lost",
                    "refused-stale", "stopped"}
    /\ object \in [Ids -> [state : {"absent", "ours", "foreign"}, addr : Addrs \cup {"none"}]]
    /\ cli \in [Runs -> {"new", "plan", "gap", "apply", "done", "dead"}]
    /\ lease \in [Runs -> {"none", "plan", "apply"}]
    /\ dir \in [Runs -> {"none", "present", "removed"}]
    /\ rows \in [Addrs -> Ids \cup {"none"}]

Ours == {id \in Ids : object[id].state = "ours"}

OneObjectPerAddress == \A a \in Addrs : Cardinality({id \in Ours : object[id].addr = a}) <= 1
OneAddressPerObject == rows["a"] = "none" \/ rows["a"] # rows["b"]
NoForeignAdoption == \A a \in Addrs : rows[a] # "none" => rows[a] \in Ours

\* After the undisturbed apply, with run 1 gone, every object is in state or was
\* named to the user. A run 2 that lost its files is not undisturbed. Settled
\* rejects that end, and a further apply can still find the object by its ID.
NoSilentObject ==
    cli[2] = "done" /\ ~Live(1) /\ (\A a \in Addrs : prov[2][a] # "refused-files") /\ (\E a \in Addrs : prov[2][a] \in {"saved", "refused-import", "refused-foreign"})
        => \A id \in Ours : \/ id \in {rows[a] : a \in Addrs} \cup reported
                            \/ \E a \in Addrs : IdOf(2, a) = id /\ prov[2][a] \notin Terminal
NoLiveRunRemoved == ~lostLive
UniqueTokensNotRefused ==
    ~env.sharedToken => \A r \in Runs, a \in Addrs : prov[r][a] # "refused-duplicate"

\* What the undisturbed apply can end with: a row, or a refusal with a cause the
\* user can act on. A stale plan or a shared token is such a cause.
Settled ==
    cli[2] = "done" /\ \A a \in Addrs :
        \/ prov[2][a] \in {"saved", "held", "refused-stale"}
        \/ prov[2][a] \in {"refused-import", "refused-foreign"} /\ IdOf(2, a) \in reported
        \/ prov[2][a] = "refused-duplicate" /\ env.sharedToken
        \/ prov[2][a] = "planned"
NextApplySettles == <>Settled
=============================================================================
