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

The contract's ClusterState says `failed` "is not a stop condition for a poller: a watchdog-force-failed cluster may still return to `active` with no user action". So clusters, and a network just after its delete is accepted, return `provisionalFailure`, and `waitFor` reports it only after `ProvisionalFailureWindow`. The window counts from the platform's failure time when it gives one, so a later run past the window reports at once. `failedAtLocally` takes the failure's age from the same answer's `Date` header, so clock skew can't shorten the window. KubeconfigStatus `failed` is terminal.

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

- The contract has no idempotency key, so the id is the retry guard. A configured token and scope can derive a known planned ID. Create checks that derivation again. If either input is unknown during planning, Create derives it after evaluation. A random ID is made only in Create because Terraform requires a known planned value to survive the final plan.
- Two instances with the same scope, resource kind, and `create_token` derive the same ID. The provider refuses the second reservation in the same process and reports the resource type and shared ID. Terraform attaches the error to the rejected instance's address. Give each instance its own token, for example with `each.key` or `count.index`.
- A `409` says something holds the id. A kind with tags checks the create token under `createTokenTag`. A configured `create_token` wins. Otherwise every token-bearing create gets a random token. A durable retry reads its ID before POST and confirms the UID and token. An untagged derived ID locates the object but doesn't prove authority to adopt it. The same checks handle a conflict when a concurrent request wins the race. File stores and projects with an explicit `id` require import after state loss.
- A `2xx` is taken for the id sent. An answer naming another id is refused, because a later destroy would delete whatever that id names.
- A create that a read can't settle records a generated id, so Terraform keeps a tainted row and the next run refreshes it. A configured id isn't recorded, because a tainted row for an object this state never managed would plan to destroy it. A retry can recover it only with the original configured `create_token`. Without that token, the next plan gives the import command.
- A `504` from the service that names an id in `details[].metadata` means the service stored the object and timed out starting its workflow, so the create is done. That `504` carries no uid, so `namedTimeout` reads it back before the wait. Any other `502` or `504` may have been carried out behind the gateway, so the id is read back.
- A create refused for losing a race made nothing, but can still hold quota for a moment, so `resendAfterRace` pauses before it sends again.
- A PATCH's tags replace the platform's, and the user's tags never carry the token, so `keepCreateToken` puts it back. A cluster without its token reads as made outside Terraform.
- `createFinish` writes the plan to state under the id before the wait, with the scope, any parent and the uid. A failed wait then leaves a row bound to the object, and nothing is deleted. The row is tainted unless the create verified its UID and the wait was interrupted, or timed out under `on_create_timeout = "keep"`. It writes the whole plan, not the id alone, because with `node_pool` null the refresh after `terraform untaint` adopted every pool.

## Create guard

The [replacement guard notes](networking-and-project-resources.md) say why a tainted replacement is warned about, not refused. The rest:

- A cluster's and an instance group's `id` is Required so that a plan to create one can read it first. Terraform plans a tainted replacement with no prior state, where an id made inside Create would be unknown. The platform can't rename either kind, so a change replaces it.
- A missing create token doesn't prove an object came from elsewhere. An import has none, and neither has an object whose tags an older provider version updated. So `refuse` offers the untaint and the import beside another `id`.
- `warnReusedID` lets a tainted cluster reach destroy when refresh found a different UID. Refresh retains the original row because Core discards refresh warnings during destroy. Delete rechecks the UID and reports the mismatch before dropping the row. A replacement apply plans the create again in a new process, where the guard refuses the taken ID.
- An interrupted wait retains an accepted create without taint. The provider needs a verified UID. With `on_create_timeout = "keep"`, a timed-out wait does too, on every resource whose create waits. Changing this policy cannot remove an earlier taint.
- A verified UID is one of the proofs a finished create already needs: the UID in the create's answer, a read back that proves this create made the object, or a durable `create_token` claim. The read back proves it by the create token, the ID derived from it, or the ID this apply generated, and a cluster's by its create receipt too. No other read binds a kept row.
- A create's own answer is the wait's first evidence. When it already reports `failed` and the wait stops before any read answers, the failure carries into the stop, which takes the failed-read path. An interrupt never keeps that create as unfinished.
- An interrupt during the final read back, after the wait read `active`, keeps the row untainted and unsettled with `state` unset, since only a refresh confirms readiness. A read back that received a failure, teardown or another identity before the interrupt is decided from that answer, as a finished read would decide it, and so is a complete error answer, such as a 403 or 404, that arrived as the run stopped. Another identity is the identity error under every `on_create_timeout`. A cluster with a durable `create_token` records no row, so the next apply claims it by that token instead of replacing a tainted row. Without one the row holds the verified UID. Only a read back the interrupt actually cut, with nothing adverse received, is kept.
- The warn and error event lookup that explains a cluster create's failure runs inside `timeouts.create` with the create's cancellation. It reads nothing once that context is done.

## Resuming a create

- Terraform can taint a retained row when create returns an error. An interrupted create with a verified UID, or a timed-out one under `keep`, returns a warning instead, so its row stays untainted and marked unsettled. A refused claim leaves no new row before transfer. After a possible transfer, check the retained UID and proposed receipt before retrying. Applying while tainted can destroy the object. A replacement can create first or destroy first. A network waits when busy. Only clusters support `on_destroy_busy`. For an accepted cluster with a verified UID, `on_create_timeout = "keep"` reports the last observed lifecycle state, normally `creating`. Use an active-state postcondition to require readiness. An empty plan does not prove readiness. A cancelled cluster or an ordinary update can have an empty plan.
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
- A create records the uid before any wait, so a row whose wait fails is still bound. A row with none recorded takes the first uid it reads. That covers an import, a state from an earlier version, and a create whose answer couldn't be confirmed.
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
- `refusePlatformOwned` stops a plan that would write to an object the platform made: a network or subnet with a `cluster_id`, or a VPC's DEFAULT security group, which reports `owner_kind`. The tenant API answers 409 to any write to one, so without the check an import plans cleanly and fails partway through the apply. An update that sends nothing passes. A destroy isn't refused (ADR 0008).
