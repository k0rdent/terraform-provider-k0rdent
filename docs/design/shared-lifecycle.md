# Shared lifecycle

This covers the platform behaviors and contract rules behind the shared resource steps in `internal/provider`: scope resolution (`scope.go`), waiting (`wait.go`), state tables and deletes (`settle.go`), busy conflicts (`busy_conflict.go`), converging creates (`create_converge.go`), the create guard (`create_guard.go`), resumed creates (`resume.go`), known values at plan (`plan_known.go`), admission waits (`admit.go`), the instance power action (`action_instance_power.go`), tags (`tags.go`), state history (`state_history.go`), object identity (`own_object.go`), `ssh_access` (`instance_group_ssh_access.go`, `ssh_key_fingerprints.go`) and the replacement guard (`replace_guard.go`).

## Region and project

- Scope lives in its own attributes, never in the id, and is decided in `ModifyPlan` because the schema is built before `Configure` and an attribute modifier can't reach `Meta`.
- A static `RequiresReplace` fires when prior state has no scope, as under `-refresh=false` or older state. `resolveScopeValue` ignores a null prior value instead.
- `setImportedScope` records the scope at import. Without it the resource follows whatever the provider block says later, and `modifyScopePlan` can't see a move.
- `setCreatedScope` runs before the wait. A tainted row with no scope refreshes in the provider's project and is dropped while it still exists.
- `resolveScope` validates both values because state and import ids skip the provider's validators and both become URL segments.
- When the scope planner sees a create or an already-planned replacement, it checks the selected region against the project list. Only entries with the exact project ID and a nonempty region count. The provider rejects a mismatch when those entries agree on a region. An unavailable list, a project with no known region, or conflicting regions leaves the decision to the platform. A plan that keeps the existing object in place skips the lookup because its read already used the project's region.
- The platform's `PROJECT_REGION_MISMATCH` 409 doesn't name the project's region. `regionMismatchTransport` looks it up and hands it to `apiErrorDetail` in `X-Provider-Mismatch-*` headers on the refused response. When the lookup finds no region, `regionMismatchAdvice` points at the project data source with `organization_id` set and not at the project list, which the lookup already read. That read tells two organizations' projects apart, and falls back to the list filtered to the organization for a credential scoped to the project.

## Waiting

- The API answers before the change is done (`createCluster` answers `201` with `state: creating`). Waiting lives in the provider, not the client, because a client waiter collapses a `404` to nil, which in Terraform means destroy and recreate.
- `waitFor` never retries a failed probe. The transport has already retried what can clear, token mints included. A rejected mint spends one of ten per minute, a revoked credential answers the same `401` as an expired one, and a `409` mid-change means something real.
- `waitFor` adds the provider default deadline only when the context has none. The caller may have set the resource's own `timeouts`, which can exceed `operation_timeout`.

### Provisional failures

The contract's ClusterState says `failed` "is not a stop condition for a poller: a watchdog-force-failed cluster may still return to `active` with no user action". So clusters, and a network just after its delete is accepted, return `provisionalFailure`, and `waitFor` reports it only after `ProvisionalFailureWindow`. The window counts from the platform's failure time when it gives one, so a later run past the window reports at once. `failedAtLocally` takes the failure's age from the same answer's `Date` header, so clock skew can't shorten the window. Without a `Date` or a completion time, the window counts from the run's first read. If the takeover of a failed cluster then reaches `timeouts.create`, or no read answered before that, it waits once more for one whole window plus 30 seconds for reads, because no row carries the time to the next apply. That wait polls at least every 15 seconds, so a long `poll_interval` can't skip the end of the window. KubeconfigStatus `failed` is terminal.

## State tables and deletes

- Each kind declares one `stateTable` per wait. A state the contract doesn't name stops the wait at once and is reported by value, so a draft API that adds a state doesn't burn the timeout.
- A delete waits for a `404`. It still reads the state on the way, so a delete the platform refused is reported.
- `startDelete` reads before it sends. An object already `deleting` is waited out, because most kinds answer a second DELETE with `409`. It reads again after a `409` to join a delete left by an earlier destroy, a `502`, a `504` or a lost reply. A read that settles nothing keeps the original refusal.
- `busy` lists the states in which the platform refuses a delete with `CONFLICT_IN_USE` while an operation runs, and which the object leaves by itself. A destroy waits them out. After the first wait `awaitDeletable` uses a longer jittered pause, so it doesn't poll in step with another operation.
- `goingAway` states are left out of lists. Adopting one plans against an object about to be gone, and the next apply would create it again.

## Busy conflicts

Some writes are refused with `409` `CONFLICT_IN_USE` while a resource they depend on is changing, and Terraform can't order around it: two resources that reference a cluster but not each other go out together. A security-group binding moves the VPC to `updating`, so a peering in the same apply is refused.

The retry isn't in the transport because the same reason also covers causes no wait clears, like a peering direction already taken. Only a read of the dependency can tell. So a write is sent again only when the refusal carries a reason in `busyReasons`, a dependency reads a state the contract calls unsettled, and it has since left that state. A dependency that already reads `active` gets one resend, since it may have settled between the refusal and the read, and a second refusal is reported. A dependency that can't be read means the refusal is reported.

Resending is safe: a create names its id and the converging create reads it back first, and the binding and security group update carry the whole desired state, which the contract says a refusal didn't take.

The quota causes on `updateFileStore` answer `CONFLICT_STATE`, so it waits on that too. Quota accounting that moved during the update answers `CONFLICT_VERSION` and isn't resent.

## Admission waits

A cluster's and an instance group's scale, and a file store's delete, are refused while the object is mid-change. A refusal writes nothing, so `awaitAdmitted` in `admit.go` sends the write again until the caller's judge admits it. Each caller judges its own refusals. The endings are shared:

- A timeout after a refusal returns `refusedUntilTimeout` with the last refusal. It isn't `errWaitTimeout`, because nothing is still running.
- A wait that stopped mid-send returns `writeInFlight`, since the platform may have admitted the write.
- An interrupted wait returns its own error, so a Ctrl-C never reads as the platform's last refusal.
- A judge can return a refusal with an error. The refusal is kept, so a `provisionalFailure` that outlasts the timeout reports it.

## Converging creates

[ADR 4](../adr/0004-create-ownership.md) gives the decision. These are the rules `create_converge.go` relies on.

- The contract has no idempotency key, so the id is the retry guard. It comes from the configuration: `id`, or an id derived from `create_token` and the scope. Create checks that derivation again. If either input is unknown during planning, Create derives it after evaluation. With neither input, Create makes up a random id (`newCreateKey`), which is the guard for that one run. A later run can't find an object under it. The made-up id is longer than v0.1.0's, so the search for what v0.1.0 left (`warnLeftovers`) doesn't report it. An apply doesn't know which objects its state holds, and would name every other one made this way.
- Two instances with the same scope, resource kind, and `create_token` derive the same ID. `planOneAddress` records the IDs and UIDs that the plans of one walk keep and create, and refuses the second address. The record is in memory, so it covers one provider configuration. Give each instance its own token, for example with `each.key` or `count.index`.
- Create reads the id before POST (`recoverExisting`). A free name gets the POST. An object being deleted is waited out. Any other object needs a proof (`createKey.proves`): the exact create token in its tag, the derived id for a kind without tags, or its UID in `adopt_uid`. Without one, nothing is sent. The plan reads too and only warns, because `terraform destroy` makes that plan first.
- A `409` says something holds the id, and the same proofs decide. Without a configured token, a kind with tags gets a random one for each create call (`randomTokenPrefix`). It proves only that this call made the object, and no state keeps it. With a durable token, only the platform's answer proves that. Whatever a read finds after a 409, a lost answer or a 504 can be an earlier run's, so it goes through the takeover (`madeEarlier`).
- A `2xx` is taken for the id sent. An answer naming another id is refused, because a later destroy would delete whatever that id names.
- A create that ends without a UID records nothing. A tainted row for an object this state never managed would plan to destroy it. The next apply reads the id again.
- A `504` from the service that names an id in `details[].metadata` means the service stored the object and timed out starting its workflow, so the create is done. That `504` carries no uid, so `namedTimeout` reads it back before the wait. Any other `502` or `504` may have been carried out behind the gateway, so the id is read back.
- A create refused for losing a race made nothing, but can still hold quota for a moment, so `resendAfterRace` pauses before it sends again.
- A PATCH's tags replace the platform's, and the user's tags never carry the token, so `keepCreateToken` puts it back. Without its token, an object can't be found again after a lost state.
- `createFinish` writes the plan to state under the id before the wait, with the scope, any parent and the uid. A failed wait then leaves a row bound to the object, and nothing is deleted. The row is tainted unless the create verified its UID and the wait was interrupted, or timed out under `on_create_timeout = "keep"`. It writes the whole plan, not the id alone, because with `node_pool` null the refresh after `terraform untaint` adopted every pool.

## Taking an object over

`takeOver` finishes an object that an earlier run made. The order matters:

1. It waits for the object to settle.
2. It sends the changes that are still open. The permit before each write reads the object again and compares the UID, the proof and that it's settled.
3. It reads the object once more and compares that read with the configuration. A fixed setting that differs is refused by name (`refuseDifferentSettings`). What the configuration leaves out isn't compared.
4. It saves exactly that read as the row.

Any stop before step 4 returns an error and no row. Terraform taints a row that's saved beside an error, and the next apply would then delete a healthy object. Without a row, it finds the object by the same proof and starts over.

A failed object gets no write at all. The platform accepts a security group change on a cluster whose create failed, then reports it `active`, and nothing shows the failed create any more. If the platform shows that the create is what failed, the object gets a row beside the error. Terraform taints it, and the next plan replaces it. Otherwise there's an error and no row. Per kind, the proof is:

| Kind | What shows a failed create |
| --- | --- |
| Cluster | The recorded execution, or the stages `deploying-cluster` and `bootstrapping-cluster` in the last operation. They only come with `includeStages=true`, and missing stages prove nothing. A takeover that finds no stages also accepts a last operation whose `startedAt` equals the cluster's `createdAt`. The platform writes both with one clock reading, and every later operation starts later. The contract doesn't promise that. If it changes, the takeover replaces nothing |
| Instance group | The execution ID in the create's answer |
| File store | The state `failed`, which a failed resize or delete doesn't leave |
| Subnet | No `cidr`, which only a finished create sets |
| Network, security group, VPC peering | Nothing |

One run can take an object over for a new row and then reach the old row's delete, as with `create_before_destroy`. `takeovers` keeps the UIDs that this process took over, so that delete ends without a request. A takeover counts only once its create has returned a row (`endTakeover`). A create also registers its kind, scope and ID when it starts, because it may still find the object. Until such a create has the object, finds that it takes nothing over or fails, the delete waits, up to its own timeout. If the create fails or the wait runs out, the delete fails and keeps its row, since that row may be the only one with the object. Failing at once would leave two rows after an ordinary apply, and the next refresh can read the old one first and miss the new one. A create never waits for a delete that waits: once it finds an object that's going away, it takes nothing over and the delete goes on. A create that failed keeps counting for the rest of that apply, so a delete that starts later keeps its row too (`failedCreates`). The next apply starts without it. The protocol server registers every create that has an `adopt_uid` before the resource's own code runs (`createRegistry`), and `lookFor` adds the place. A create that hasn't started yet isn't registered, so a delete can still go out before it. A delete that kept its row marks it with `movingKey`. A later plan that deletes such a row while another address keeps or creates the ID is refused, because it can't be sure that the delete comes last. Across runs, `heldRows` counts the rows with one UID, and the delete leaves the object to the row with the later takeover mark. If the delete didn't see the row that keeps its ID, the plan is refused when that row has an older mark. The plan warns when the marks are equal or the row that stays has the newest mark, as it does after a stopped replacement. The refresh leaves the count in private data for a deposed copy, whose delete Terraform plans again without the other rows. A count that only an earlier command saw isn't trusted. That delete fails and keeps the row.

## Create guard

The [replacement guard notes](networking-and-project-resources.md) say why a tainted replacement is warned about, not refused. The rest:

- A cluster's and an instance group's `id` is Required so that a plan to create one can read it first. Terraform plans a tainted replacement with no prior state, where an id made inside Create would be unknown. The platform can't rename either kind, so a change replaces it.
- A missing create token doesn't prove an object came from elsewhere. An import has none, and neither has an object whose tags another client replaced. So the message offers `adopt_uid` beside another `id`.
- A refresh that finds another UID drops the row for every kind (`confirmRead`). Terraform hides a refresh's warnings during a destroy, so that destroy ends without one. `droppedFor` remembers the pair of UIDs, so that the plan in the same process can say why it lists a create (`warnReusedID`). Delete checks the UID again for a row that wasn't refreshed.
- A replacement onto a name that another object has would delete this state's object for a create that's refused. The first plan call, which has the row, reads the new name, warns and leaves a mark with that name in the planned private data. The delete half reads the name again before it sends anything, and fails if an object is there that the configuration may not take over. It isn't an error at plan, because `terraform destroy` makes that plan first. A plain destroy has no mark.
- A replacement whose create makes up its name leaves a mark without a name. The delete half then looks for no occupant, but it still checks what the new object needs, such as its network or share type.
- An interrupted wait retains an accepted create without taint. The provider needs a verified UID. With `on_create_timeout = "keep"`, a timed-out wait does too, on every resource whose create waits. Changing this policy cannot remove an earlier taint.
- A verified UID is the UID in the create's answer, or one from a read back that proves this create made the object. The read back proves it by the token this create call sent. No other read binds a kept row. An object that `create_token` or `adopt_uid` finds goes through the takeover, which keeps no row until it's done.
- A create's own answer is the wait's first evidence. When it already reports `failed` and the wait stops before any read answers, the failure carries into the stop, which takes the failed-read path. An interrupt never keeps that create as unfinished.
- An interrupt during the final read back, after the wait read `active`, keeps the row untainted and unsettled with `state` unset, since only a refresh confirms readiness. A read back that received a failure, teardown or another identity before the interrupt is decided from that answer, as a finished read would decide it, and so is a complete error answer, such as a 403 or 404, that arrived as the run stopped. Another identity is the identity error under every `on_create_timeout`. A cluster with a durable `create_token` records no row, so the next apply takes it over by that token instead of replacing a tainted row. Without one the row holds the verified UID. Only a read back the interrupt actually cut, with nothing adverse received, is kept.
- The warn and error event lookup that explains a cluster create's failure runs inside `timeouts.create` with the create's cancellation. It reads nothing once that context is done.
- Some cluster reads follow an operation that already stopped: the one that records what an upgrade, a scale or a label change reached, the one that looks for a lost group change, and the event lookup for a failure outside a create. The operation may have spent its deadline, so each gets 30 seconds or a minute of its own (`outliveOperation`). Once the run is cancelled, it gets 2 seconds, also when the operation's timeout ran out first. That can lose a record on a slow platform. It's the better trade, because a killed run saves nothing.

## Resuming a create

- Terraform can taint a retained row when create returns an error. An interrupted create with a verified UID, or a timed-out one under `keep`, returns a warning instead, so its row stays untainted and marked unsettled. A takeover that's refused or stopped leaves no new row. Applying while tainted can destroy the object. A replacement can create first or destroy first. A network waits when busy. Only clusters support `on_destroy_busy`. For an accepted cluster with a verified UID, `on_create_timeout = "keep"` reports the last observed lifecycle state, normally `creating`. Use an active-state postcondition to require readiness. An empty plan does not prove readiness. A cancelled cluster or an ordinary update can have an empty plan.
- After untaint, or after a stop that kept the row untainted, a refreshed `creating` row resumes. A row marked unsettled by this build also resumes after `updating` or another unfinished observation. `resume` waits for the same UID under the create timeout without another create. This also finishes an object imported mid-create.
- `planResume` runs in `ModifyPlan` before the no-change check. It marks volatile computed values unknown, then fills them from the confirmed readback. The marker clears on readiness, terminal failure, cancellation, or removal. An unrelated later update doesn't inherit it.
- A marked row that reads `deleting` can't finish its create. The refresh and the plan only warn, since Terraform plans normally before a destroy and an error there would stop the destroy that waits for the same delete. `planCreateTeardown` marks `state` unknown, so the apply reaches `Update`, which refuses without a write. It leaves other computed values known, so no dependent plans a replacement over them.
- An update's error doesn't taint, so a resumed wait that stops again preserves the last confirmed state and marker for the next apply.
- Under `keep`, a cluster's create wait ends early. It keeps a tenth of the time left when the wait began, at most 10s, so it can end shortly before `timeouts.create`. A kept stop spends that reserve reading the bound version and the VPC, so nothing reads past the user's deadline. If either read fails, the create warns and names the fields left for the next refresh. The cap keeps the reserve small against the 3h default. The timeout warning and the stop's error say the wait ended early.
- A kept row records what a refresh projects from the last answer that proved the object, the create's answer, the read back that verified its UID or a read of its wait, without another request. That answer's failure decides a wait stopped before its first read. A cluster's interrupted read back also records its unmanaged pool counts from the wait's `active` read. An immediate refresh-only plan is then empty, except for what needs a read the stop doesn't allow. That's a cluster's version and VPC after an interrupt or a failed reserve read, and an instance group's VPC. It's also a subnet's `ip_version`, which the create must keep as planned, and `state` after an interrupted read back. The acceptance tests name each of these.
- `reportStopped` and `finishCreateWait` each keep their own switch over a stopped wait, so a change to what a resume says can't change what a Create says.

## Planning known values

On an update the framework plans every Computed attribute the configuration leaves out as unknown, so a rename would show a network's state as "known after apply". `plan_known.go` puts back what the apply is certain to return and nothing else. A planned value the apply contradicts fails with "Provider produced inconsistent result after apply", which is worse than an unknown.

- A value that never changes after create takes `UseStateForUnknown`. A value that moves only with named inputs takes `keepUnlessChanged`. Add `whileNull` for a value that can also move with time, such as a window that closes, and `onceSettled` for one the platform fills in while the resource settles, since an object imported mid-create can have a value still to come.
- `planSettledState` plans `state` for an update that starts settled. The platform can take a change up after the wait last looked, so `settledRead` waits and reads again when it finds the resource busy. A plan that left `state` unknown promised nothing and gets the first read.
- The contract derives a security group's `ruleCount` as the ingress list's length plus the egress list's on the same read, so the `ruleCount` modifier plans the new count from the planned lists. A group the platform reported no count for stays unknown.
- A VPC binding's read writes what the platform reports into `security_groups` whenever the list sent wasn't empty, so `attached` plans as the list itself. An empty list means the VPC's default group, which only a read can name.
- `keptGrantStatus` keeps a file store's `consumer_status` only for a settled store whose every consumer has an `active` grant to a single address. A group's grant moves with the group's membership, and an entry that isn't `active` is one the platform is still working on.
- Leaving out `ssh_access` makes the framework mark it unknown, which would plan an update on every run for a group left `failed`. `planNoChangeOverUnreadAttributes` plans no change when unknowns the configuration leaves out are the only difference.

## Instance power action

`action_instance_power.go` makes one logical invocation and never waits. The contract says a 202 is "submitted, not settled" and is the last word the API gives on an action that succeeds, because the hardware controller exposes no power state and no task status to poll. The instance's `state` has `stopping` and `stopped`, and the contract says nothing reaches them yet. A wait would end every success in a timeout. A failure the platform learns of later shows as `last_power_action_error`. The invoke timeout bounds the whole invocation, including transport deferrals, which otherwise wait as long as the platform holds each request open.

A saved action plan carries configuration only. The instance ID encodes the UID. Before each POST, the provider reads the instance again and checks its ID, UID, scope and lifecycle. The reservation, owner and hostname must match the first read of the invocation. If you set `server_slug`, the registered machine name must also match.

The action never dispatches again after acceptance or an ambiguous result. A 429 deferral before acceptance can be retried by transport. The platform's guard claims every action it accepts and keeps the claim when it can't tell whether the dispatch started, so a second invoke can be refused though nothing ran. With the guard off, the platform's dedup is a fixed 60-second bucket, so a repeat isn't reliably dropped either. Only a request that got no answer or a 5xx can have reached the machine (`mayHaveLanded`).

## Tags

[ADR 9](../adr/0009-tags-and-metadata.md) gives the decision. These are the rules `tags.go` relies on.

- A read splits the platform's one map. A key stays out of `tags` when the configuration didn't write it and its value is a default's now, or was inherited at the last read. Without the first test, a resource tag equal to a default is a perpetual diff. Without the second, a default taken out of the provider block plans as a tag the configuration never wrote.
- The defaults are unknown before Configure has run, because empty defaults would plan tags the apply contradicts.
- The framework builds plan modifiers from a schema it asks an unconfigured resource for, so `replaceTagsIfTheyChange` can't reach a `Meta`. It reads `providerDefaults`, which the provider shares with the resources it registers. Terraform runs one provider process per provider configuration, so one set is enough.
- The create token is taken out of every read. A resource whose only tag is the token reads `{}`, and a data source reads null.
- A security group's tags can hold values that aren't strings. `forResource` warns and leaves each one out, because rendering the value would propose a change on every plan. When only such tags remain, a prior value that isn't null stands.
- A VPC peering's tags can be set only when it's created. `planTagsAllAtCreation` takes the merge on a create or a replacement and otherwise holds `tags_all`, because a change to the provider block's defaults shouldn't replace every peering it reaches. The plan warns when the defaults no longer match.
- `tagsChangeReplaces` keeps such a resource when the planned tags, on top of the configured defaults or of the tags inherited at the last read, equal what it holds. The first is a tag moved between `tags` and `default_tags` with the same value. The second is a resource that kept an old default. With the defaults unknown, only the second can be asked.
- `planTagsAllOwned` holds `tags_all` on an object the platform owns, because the platform refuses the write that applying `default_tags` would be.

## State history

`state_history.go` holds each resource's schema version and the steps that migrate stored state. [ADR 5](../adr/0005-terraform-plan-and-state.md) gives the decision.

- The framework upgrades a state only between declared schema versions, and Terraform refuses a state from a newer version than the build knows.
- An added attribute needs no new version. At the same version the framework skips an attribute it doesn't know and reads a missing one as null, so this build and the last release read each other's state. A version raised for an addition alone would stop anyone going back to the last release. So an addition goes in `addedLater` on the newest step.
- A resource's version is the length of its `steps`, so it can't be raised without the step that migrates to it. The snapshot test in `state_history_internal_test.go` fails on any shape change that neither raises it nor is listed in `addedLater`, and its message says what to write.
- A step's `apply` rewrites the stored JSON object and has to know only the version before it. Numbers arrive as `json.Number` so none loses precision.
- Every attribute that leaves the shape is named in the step's `dropped` or `moved`. A rename written as a remove and an add would otherwise pass every test and empty the attribute in every upgraded state.
- `firstVersion` is the version a resource's first release declared. A resource added now starts with `versionDeclared` as its only step and `firstVersion` 1, since no build stored it at version 0.
- `upgrade` drops attributes the current schema doesn't have, as the framework does for a same-version state. Builds from before the first release wrote attributes that have since gone.
- A `moved` block from a former type name lands through `movers`. Only the last segment of the source provider's address is compared, so the move works from any `dev_overrides` namespace. Terraform won't plan while state names a provider it can't resolve, so the route off such a state is `terraform state replace-provider` first, which leaves the old type name under this provider's address. `formerlyNamed` accepts that source too. The move carries private state across, because the old build was this provider.

## Object identity

[ADR 4](../adr/0004-create-ownership.md) gives the decision. These are the rules `own_object.go` relies on.

- An id names an object only while it lives. The contract lets a create take the id of a deleted cluster, instance group, project or security group, and says nothing for the other kinds. A uid is never reused. A row bound to the id alone would refresh into whatever another apply made under it, and a destroy would delete that.
- A webhook subscription's id is the platform's own UUID, so it keeps no uid.
- A create records the uid before any wait, so a row whose wait fails is still bound. An import takes the uid it reads. A takeover records it last.
- v0.1.0 leaves a row with no uid, in its attributes or private data, when a signal reaches it during a change. `legacy_row.go` recovers it for every kind. It reads the object, compares it with everything the row recorded that can't change in place (`legacy_row_match.go`), takes its uid and warns.
- A row is judged only where Core hands over its private data, because a healthy v0.1.0 row has its uid there alone. A refresh does. An update does: it plans the uid as unknown, and the apply compares the object before it writes. Core plans an update again while it applies it, from the private data in state, so a sign from the first plan would be lost.
- The plan of a destroy sees the private data too, and leaves `no_uid` in the planned private data for the delete. Core gives a tainted row's plan and delete none, so without a refresh that delete is refused. The refusal returns no new state, which makes Core keep the row with its private data.
- The state upgrade must not fill anything in. An unrelated `terraform import` upgrades and saves every row, and it would save a uid that nothing confirmed.
- A create of this version that ends without a uid gets `created_without_uid`, so its row doesn't pass for v0.1.0's. Neither does a row with a value for an attribute v0.1.0 lacked, such as `create_token_digest`.
- A row whose uid and private data somebody removed by hand can look the same as v0.1.0's. It's compared and taken with the warning too.
- A random create token starts with `v2-`. v0.1.0's is 32 hex digits alone, so an object this version made can't pass for a v0.1.0 row's.
- A cluster's destroy checks the uid at every read before a cancel or a delete, since those go by id.
- The check rests on a live object keeping its uid. The contract says so for a file store and a security group, and calls the uid the handle to record for the rest. A kind that changed it would drop its rows with the warning and need an import, and nothing would be deleted.

## SSH access

- A group created without `ssh_access` can fail with `INVALID_CONFIGURATION`. The contract calls it optional, so the provider does too, and `missingSSHAccessAdvice` adds the likely cause.
- The platform sorts users by username and keeps each user's key order, so users are a set and keys a list.
- The platform trims keys on store and read, so a key with the newline `file()` keeps reads back changed after the hosts are built. `sshKeyPattern` refuses it at plan.
- An echo without the field, or a user echoed without keys, says nothing: an API that registers keys as credentials returns references instead. `sshAccessState` keeps the prior value, or every refresh would plan a replacement.
- `UseStateForUnknown` matches set elements by position, which swaps users, so `refsByUsername` matches by username.
- Write-only keys are compared by fingerprint. After an import the fingerprints come from the platform and need `credentials.metadata.read`. Without them the plan warns and the apply stops, so nothing is recorded unchecked.
- Terraform drops a replacement whose path planned no change, so `replaceOnChangedKeys` plans the changed users' references unknown.
- A refresh reads each user's fingerprints from the key credentials, and they replace any held (`holdPlatformFingerprints`). A user it can't read keeps what's held. A user with none held is recorded with the reason for the plan to report, and an import also warns, since the import itself succeeds.
- Unchecked keys are a warning at plan and an error at apply, because `terraform destroy` plans first.
- `credentials.metadata.read` has to be bound in the resource's project. The platform applies the built-in `credentials-admin` only at platform or project scope, and passes only compute permissions from an organization binding down to its projects.
- A revoked credential keeps its fingerprint, also while the revocation runs, and the platform's design says a revocation "cannot remove a key from a provisioned host". So a revoked key is compared like any other and only warned about. A replacement would put the same key back.
- Fingerprints are compared without order, since the nodes take a set of keys and the platform's order needn't be the configuration's.

## Replacement guard

- `allow_replace` is read from the configuration being planned, not from state. The plan that makes the change can carry the permission, and removing the line puts the guard back. A null or unknown value refuses.
- It's a stored attribute because write-only attributes need Terraform 1.11 and the provider supports 1.10. It's Optional and not Computed, so adding it to a schema plans no change for an existing configuration.
- `guardReplacement` runs from `ModifyPlan` and asks each attribute's replacement modifiers again with the final planned value (`probeInput.replaces`). The framework collects `RequiresReplace` before `ModifyPlan` and doesn't show which paths it collected. A modifier such as `UseStateForUnknown` can also put the prior value back after `RequiresReplace` said yes to an unknown. Terraform replaces only when the final planned value differs, so trusting the first answer would refuse changes Terraform makes in place.
- The guard also runs on a plan the resource has already failed, so its refusal shows beside the resource's own errors and not only after they're fixed.
- `refusePlatformOwned` stops a plan that would write to an object the platform made: a network or subnet with a `cluster_id`, or a VPC's DEFAULT security group, which reports `owner_kind`. The tenant API answers 409 to any write to one, so without the check an import plans cleanly and fails partway through the apply. An update that sends nothing passes. A destroy isn't refused (ADR 0008). A replacement is refused by its delete half.

## A replacement onto a name that's taken

- A destroy-first replacement deletes before it creates. If the create is then refused, a healthy object is gone for nothing. So the delete half looks under the new name first (`nameView.stops`), and if the create would be refused it fails, sends nothing and keeps the row.
- The delete half gets the old row and no configuration. The plan of the create leaves it a mark in private data (`replacementMark`): the new name, what the plan found there, and why the create can't take that object over.
- Terraform plans a replacement twice, and shows only the errors of the second plan. So the first plan, which has the row, looks under the new name and warns (`warnReplacement`). A tainted row gets one plan without the row, and its warnings are shown.
- No plan refuses it with an error. `terraform destroy` makes a normal plan first, and `replace_triggered_by` brings even that one to the second plan call.
- An object that came or changed after the plan is refused too, also with a matching token. The plan didn't compare its settings, and the next plan does.
- An object that's ours can still differ in a setting that nothing can change, such as a subnet's prefix length. Its takeover is refused, so the plan makes the same comparison (`nameView.takeover`). It leaves out what it doesn't know yet, and an object that's still changing, which doesn't show all of its settings.
- A failed read sends nothing. An object that's being deleted is waited for, as a create does.
- A plain delete clears the mark. It would find one after a refused replacement, since Terraform keeps the private data of a row whose delete failed.
- With `create_before_destroy` the create runs first and is refused by itself, so the delete half doesn't need the mark. Terraform plans that delete again, which clears it.
- An `id` that's unknown at plan leaves no mark. The delete half can't know the name either, so such a replacement still deletes first.
