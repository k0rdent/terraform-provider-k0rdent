# Cluster resource design

This page lists the platform behaviors and design reasons a contributor needs before changing the cluster resource in `internal/provider/resource_kubernetes_cluster.go` and the `internal/provider/cluster_*.go` files. Each entry is something the code relies on that it can't show by itself.

## Schema

- API fields left out on purpose: `audit_policy` is write-only and never echoed, a configurable `kubernetes_version` is "accepted for backwards compatibility … but ignored", and `health`, `updated_at`, `state_message`, `state_reason`, `runtime` and `next_available_cluster_type_version` move without a user write, so storing them makes refreshes into diffs.
- `node_pool` is Optional and Computed with UseStateForUnknown. Left out, Terraform proposes null, so without it every plan would be an update. Pools the map doesn't name aren't drift-checked.
- `security_groups` is a List, not a Set, because the contract says the order "is significant and preserved end to end". It's Optional and Computed so that leaving it out sends nothing and `[]` detaches every group ("Sending `[]` detaches everything. Omitting the field changes nothing"). Optional without Computed would detach groups the configuration never named.
- `on_destroy_busy`, `on_failed` and `on_create_timeout` are Optional, not Computed, with no default, so a configuration that never mentions them plans no change after a provider upgrade. None is sent.
- `create_token` is write-only provenance, not a credential. The platform compares the tag exactly, so `createTokenNonBlankValidator` never trims it.

## Planning

Terraform rejects an apply whose result differs from a known planned value, so `ModifyPlan` plans moving computed attributes unknown, but only after the no-op check, or an unchanged cluster would plan an update. The order in `ModifyPlan` matters:

- `planNoChangeOverUnreadAttributes` runs before `planTagsAll`, which can plan `tags_all` unknown as a real change.
- `planTagsAll` and `planCreateTokenTag` run before the no-op check, because a `default_tags` change or a stale token tag changes the cluster though its configuration didn't move.
- The no-op check reads `resp.Plan`, not `req.Plan`, because `modifyScopePlan` has just resolved the scope into it.

`node_count` is the total over every pool, named or not, so only a scale or a new ClusterType version moves it.

One plan reads the cluster once. `readPlannedCluster` keeps the answer in the context, so `ModifyPlan` and the replacement guard that runs after it decide from the same read. An apply reads again to prove the cluster's identity before it acts.

## Read

- The contract marks `clusterType` required and also describes it as "Omitted for pre-cutover clusters that predate the ClusterType binding". A read without it keeps the configured value and warns.
- The contract doesn't define how a `clusterType` reference round-trips. `clusterStateFrom` keeps the configured spelling when the returned one is the same binding under either documented reading, and records what the platform said in `cluster_type_resolved`.
- A ClusterType version is a snapshot that never changes, so a cluster still bound to the recorded version keeps the recorded `kubernetes_version` without another read.
- `securityGroups` is required and `[]` when there are none. An omission reads the same way, so the attribute is never null after a read and a configured `[]` matches a cluster with no groups.
- `nodeCount` is optional in the answer. Left out, the provider sums the pools.
- A configured pool the cluster doesn't have stays in state with a warning. The plan then proposes it, and the user sees the API's 422 for an unknown pool id instead of an attribute that vanished.
- The contract requires `state`. A settle wait treats a read without it as settled, because there's nothing to wait on.

## Cluster type references

`clustertyperef.go` compares `cluster_type` values by the binding they name, not as strings. An import adopts the resolved `/versions/{id}` form, so a plain `RequiresReplace` would plan to replace a running cluster nobody changed.

- Two differences still name the same binding: a relative path answered for an absolute URL, and an unversioned reference answered pinned to `/versions/{id}`. The second counts in that direction only, since a pinned version answered with the head has lost its pin.
- A different host is a different binding, a change from https to http included. Only a relative side matches any origin. A reference with a query string or fragment matches nothing, because nothing in the contract produces one.
- `refNamesAnotherBinding` also compares the configuration with `cluster_type_resolved`. An import can store the unversioned spelling while the configuration pins the version it resolved to, and that isn't a replacement.
- The platform's create parses only the path form, so `clusterTypeCreateRef` sends the path of an absolute URL. The contract types the field `uri-reference` and refuses nothing itself, so `clusterTypeRefForm` refuses at plan what the create answers with 422 "clusterType is not a valid ClusterType URI".
- The platform answers 422 at create to a cluster type from another region, so `refuseClusterTypeRegionMove` refuses it at plan.
- An unversioned reference binds the highest-numbered `available` version. An import has no configuration to say which spelling was written, so `importedClusterTypeRef` records the unversioned form while the platform's pin is that version, and keeps any other pin as reported. It takes the current version from the version list, not from the ClusterType's own `versionId`, because the contract says `getClusterType` resolves to the newest row whatever its status, a draft included.

## Create

- Only reads report `nextAvailableClusterTypeVersion`, and mutation bodies carry transient pool counts, so neither is taken from a create's answer.
- A service 504 naming `details[].metadata.clusterId` proves the create persisted.
- A version conflict during create is retried, as the contract says.
- A poll must prove the create token before it supplies a UID the create left out (`cluster_create_outcome.go`).
- `keepDestroySettings` writes the settings a destroy reads from state, such as `on_destroy_busy` and `timeouts`, for a create that got an id and no further. Null would mean `cancel` and the default timeout.

## Update

`admitUpdate` checks for a lower storage ceiling or an unsupported version change before the first write. Later checks can still stop the update. For example, a rename persists if the next read omits a pool and the provider refuses to resize it. The provider doesn't roll back earlier writes.

`writeChanges` sends changes in this order.

1. The metadata PATCH. Its tags replace the platform's, so the create token tag is read back and sent with them. The provider accepts a decoded 200 cluster response or a decoded 202 queued-workflow response. It reports an error if there is a request error or neither response decoded. This PATCH leaves a `failed` cluster `failed`.
2. Security groups, in a PATCH of their own, because the platform answers 422 to `securityGroups` sent with any other field. It answers 202 and moves the cluster to `updating`, so it's waited out before the next step.
3. A storage raise, which is refused while the cluster isn't `active`.
4. The upgrade or a `scaleCluster`. Scaling is a separate operation. The API refuses unchanged counts, unknown pools and a request mixing increases with decreases, so `poolChanges` separates increases from decreases. `scaleEach` sends increases first and waits for them to settle before sending decreases. A second request during a running workflow returns 409. `scaleMayRetry` sends a refused scale again only for the 409s the storage ceiling section lists, and only while the cluster reads `active`, `creating` or `updating`, as an instance group's scale does. On `active` that 409 is quota accounting catching up or an operation that has finished. On `creating` or `updating` it's another operation still running, such as a scale an interrupted apply sent, so the wait lets it settle before the resend, and a plain recovery apply finishes instead of failing. On a `failed` cluster, or with another reason such as `QUOTA_EXCEEDED`, it's final.

An update that sends nothing doesn't wait, unless the plan promised to finish a pending create, which runs under the create's timeout. A changed `on_destroy_busy` never waits, because switching to `cancel` mustn't wait out the operation it would cancel. `planOverPrior` fills only the attributes the plan left unknown, since Terraform requires every known planned value back.

A scale-up can time out or be cancelled after some nodes join. The cluster can return to `active` with the nodes it kept. `addObservedScaleOutcomeError` checks the operation's execution ID so a later operation's failure doesn't count against this resize. When the failed or cancelled scale matches, the provider reports the observed and requested counts and records the observed counts in state.

## Upgrades

A `cluster_type` naming another version of the same ClusterType is upgraded in place and never replaced (`clusterTypeVersionGuard`), since a replacement would destroy the cluster to change its version. `fake-api-behavior.md` lists the platform's `upgradeCluster` rules.

- A version change that can't be made is a warning at plan and an error at apply (`refuseVersionChange`). A plan error would also stop `terraform destroy`, which plans a refresh first. Without a client the plan can't read the version list and leaves the route check to the apply.
- The platform resolves the next available version without regard to Kubernetes and then refuses a target that has no Kubernetes configuration. It doesn't skip that version, so `route` reports that nothing past it is reachable.
- The platform checks a scale against the version the cluster is on and an upgrade against the version it moves to, both on the settled counts. So `schedulePools` sends each pool's scale at the earliest version where the new count fits that version and every later one, and a pool that doesn't change must fit every step.
- Each `upgradeCluster` call names its version, so a version published mid-chain can't redirect it. Every pass sets state from a fresh read, so a failure part way leaves state at the version the cluster reached.
- The plan sets `kubernetes_version` to the one the route ends on. That's safe because a failed step ends the apply in an error, and Terraform doesn't hold an errored apply to the plan.
- A busy cluster refuses an upgrade with a 409, so `afterRefusedUpgrade` goes by the cluster's state, not the reason. While it reads `creating` or `updating` the upgrade waits, then plans the step again from a fresh read, because the other operation may have moved the version. A cluster that already reads `active` is sent the step once more, once. `failed`, `deleting` and a `PROJECT_REGION_MISMATCH` 409 are final.

## Storage ceiling

`storage.ceilingGiB` counts against the `storage_gib` quota and can be raised but never lowered (422). `neverLowered` stops the plan instead of replacing the cluster, which would destroy its workloads over a quota number. While the cluster or its quota accounting settles, the platform can return a 409 with no reason (API v1.3), or `CONFLICT_STATE` or `CONFLICT_VERSION` (API v1.4). The contract says these refusals "can be retried shortly". `raiseStorage` waits before retrying and limits the raise to three attempts including the first. Every other refusal is final.

## SSH access

`Cluster` doesn't carry `sshAccess`. It's read from `listClusterSshAccess`, which not every deployment serves. A 404 can mean the router lacks the route or deletion raced the read. A 405 or 501 indicates the read is unsupported. These responses preserve the prior users without a warning. The provider checks the status even when the body cannot be decoded, so a router's 404 still takes that path. Other read errors preserve the prior users and add a warning.

The contract makes the users immutable after create ("cannot be changed or removed from a running cluster"), so a change replaces the cluster, but only when the private `ssh_access_recorded` flag says state matches the nodes. Without it, as after an import where the path is missing, a change is recorded in place with a warning. Null and `[]` are the same, and so are users the platform released at teardown and none.

## Create token tag

A cluster made before `create_token` was configured carries a per-call token in its tag, and adopt-only recovery would refuse it as made elsewhere. When the configured token differs, the plan writes it with the tags. The read keeps only a digest of the platform's token in private state, for the UID the row holds, so private state holds no more of the token than state does. The tag is the provider's, not the user's, so a read leaves it out of `tags`.

## Failed clusters

`failed` isn't final (see `shared-lifecycle.md`), so a plan over a `failed` cluster warns with the platform's reason and plans an update that waits for it. Without that update, `terraform apply` would exit 0 with "No changes" on a cluster that doesn't work. The plan warns and never errors, because `terraform destroy` plans first.

Reason `CANCELLED` is final and plans nothing, because the tenant asked for that stop. `on_failed = "keep"` plans nothing either. Every other reason is waited on, and so is a `failed` with no reason. A confirmed failed create is the exception in an ordinary recovery plan. Outside an adopt-only plan, with a known `on_failed` other than `keep`, the plan replaces it when the recorded create evidence still matches the same UID, create execution and completion time. Missing or changed evidence keeps the wait path. The reason and the message move without a write, so the read keeps them in private state, not in attributes.

A cluster can report `active` while an operation is still running. The provider
checks both the cluster UID and the original create execution ID before it
accepts `active` with operation status `succeeded` as evidence of success.
It keeps the ownership information and clears the pending execution, including
legacy records that could restore it on refresh. A later failure for that
execution cannot authorize automatic replacement.

## Destroy

The platform deletes a cluster only from `active` or `failed`, and its 409 names `cancelCluster`. `on_destroy_busy` defaults to cancel, because a destroy that waits never ends on a wedged cluster. It's read from state, so a change takes effect once an apply records it.

- `warnOnBusyDestroy` reads state from the last refresh, so it can't see an operation started since, or a tainted replacement, which plans with a null prior state.
- A destroy that stopped waiting leaves the cluster `deleting`, and another DELETE is a 409, so `preread` waits that out first. With a held UID, the read also tells this cluster from another made under the id.
- Transport deferral retries 429 and 503 separately. After a 502, 504 or a dropped connection, `confirmUnanswered` reads the cluster and resends only when the same settled UID remains. The cluster-specific `maxDeleteAsks = 3` bound covers these asks.
- `maxDeleteAsks` doesn't count an ask after a wait, since another run can start an operation in the gap.
- The platform cancels only the operation named by execution id, and refuses a stale id with a 409, so `cancelOperation` cancels the current one once. A cancel without an id is a 400.
- An accepted cancel can lose the race and settle `active`, so `cancelEnd` reads the result from the operation and every ending is a warning.
- A cancelled create or upgrade leaves the cluster `failed`. From API v1.3.1, a scale cancelled before it changes the cluster can settle `active` with the old node counts. `settledAfterCancel` accepts either state so a destroy can request deletion once the operation settles.
- The delete wait ends on a 404. `deleted` keeps waiting, because the contract calls it "a short-lived tombstone" and says "clients should treat a subsequent 404 as the canonical end state".
- The cancel action stops only the operation it was asked about (`cancelStepFor`). Unlike a destroy, it doesn't chase one that started since. A delete in flight has no cancel.

## Cancel action

No plan or apply cancels an operation outside a destroy, because that would stop something the user asked for. `action_cluster_cancel_operation.go` runs only when a configuration invokes it or binds it with `action_trigger`.

- The cancel answers 202 while the run is still winding down and 200 when the cancel had already settled. `settle` waits out either.
- A 409 to the cancel doesn't say whether the operation finished, a delete started or another operation began, so `cancel` reads the cluster again to tell which.
- Only a request that got no answer or a 5xx can have changed anything (`mayHaveLanded`). Every other refusal says nothing was cancelled.
- A run that finds nothing to cancel succeeds, because no operation running is what the action is for, and warns, because a cancel was asked for and none was sent.

## Kubeconfig

[ADR 7](../adr/0007-sensitive-value-boundaries.md) covers why the credential is an ephemeral resource and how the relay works. `ephemeral_cluster_kubeconfig.go` has no `Renew` on purpose. Terraform's renewal extends a lease on the value it already handed out, and `RenewResponse` carries no new result, so a new token could never reach a provider configured from the old one. `relay` covers that case.

## Waits

Nothing is undone when a wait fails, so the operation keeps running. Only a destroy and the cancel action stop it. `explainWait` adds the event log's warnings for a `failed` cluster, its last line for a timeout, and the execution id.

`listClusterRuntimeEvents` answers oldest first, so `runtimeEvents` follows the cursor to the end, for at most ten pages of 500, the contract's largest page, and quotes the last five warnings and errors. It names no operation, so the platform answers for the current or last one, which is the one that failed. `events` is required and `[]` when there are none, so a 200 without it is an error. Read as an empty log, it would say the platform recorded nothing wrong. An empty page carries no cursor, so `eventFollower.poll` keeps the old one. Every string the platform sent goes through `oneLine`, so a message can't pass for a line of its own or act on the terminal. A log read that fails never changes the wait's result.

The platform issues a kubeconfig once, on the settle that makes the cluster `active`, within thirty seconds, and drops a failed issue until the next lifecycle change. So a long wait on an `active` cluster isn't issuance (`kubeconfigOutlookFor`).
