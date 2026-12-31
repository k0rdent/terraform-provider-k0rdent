---
page_title: "Release notes"
subcategory: "Releases"
description: |-
  Read the changes in each provider release and the upcoming version.
---

# Release notes

## [Unreleased]

No changes yet.

## 0.2.0 (December 31, 2026)

BREAKING CHANGES:
* provider: The first plan after the upgrade can replace a failed object that v0.1.0 left alone. This applies to a file store, a subnet of your own without a `cidr`, and a cluster whose create failed or was cancelled. `allow_replace` isn't needed. An apply over a `failed` network, VPC peering, instance group or other subnet now fails, also if it changes nothing. v0.1.0 could record an edit and exit without an error. Before you upgrade, look for `failed` objects in each workspace, and set `on_failed = "keep"` for a cluster that has to stay. No setting keeps a failed file store or such a subnet. See [upgrade steps for failed objects](upgrade-to-0-2.md#steps-for-failed-objects).

* resource/k0rdent_project: Refuse to delete a project with tenant objects or unverified holdings. Set `delete_nonempty_projects = true` or `K0RDENT_DELETE_NONEMPTY_PROJECTS=true` to submit the delete. API v1.3.2 requires registered file stores to be fully removed first. Remaining objects can count against quota and reappear if you recreate the same project ID.

NOTES:
* provider: Before you go back to v0.1.0, run `terraform apply -refresh-only` with v0.2.0. v0.1.0 has no check for an entry that `adopt_only` saved without a cluster. v0.1.0 could manage an unrelated cluster with the same ID. See [how to roll back](upgrade-to-1-0.md#roll-back-to-v010-with-create-tokens).

* provider: Require TLS 1.2 or later for platform API and cluster relay connections. The provider rejects server certificates with RSA keys below 2048 bits or ECDSA keys below 256 bits.
* provider: Warn when a platform API operation advertises a deprecation or sunset date in its HTTP response.
* provider: Document version constraints before 1.0. Publish the [0.2 upgrade guide](upgrade-to-0-2.md), examples, support information, and release verification on the registries.
* provider: Check the live object's UID before each write, delete, and write retry. If the UID has changed, skip the write or delete.
* provider: Target API v1.3.3 and build the client from its OpenAPI specification. Source builds require Go 1.26.12 or later. The [support matrix](support-matrix.md) lists the pinned API, the tested Terraform and OpenTofu versions, and the signed release checks on a local stack and on hardware. Release tests cover API v1.3.3 only.
* data-source/k0rdent_cluster_kubeconfig: Deprecated. API 1.4 removes kubeconfig records, and provider v1.0.0 removes this data source. Read `raw` from the `k0rdent_cluster_kubeconfig` ephemeral resource and use the cluster's `state` to check readiness.
* action/k0rdent_cluster_cancel_operation: Check that the same cluster still runs the same execution before retrying a cancel. On API v1.3.1, cancelling a scale can leave the cluster `active` at its old size or with any nodes that already joined. Cancelling a create or upgrade leaves the cluster `failed`.

FEATURES:

* New Action: `k0rdent_instance_power`
* New Data Source: `k0rdent_kubernetes_clusters`
* New Data Source: `k0rdent_webhook_deliveries`
* resource/k0rdent_kubernetes_cluster: Add `adopt_only` to recover a cluster for destroy without an import. If there's no state entry and the provider can verify ownership, apply records the cluster without changing it. The cluster can be active, failed, or still creating. The [recovery module](import.md#recover-a-cluster-after-a-lost-runner) supports unattended teardown.

ENHANCEMENTS:

* provider: Recovery commands that name a resource address include a Windows cmd.exe form.
* data-source/k0rdent_cluster_type_version: Add `allow_unavailable` to warn and return null details when the version cannot be read. Use `self_link` to require a successful read on plan and apply while allowing destroy.
* provider: Add `adopt_uid` to recover objects after state loss without import. It works on every resource except `k0rdent_vpc_security_groups`. If the object already exists, verify its UID and confirm no other configuration or workspace manages it before adding the line from the error. If replanning at apply refuses the new address, a later delete under the same provider configuration keeps the old entry and sends no request. See [recovering a create](import.md#recover-a-create-after-a-lost-runner).
* provider: Add `on_create_timeout = "keep"` to clusters, instance groups, networks, subnets, security groups, VPC peerings, and file stores. It keeps a timed-out create in state without taint, and the next apply waits for the same object. The default stays `taint`.
* provider: List objects that an interrupted v0.1.0 create may have left with a generated ID. Include the `id` and `adopt_uid` lines for recovering networks, subnets, security groups, file stores, and projects.
* resource/k0rdent_kubernetes_cluster: Replace a cluster whose create failed or was cancelled with the next normal plan, unless `on_failed` is `keep`. The provider requires evidence that cluster creation failed or was cancelled. Without it, apply fails with recovery instructions. After a lost state, the apply that finds such a cluster records it and fails, and the next plan replaces it. With `create_before_destroy`, remove that setting first.
* provider: Warn when the ID is in use and list the changes a takeover would make. A replacement plan lists removals after the target settles. If the object carries a generated token, the diagnostic gives its `adopt_uid` line.
* resource/k0rdent_security_group: List the rules a takeover would change or remove. Apply stops before writing if a fresh read finds changed rules, a port range remains unknown, or a replacement rule leaves out the old rule's port range or name. You can add a broader rule alongside the old rule.
* resource/k0rdent_file_store: List the consumers a takeover removes. Apply stops before writing if a matching consumer leaves out its mount path or network selector.
* resource/k0rdent_kubernetes_cluster: List tags, node pool labels, and taints a takeover removes. If you omit `ssh_access`, the plan lists the usernames it keeps. Keep omitted SSH display names and sudo settings. If the platform omits SSH users and state has no record of creating them, removing sudo or a display name changes only state.
* resource/k0rdent_subnet: Keep omitted gateway and text settings during takeover.
* resource/k0rdent_network: Keep omitted EVPN DHCP settings during takeover.
* resource/k0rdent_network and resource/k0rdent_security_group: List tags a takeover removes. Record retained tags alongside `default_tags`. Apply asks for a new plan if a late takeover finds extra tags.
* provider: Plans for managed objects still show changes to omitted settings. Set `allow_replace = true` before applying an omission that requires replacement.
* provider: Read `uid` on instance groups, networks, subnets, security groups, VPC peerings, file stores, projects, and VPC security group bindings. The instance group data source reads it too.
* resource/k0rdent_kubernetes_cluster: Read the cluster's `uid`, `api_endpoint`, and `cluster_ca_certificate` when the platform reports those values. The data source reads the same values.
* resource/k0rdent_kubernetes_cluster: Set `node_pool.labels` and `node_pool.taints` at create and update them in place. Leave them out at create to use platform defaults. Removing a configured taint removes it from the pool. The ClusterType template controls when running nodes see the change. `node_pool.effective_taints` lists all taints, including ClusterType defaults. Requires API v1.3.2 or later.
* resource/k0rdent_kubernetes_cluster: Fail an apply, and name the pool, when the platform accepts a scale but the pool never grows. State keeps the platform's count, so the next plan shows the growth again. Growing a pool from zero needs a platform with API v1.3.2 or later.
* resource/k0rdent_kubernetes_cluster: Add the computed `takeover_shrink` attribute. During takeover, the provider removes nodes only if the plan showed the reduction. The warning lists each affected pool and its old and new node counts.
* resource/k0rdent_instance_group: Set `release_instances` to release named hosts when reducing a pool's count. After a lost answer, an interrupted apply, or a failed release, apply again. The provider waits for an operation that's still running, then sends only what's left.
* provider: Networks, security groups, subnets, VPC peerings, file stores, and projects take an optional write-only `create_token`. Without an `id`, they derive a repeatable ID from it. After state loss, retry with the same token, scope, and parent so the provider can find and record the object. With `create_before_destroy`, use a fresh token to replace a resource whose ID was derived this way.
* resource/k0rdent_instance_group: Finish a scale that added only some of its hosts when you apply again. The provider resets the pool's desired size to its current host count before retrying the increase.
* data-source/k0rdent_instance: Expose the platform's hardware inventory and `last_power_action_error`, the reported reason the latest machine power operation failed. The plural data source exposes both too.
* resource/k0rdent_webhook_subscription: Read `disabled_at` when the platform turns off a subscription after delivery failures. The singular and plural data sources also expose it.
* resource/k0rdent_webhook_subscription: Warn at plan if an active subscription matches the URL and event types. A fresh create can duplicate it. Before a delete-first replacement, apply checks the planned URL and event types and keeps the old subscription if the destination is in use. Verify ownership before using the warning's `adopt_uid` line. Apply rotates the signing secret to `secret_wo`. A retry after apply stops before saving state can rotate it again. If the platform disables the subscription during rotation, apply stops before saving it. The error gives import and destroy commands. See [taking over a webhook subscription](import.md#take-over-a-webhook-subscription).
* resource/k0rdent_security_group: Warn when a plan would create a group with no rules or remove the last rule, and when a rule permits all protocols from any source to any destination.
* ephemeral-resource/k0rdent_cluster_kubeconfig: Add an opt-in local relay that renews the platform token during the run.

BUG FIXES:
* provider: Refuse a plan that exchanges the IDs of existing resources, which could delete an object that the configuration keeps

* provider: Look for the object if the create response is lost or unreadable, or if apply is cancelled before the provider can confirm the result. Record it if this create made it. An HTTP 5xx can leave the outcome unknown if the response came from a gateway. Before, an accepted create could stay out of state and the next apply could create a second file store or project.
* resource/k0rdent_webhook_subscription: If matching subscriptions appear after a create with an unknown outcome, the error lists the matches. It gives an `adopt_uid` line for each match and steps to verify which subscription to take over.
* resource/k0rdent_vpc_security_groups: Read back the binding after a write with an unknown outcome. If the VPC changes and the provider can't confirm whether the platform accepted the request, the error reports that uncertainty.
* provider: Keep the old object if a replacement needs a missing dependency, such as a subnet's `network` or a cluster's `cluster_type`. Before, apply could delete it before the replacement failed to create. The provider can wait briefly for another resource to create the dependency in the same apply. Plans warn about inputs that resolve at apply, including a changed `create_token` that supplies the new ID. A changed `id` held by another object makes apply fail before deletion.
* resource/k0rdent_vpc_peering: Warn when a plan can't check `remote_vpc` until apply or when another resource could create the missing remote VPC. Apply checks that VPC before deleting the old peering.
* provider: Recheck a failed object before replacing it. If it recovers between the plan and apply, the provider can stop the replacement delete. If an interrupted `create_before_destroy` took over the same object, the provider keeps the object when a later plan removes the older copy left in state.
* provider: Refuse a replacement that destroys first and would drop an imported platform-owned object from state to create another one. A plan with `create_before_destroy` can still do this and warns when it can detect the risk.
* provider: Destroy can wait for deletion of an unfinished create. A repeated apply can resume a kept create with the last verified UID and reports if the object is being deleted. Imports warn about missing scope only when the resource configuration needs `region` or `project`.
* resource/k0rdent_kubernetes_cluster, resource/k0rdent_network, and resource/k0rdent_security_group: Refresh can show changes made outside Terraform when the UID still matches and the platform has lost the create token tag.
* resource/k0rdent_network and resource/k0rdent_security_group: Before replacing a tainted resource, check that the live object still carries its recorded token.
* provider: Keep an object in state when a cancelled pipeline sends SIGTERM to the whole process group during its create. The next apply takes the object over instead of failing because it already exists.
* provider: Cancel reads and plans that start as Ctrl-C interrupts the run. Previously, the run could retry for minutes and then report a token endpoint error.
* provider: Retry token requests after a 502, 503, 504, dropped connection, timeout, or incomplete answer. Before, one of these during create could fail it and taint the object. The 429 advice says each provider block that calls the API asks for its own token. A request can continue when another operation cancels its token request or stops waiting for a shared subscription lookup.
* provider: Refresh a rejected cached access token and retry a read once after a 401. A write returns its 401.
* provider: Refuse a plan that would put one object at two addresses of a provider configuration. Removing either address would delete the object for both.
* provider: Stop retrying a request at the operation's deadline or after 5m. Reject platform API responses larger than 32MiB.
* provider: Keep polling through HTTP 5xx responses until the create deadline. If a read ends the create with an error, follow its `terraform untaint` steps before applying again to avoid replacement.
* provider: Include `terraform destroy -refresh=false` in the plan errors that also stop a plain `terraform destroy`, such as a `region` that isn't the project's. A failed kubeconfig read gives the same command when deletion can proceed without the kubeconfig.
* provider: Warn if a plan skipped a lookup for lack of an access token. On Linux, identified standalone `terraform plan` and `tofu plan` commands share up to 6m per provider block to sign in for lookups. Apply keeps its normal sign-in retries, including during replanning.
* provider: Reject endpoints that contain `@` in `endpoint` or `K0RDENT_ENDPOINT` to prevent embedded usernames or passwords. Omit the rejected endpoint from the error.
* resource/k0rdent_kubernetes_cluster: Add the computed `create_token_digest`, a digest of the create token that the cluster carries. After an upgrade, a refresh fills it.
* resource/k0rdent_kubernetes_cluster: Write the new `create_token` in the same apply if the cluster recovers from `failed`. If it stays `failed`, the error gives the platform's reason and the next step.
* provider: Recover a missing UID after a cancelled v0.1.0 change. During the next plan, apply, or destroy, a refresh compares the live object with the saved fields. If they match, the provider can record the live UID and warn without an import. A match doesn't rule out a replacement with the same settings. The [0.2 upgrade guide](upgrade-to-0-2.md#recover-a-missing-uid-after-an-interrupted-v010-change) explains what it checks.
* resource/k0rdent_kubernetes_cluster: Warn when `create_token` is set and a plan with `-refresh=false` over v0.1.0 state can't tell whether the cluster holds it.
* provider: Reject private keys supplied as public keys in `ssh_access` or `ssh_public_keys_wo` and omit the rejected key from the diagnostic. Keep SSH keys out of `ssh_access` paths in trace logs.
* provider: Reject null values in `tags` or `default_tags` at plan and name the key. Before, apply could fail with a conversion error.
* resource/k0rdent_kubernetes_cluster: Report failed or cancelled scales even if the cluster returns to `active`. Record live counts, including partial progress when the final scale after an upgrade fails. Retry failed reads and keep the last count for pools the platform omits. If waiting ends with a failed cluster, apply reports the platform's failure reason. Stop waiting once cancellation is confirmed. When changing two pools, reach the requested larger count before shrinking the other. If another operation overtakes the scale, verify counts before reporting success. Previously, state could keep old counts or report unverified success.
* resource/k0rdent_kubernetes_cluster: Skip an upgrade already at its target when retrying a saved plan. Replan if the version or pool counts changed. Versions of the same ClusterType can upgrade in place across URL origins. Before a combined upgrade and scale, check each scale against the recorded pool count. When growing and shrinking different pools, grow first where version bounds allow.
* resource/k0rdent_kubernetes_cluster: Wait for an interrupted apply's operation to finish before changing other settings. Before, the first retry could fail if that operation was still running. If the failure time is missing during takeover, the provider can wait once for up to 2m30s more. Apply waits for a cluster still creating even if the current edit sends no request.
* resource/k0rdent_kubernetes_cluster: Keep an unchanged version pin after the platform moves the cluster to a later version of the same ClusterType, and warn about the observed version.
* resource/k0rdent_kubernetes_cluster: Retry Terraform's failed `security_groups` change unless `on_failed` is `keep` or the change was cancelled. If state has no record of the change, apply sends no groups and gives the API request to finish it. Send it only if the group change caused the failure. A refusal on a kept cluster names the edit to undo.
* resource/k0rdent_kubernetes_cluster: Fix `terraform destroy` being refused while the configuration lowers `storage_ceiling_gib`. The plan now warns, and the apply refuses the change before it sends anything.
* resource/k0rdent_kubernetes_cluster: Wait up to 6h30m for an update by default, up from 2h. The platform allows up to 6h for an upgrade. Set `operation_timeout` or `timeouts.update` to override the default.
* resource/k0rdent_kubernetes_cluster: Reduce the cancellation delay when the platform stops responding during a version upgrade or after a failed operation. A long delay can let the pipeline kill the run before Terraform saves state.
* resource/k0rdent_kubernetes_cluster: Warn at plan if a new cluster's `cluster_type` version is missing, a draft, or deprecated. The platform would refuse the create. If the provider can't read the versions or node counts needed for an upgrade, it warns at plan and checks again before changing the cluster. A disallowed upgrade also warns at plan so destroy can proceed. The GPU pipeline example can destroy a cluster when the provider can't read the pinned version.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Reject invalid or cross-region `cluster_type` references at plan time. Send the path when the configuration uses a full URL.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Warn at plan if apply will refuse an edit in place, such as a node count the ClusterType doesn't allow. Terraform can delete a dependent before that refusal. The provider reports when a cancelled delete may already have reached the platform. If apply can't read the pool bounds for a resize alongside other edits, it stops before sending any changes.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Continue polling for up to 60s after an HTTP 403 response with no reason.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Retry a create for up to 1m if the platform still counts an object deleted in the same apply against quota. Before, the apply failed. A cluster create can also wait for room on a control plane host. This also helps if a retry is refused after a lost answer. The provider keeps a new cluster or instance group that changes from `active` to `updating` as the create finishes. The next apply can wait for the same object.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Retry a create refused with `CONFLICT_VERSION` while the ID is still free. A cluster scale or storage increase waits out `CONFLICT_STATE` or `CONFLICT_VERSION`. An instance group scale waits out `CONFLICT_STATE` or `CONFLICT_IN_USE` when they indicate a busy group. Destroy waits for a running scale before deleting an instance group. Cluster and instance group deletes also retry a temporary refusal while the platform settles.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Wait for the VPC when the bound ClusterType version declares one. Keep the VPC ID in state during teardown so destroy can resume after the VPC is gone.
* resource/k0rdent_instance_group: On API v1.3.3, supply `ssh_access` if the machines need SSH access set up. For the demo, set `host_ssh_public_key` if any node pool uses a machine type with `infrastructureProvider: nico`. A create refused for missing SSH access points to `ssh_access`.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Prevent the error "Provider produced inconsistent result after apply" during creation when `sudo` or `display_name` in `ssh_access` is empty. When SSH access has no changes, the first refresh after creating an instance group no longer makes a refresh-only plan exit 2.
* resource/k0rdent_instance_group: Manage only configured `node_pool` entries. Omit a pool to stop managing it, or add an existing pool to scale it in place. Before, a create could provision unconfigured pools and then fail. Apply rejects a resize of a missing pool before sending a request. After a failed scale, record the live counts. If the plan detects invalid pool counts for replacing a failed or tainted group, apply keeps the group and state. `terraform destroy` can still remove it.
* resource/k0rdent_file_store: Lower `capacity_gib` in place. The plan warns about the decrease and shows both sizes in `planned_capacity_decrease`. Apply refuses a decrease the plan didn't show. If the platform hasn't measured how much the store holds, it may accept any smaller size. Check what the store holds before you apply.
* resource/k0rdent_file_store: Allow updates after failed expansion or consumer removal, and destroy after failed removal. Destroy retries detaching consumers while capacity settles. Plans warn about consumers marked `GROUP_NO_LONGER_GRANTABLE`. Apply refuses in-place changes unless you remove those entries. Remove them before forcing a replacement to keep them out of the new store. Apply can retry an update while capacity or quota settles, and waits while the platform repairs a grant.
* resource/k0rdent_network: Accept `"auto"` or VLAN IDs from `1` to `4094` at plan time. Import of a network set to `"auto"` plans no VLAN change. Read an absent `dhcp_enabled` or `index0` as `false`. Let the fabric choose InfiniBand defaults when `index0` or `ip_over_ib` is unset. A change that pins a different `infiniband.pkey` requires replacement, including when the platform returned no PKey. Node pools can't attach to tenant networks created by `k0rdent_network`.
* resource/k0rdent_security_group: Change a group whose last rule change failed to apply. The next plan shows the pending repair, and the apply resends the rules.
* resource/k0rdent_security_group: Prevent the error "Provider produced inconsistent result after apply" during creation when a rule's `name` is empty, a prefix uses a noncanonical form such as `2001:DB8::/32`, or a port has leading zeros.
* resource/k0rdent_security_group: Warn when ingress and egress rules share a name.
* resource/k0rdent_subnet: Reject an `address_pool` that isn't a pool path when planning a create or replacement. Full URLs and bare IDs aren't valid paths. Use the `self_link` of the `k0rdent_address_pool` data source. An existing subnet that names the same pool another way plans no change. See [subnet address pools](upgrade-to-0-2.md#subnet-address-pools).
* resource/k0rdent_network, resource/k0rdent_subnet, and resource/k0rdent_security_group: Allow updates that send nothing to the platform for resources it owns. A platform-owned network or security group keeps its tags when provider `default_tags` change. The plan warns and leaves the platform's tags in state.
* resource/k0rdent_network, resource/k0rdent_subnet, resource/k0rdent_security_group, and resource/k0rdent_vpc_peering: A destroy waits for a running create or update where the platform refuses deletion during that operation. If a network, subnet, or peering imports while still `creating`, the first apply waits for creation to finish.
* resource/k0rdent_vpc_peering: Accept an absolute `remote_vpc` URL and refuse creates if it names another host. Before, the platform refused the URL or could peer to the same path on the provider's `endpoint`. A takeover can keep the peering's tags if they differ only from `default_tags`.
* resource/k0rdent_vpc_peering: Warn about failed peerings in the resource and singular data source.
* resource/k0rdent_vpc_security_groups: Change or destroy a binding after a failed change. Before, both failed and destroy left the cluster running. Before updating, check that the VPC still has the groups the plan saw, so that a saved plan leaves later attachments in place.
* resource/k0rdent_vpc_security_groups: Check the settled group list after an interrupted wait before the next edit, and report differences without resending the earlier write.
* resource/k0rdent_vpc_security_groups: Finish a destroy if the platform deletes the VPC right after the groups come off. The plan refuses an empty group list when the known VPC has no default security group to fall back to.
* data-source/k0rdent_vpc: Warn about a missing VPC during a retried destroy when the data source refers to the cluster or instance group that released it. The peering and binding plans also warn if the referenced VPC is missing after an interrupted destroy.
* data-source/k0rdent_cluster_type: Read the latest version when there is no `available` version. On API versions where the lookup used to return 404, it could block a plan even during destroy.
* provider: If a cluster type read rejects `k0sConfig`, the error reports the byte offset in the response.
* data-source/k0rdent_share_types: Keep reading after a short or empty page and retain the selected region. Share type lookups reject results from a different region.
* data-source/k0rdent_webhook_deliveries: Read past repeated deliveries and warn if repeated cursors or a lack of progress leave the result short.
* action/k0rdent_instance_power: Check the live instance's identity before retrying a power request. Refuse a response that names a different instance, region, or project.
* resource/k0rdent_webhook_subscription: `secret_wo_version` can be unknown at plan when `secret_wo` is set. Apply rotates the secret when the version changes. The provider keeps a subscription whose move to another address stops partway. Replacement can proceed if an earlier replacement deleted the subscription named by `adopt_uid`.
* ephemeral-resource/k0rdent_cluster_kubeconfig: Fail to open with a CA bundle without a valid certificate. Cluster and kubeconfig reads keep the valid certificates from mixed bundles.
* resource/k0rdent_webhook_subscription: Omit the JSON `Content-Type` header when secret rotation sends an empty request.
* resource/k0rdent_kubernetes_cluster: Omit the JSON `Content-Type` header when an upgrade sends no options.

DOCUMENTATION:

* provider: Add [upgrade steps for 0.1.x](apply-lifecycle.md#upgrading-from-01x) and document how to recover an interrupted create or replace a resource.
* provider: Correct the walkthrough and quota examples. The quota example checks the cluster's requested size without shrinking it on a second apply. The walkthroughs explain which roles they need and how to select the active share type and the VPC's default security group.

## 0.1.0 (November 6, 2026)

BREAKING CHANGES:

* list-resource/k0rdent_service_account: Removed with the resource it adopted into
* list-resource/k0rdent_service_account_credential: Removed with the resource it adopted into
* resource/k0rdent_instance_group: `id` is required for the same reason as on a cluster. Add `id = "<the id in state>"`. Read the ID from `terraform state show 'k0rdent_instance_group.<name>'`. See [how to pin instance group IDs](migrate-initial-release.md#pin-cluster-and-instance-group-ids).
* resource/k0rdent_kubernetes_cluster: `id` is required. The provider no longer generates a `tf-` ID so the plan can look it up before create. If the configuration left it out, add `id = "<the id in state>"`. Read the ID from `terraform state show 'k0rdent_kubernetes_cluster.<name>'`. The plan then shows no change. See [how to pin cluster IDs](migrate-initial-release.md#pin-cluster-and-instance-group-ids).
* resource/k0rdent_service_account: Removed. Only a person can create a service account, so the resource could never apply with the provider's credentials. Read accounts with `k0rdent_service_account` or `k0rdent_service_accounts`. Before upgrading, take managed accounts out of state without deleting them. Replace each block with a `removed` block that sets `destroy = false` and apply on Terraform 1.7 or later. You can also run `terraform state rm`. See [migration steps for service accounts](migrate-initial-release.md#detach-managed-service-accounts).
* resource/k0rdent_service_account_credential: Removed for the same reason as the service account resource. Read credentials and their expiry with `k0rdent_service_account_credentials`. Take a managed credential out of state with a `removed` block and `destroy = false` so it keeps working. See [how to detach managed credentials](migrate-initial-release.md#detach-managed-service-accounts).

NOTES:

* provider: Every plan warns when you use a deprecated resource, data source or attribute. It stays until the next major version. See [the compatibility guide](compatibility.md).
* provider: Building from source now needs Go 1.26.10 or later, the first 1.26 with the crypto/x509 certificate validation fix. Released binaries are unaffected
* provider: Each version is published as a GitHub Release holding the zips, the signed `SHA256SUMS` and its `.sig`, and the registry manifest. The Terraform and OpenTofu registries download it from there
* provider: Release notes now follow HashiCorp's changelog format, with BREAKING CHANGES, NOTES, FEATURES, ENHANCEMENTS and BUG FIXES sections and each line naming the resource it changes
* provider: Releases are signed with key `B21783BFD3FD4F365F33DE67F36CA5FCE570B234`. The [release verification guide](release-verification.md) includes the public key and the steps to check a release
* provider: Terraform 1.16.0 to 1.16.4 can crash on one ctrl-C during an apply that creates two or more resources. The crash can leave the state file empty and the new resources unmanaged. Use Terraform 1.16.5 or later, or OpenTofu. See [known limitations](known-limitations.md) for how to import what a crashed run created.
* provider: The hardware walkthrough adds `network/` for a network, subnet and security group without a cluster. It adds `full/` for nearly every tenant resource in one apply. Turn off any part the deployment lacks.
* provider: The [hardware walkthrough](walkthrough-hardware.md#example-files) now provides directories to copy. Each has one `terraform.tfvars` to fill in. The new `nodes/` directory prints an `ssh` command for each node.
* action/k0rdent_cluster_cancel_operation: Cancel the create, scale or upgrade in progress and keep the cluster. The platform settles it as `failed`. By default the invocation cancels whatever is running, even an operation that started after the plan. With `execution_id` set, it cancels only that operation and refuses any other. A cluster with nothing in flight succeeds with a warning. The plan warns what it will cancel. The invocation streams each state it reads. Actions need Terraform 1.14. A configuration with no actions still runs where it ran before, including OpenTofu.
* resource/k0rdent_instance_group: A plan to create an `id` that another state holds now passes with a warning. The plan can't distinguish that create from replacement of a tainted group. Apply fails with "already exists" and leaves everything in place.
* resource/k0rdent_instance_group: The first refresh after upgrading reads `ssh_public_key_refs` for each SSH user. The plan stays empty
* resource/k0rdent_instance_group: If a failed group reports no SSH users, the warning now says its hosts may still take the keys. Running hosts keep their SSH access. Destroying or replacing the group revokes it.
* resource/k0rdent_kubernetes_cluster: A plan to create an `id` that another state holds now passes with a warning if the cluster carries this provider's create token. The plan can't distinguish that create from replacement of a tainted cluster. Apply fails with "already exists" and leaves everything in place.
* resource/k0rdent_kubernetes_cluster: Document that a run killed before the create returns saves nothing: `terraform destroy` finds nothing to destroy while the cluster is still built, and the next apply's "already exists" gives the import
* resource/k0rdent_kubernetes_cluster: The first refresh after upgrading reads `ssh_public_key_refs` for each SSH user. The plan stays empty
* resource/k0rdent_kubernetes_cluster: If a failed cluster reports no SSH users, the warning now says its nodes may still take the keys. Running nodes keep their SSH access. Destroying or replacing the cluster revokes it.
* resource/k0rdent_webhook_subscription: A subscription receives events from every project in its organization. It has no project or cluster filter. A receiver that serves one project should check each event's `project`.

FEATURES:

* New Action: `k0rdent_cluster_cancel_operation`
* New Data Source: `k0rdent_service_account_credentials`
* New Data Source: `k0rdent_service_accounts`

ENHANCEMENTS:

* provider: A 429 on the token request now reports the platform's wait and the limit it hit. The limit can be tokens per minute across every run that shares a credential. It can also be the gateway's limit for one client address.
* provider: If the platform fails a delete, the error asks you to run `terraform destroy` again. If it still fails, report it and stop managing the object with a `removed` block. Skip `terraform state rm`. A security group held by a failed cluster gives the same advice.
* provider: A stopped wait reports timeout or interruption. It also reports the last observed state and the command to run next.
* provider: Errors now give a next step before the request ID for known platform refusal reasons, 5xx responses and refusals about platform-owned objects.
* provider: After an update waits for a resource, its next read can find the resource busy again if the platform started late. The update waits again before returning.
* provider: Name the credential, not the resource, when a token mint fails
* provider: Point a `PROJECT_REGION_MISMATCH` whose region the project list doesn't show at `k0rdent_project` with `organization_id` set, instead of at a read of the same list
* provider: Raise the `operation_timeout` default from 30m to 2h
* provider: The new `walkthrough.sh` builds a fresh run folder from a ref. It runs the walkthrough commands to apply and destroy a directory there. Every shell block in the docs now pastes into zsh as written.
* provider: In hardware walkthrough `full/`, in-place changes plan with known values. Examples include editing a display name or one security group rule.
* provider: The plan warns if a resource would move only because its configuration inherits `region` or `project` from the provider block. The warning names the line that keeps it. The import warning now says it applies when the configuration leaves the scope unset.
* provider: Word a timed-out wait as "waited 30m0s for the cluster to finish creating", instead of "the cluster to finish creating did not settle after 30m0s"
* data-source/k0rdent_instance_group: Add `ssh_public_key_refs` to each `ssh_access` user
* data-source/k0rdent_organization: A 403 says which role the read needs and why a project-scoped credential can't have it. It points to `k0rdent_organizations` to list what that credential can see.
* data-source/k0rdent_project_quota: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it
* data-source/k0rdent_roles: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it
* data-source/k0rdent_security_group: Add `ingress` and `egress`, the group's rules in the order they're matched. A VPC's default group can't be managed, so this is the way to read what it allows
* data-source/k0rdent_service_account: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it
* data-source/k0rdent_service_account_credentials: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it
* data-source/k0rdent_service_accounts: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it
* data-source/k0rdent_tenant_quota: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it
* data-source/k0rdent_webhook_subscription: Describe what `is_active` = `false` means
* data-source/k0rdent_webhook_subscriptions: Describe what `is_active` = `false` means
* ephemeral-resource/k0rdent_cluster_kubeconfig: Warn if the kubeconfig cluster sets `insecure-skip-tls-verify`, `tls-server-name` or `proxy-url`. The parsed attributes omit these fields. The warning names the argument each maps to in the Kubernetes and Helm providers.
* resource/k0rdent_file_store: An in-place change to an `active` store now plans `state` as `active`. If the plan sends nothing, it knows `etag`. If `consumers` and `capacity_gib` stay the same, it knows `consumer_status`, `export_locations` and `preferred_export_location`.
* resource/k0rdent_instance_group: A replacement plan for a group the platform failed now warns that apply deletes the failed group first. The delete can fail too. Use `terraform destroy` to remove the group alone.
* resource/k0rdent_instance_group: Add `ssh_public_key_refs` to each `ssh_access` user, the references to the credentials the platform holds the keys in. `ssh_public_keys` is now optional, and `ssh_access` left out is read from the platform
* resource/k0rdent_instance_group: Add write-only `ssh_public_keys_wo` to send public keys by username on create without storing them. An import with the same configuration plans no changes. This needs Terraform or OpenTofu 1.11. A changed key in either attribute plans a replacement. After import the provider compares keys with fingerprints the platform holds. It needs `credentials.metadata.read` in the group's project. Without that permission, a plan that sets keys warns and apply stops.
* resource/k0rdent_instance_group: Plan `state` as `active` on an in-place change to an `active` group, and keep `node_pool` known when the configuration leaves it out
* resource/k0rdent_instance_group: Warn on every plan when an SSH key's credential has been revoked. Revoking can't take a key off running nodes
* resource/k0rdent_kubernetes_cluster: A create may find a cluster with this provider's create token from another apply. The error says this most often happens when apply stops before saving state. Examples include a killed process or a lost CI runner. It shows the `terraform import` command to take the cluster back.
* resource/k0rdent_kubernetes_cluster: If a create wait times out or stops, it reports that the platform is still creating the cluster and shows its progress. It advises `terraform untaint '<address>'` followed by `terraform apply`. Apply waits for the same cluster without creating another. Every resource that waits on create gives the same advice.
* resource/k0rdent_kubernetes_cluster: A destroy that stopped waiting is picked up by the next `terraform destroy`, which waits for the same delete without sending a second DELETE. The same for every resource that waits on its delete
* resource/k0rdent_kubernetes_cluster: A replacement plan for a cluster the platform failed now warns that apply deletes the failed cluster first. The delete can fail too. Use `terraform destroy` to remove the cluster alone.
* resource/k0rdent_kubernetes_cluster: The plan refuses to create a cluster if the platform already holds the `id` and isn't deleting it. This guards a running create against Terraform's replacement plan for a tainted cluster. `allow_replace = true` lets a deliberate replacement through. The same applies to `k0rdent_instance_group`.
* resource/k0rdent_kubernetes_cluster: Add `on_failed`. `keep` warns about a `failed` cluster and plans nothing, for a cluster kept as it is, such as one whose upgrade failed. It's stored without raising the state's schema version, so a workspace applied with this release can still go back to the one before
* resource/k0rdent_kubernetes_cluster: Add `ssh_access`, the Linux users and public keys written onto every node when the cluster is created
* resource/k0rdent_kubernetes_cluster: Add `ssh_public_key_refs` to each `ssh_access` user, the references to the credentials the platform holds the keys in. `ssh_public_keys` is now optional, and `ssh_access` left out is read from the platform
* resource/k0rdent_kubernetes_cluster: Add write-only `ssh_public_keys_wo` to send public keys by username on create without storing them. An import with the same configuration plans no changes. This needs Terraform or OpenTofu 1.11. A changed key in either attribute plans a replacement. After import the provider compares keys with fingerprints the platform holds. It needs `credentials.metadata.read` in the cluster's project. Without that permission, a plan that sets keys warns and apply stops.
* resource/k0rdent_kubernetes_cluster: Create and delete default to 3h, because building or freeing hardware can take more than 2 hours. `operation_timeout`, once set, still applies. The same for `k0rdent_instance_group`
* resource/k0rdent_kubernetes_cluster: Follow the runtime event log while a delete waits, and name the operation's execution id when any cluster wait fails or times out
* resource/k0rdent_kubernetes_cluster: Log each new line of the platform's runtime event log at INFO while waiting, and name the last one when a wait times out
* resource/k0rdent_kubernetes_cluster: The resource description now names the `k0rdent_cluster_cancel_operation` action to cancel an operation and keep the cluster. The timeout errors for a change and a destroy also name the action.
* resource/k0rdent_kubernetes_cluster: Plan `state` as `active` on an in-place change to an `active` cluster, and `node_count` as known unless the change scales or upgrades the cluster
* resource/k0rdent_kubernetes_cluster: Read `ssh_access` from the platform on refresh, so an import fills it in and a difference from the configuration shows in the plan. Where the platform doesn't report it, state keeps what was sent
* resource/k0rdent_kubernetes_cluster: The plan can refuse a tainted cluster without this provider's create token, such as an imported cluster. The error now says it also refuses `terraform destroy`. Run `terraform untaint` first, or use `terraform destroy -refresh=false` when state doesn't hold it.
* resource/k0rdent_kubernetes_cluster: Warn on every plan when an SSH key's credential has been revoked. Revoking can't take a key off running nodes
* resource/k0rdent_network: Plan `state`, `vpc` and `cluster_id` as their current values on an in-place change, rather than as known after apply
* resource/k0rdent_network: Plan `type` from the fabric block set, rather than as known after apply
* resource/k0rdent_project: Name the role a 403 on create, update or delete needs, `organizations-admin` or `organizations-member`
* resource/k0rdent_project: A 403 reading a project now names the roles the read needs. It explains that a missing organization ID gets the same 403. The `k0rdent_project` data source reads the project-scoped credential's own project.
* resource/k0rdent_security_group: Plan `state` and `owner_kind` as their current values on an in-place change, and `rule_count` as the number of `ingress` and `egress` rules
* resource/k0rdent_subnet: A `prefix_length` outside its address pool's range, or larger than any prefix the pool holds, fails the plan instead of the create
* resource/k0rdent_subnet: Plan `state` as `active` when a change to `timeouts` or a recorded value is applied in place
* resource/k0rdent_vpc_peering: Plan `state` as `active` when a change to `timeouts` is applied in place
* resource/k0rdent_vpc_peering: `remote_vpc` takes a VPC id for a VPC in the peering's own region and project, such as a cluster's or instance group's `vpc`. Moving between an id and the `self_link` of the same VPC replaces nothing
* resource/k0rdent_vpc_security_groups: Plan `state` as `active` on a change to an `active` VPC, and `attached` as `security_groups` when that names any group
* resource/k0rdent_vpc_security_groups: The plan warns that you can't later remove a binding on a VPC with no default security group. If the plan doesn't know the VPC, apply warns instead.
* resource/k0rdent_webhook_subscription: Plan `secret_version`, `is_active` and `rotated_at` as their current values on a change that doesn't rotate the secret
* resource/k0rdent_webhook_subscription: A refresh with `is_active` set to `false` now plans a replacement and warns. The platform turns off a subscription after sustained delivery failure and never turns it back on. The old plan reported no changes for a subscription that received nothing. The replacement gets a new ID. Without `secret_wo` the plan only warns.

BUG FIXES:

* provider: The provider redacts errors it writes to `TF_LOG` the same way it redacts diagnostics. A credential the endpoint echoes in an error stays out of the log.
* provider: Control characters in a display name, tag key or kubeconfig CA path the platform returns are shown escaped in warnings and `terraform query` results
* provider: Fix `terraform query` result names showing the platform's id unescaped, and keeping newlines and tabs from a display name
* provider: A timed-out create used to record only ID and scope. After `terraform untaint`, refresh read the resource as an import would. A `k0rdent_kubernetes_cluster` adopted all node pools and planned to drop any pool the configuration omitted. The tainted row now holds the plan.
* provider: Fix a refresh taking over an object made under the id of one this state held, after that one was deleted outside Terraform. A destroy then deleted the other object. Each resource with a configured id now keeps the object's `uid`, and a refresh that finds another one drops the row with a warning
* provider: An update with `display_name = ""` or `description = ""` used to fail if the platform omitted the empty field. It no longer reports "Provider produced inconsistent result after apply" in that case.
* action/k0rdent_cluster_cancel_operation: Accept the 202 that API v1.3.0-rc.2 answers a cancel with, and wait for the cluster to settle
* action/k0rdent_cluster_cancel_operation: Cancel used to report success if the operation finished or failed before cancellation took effect. It also did so if the cluster disappeared before the action could read it. It now reports the outcome and warns when it cancelled nothing or couldn't read the outcome.
* action/k0rdent_cluster_cancel_operation: Fix the docs saying a cancelled cluster waits for the platform to recover it, which the platform has no call for. They now say when to use the action, and what to do after cancelling a create, scale or upgrade
* data-source/k0rdent_cluster_types: Read every page of the catalog. Before, only the first page was read, at most 500 types
* data-source/k0rdent_cluster_types: `status = "draft"` finds a type whose only versions are drafts on a platform that hides types with no `available` version unless asked. The pinned API, v1.3.0-rc.2, already lists them
* data-source/k0rdent_organization: Fix `description` and `display_name` reading as `""` for an organization created before the platform required them. They're now null
* data-source/k0rdent_organizations: Fix `description` reading as `""` for an organization the credential can't read the settings of, such as with `compute-admin` alone or a project-scoped credential. It's now null, as are `description` and `display_name` for an organization created before the platform required them
* data-source/k0rdent_project: Fix `description` and `display_name` reading as `""` for a project created without them. They're now null
* data-source/k0rdent_project: Fix a credential scoped to a project getting a bare 403 for its own project. Without `organization_id` the project is now read from the project list in one request, and with it a refused read falls back to that list
* data-source/k0rdent_projects: Fix `description` and `display_name` reading as `""` for a project created without them. They're now null
* data-source/k0rdent_webhook_subscriptions: Fix a list answer without `subscriptions` reading as no subscriptions. It's now an error
* list-resource/k0rdent_service_account_credential: Fix `scope` or `service_account_id` from a variable being refused beside the other before its value is known
* list-resource/k0rdent_webhook_subscription: Fix a list answer without `subscriptions` reading as no subscriptions. It's now an error
* resource/k0rdent_file_store: A destroy interrupted while the platform refused the delete now reports the interrupt, not the platform's last refusal
* resource/k0rdent_file_store: An update that sends `consumers` now reads the store first. It refuses a group the platform no longer grants using that read. It used to check the previous refresh.
* resource/k0rdent_file_store: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits.
* resource/k0rdent_instance_group: An apply interrupted between scale requests the platform refused now reports the interrupt, not the platform's last refusal
* resource/k0rdent_instance_group: The plan used to refuse `terraform destroy` after a create wait timed out. This happened both while the group was still `creating` and after it settled. Groups have no tags to carry a create token, so the plan now uses state alone. If the group is still creating and you skip untaint, apply warns and replaces the tainted group, cancelling its create.
* resource/k0rdent_instance_group: Fix `terraform destroy` refusing at plan after the platform failed the create, with `terraform untaint` the only way past. A group the platform reports `failed` now plans a replacement or a destroy as usual
* resource/k0rdent_instance_group: Fix a `failed` group with `ssh_access = []` warning on every refresh that the platform reports no SSH users for it
* resource/k0rdent_instance_group: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits.
* resource/k0rdent_instance_group: Fix an apply that changes only `display_name` or `description` of a `failed` instance group failing with "did not settle after the change". The platform keeps the group `failed` through that change, so the apply no longer waits for it to settle
* resource/k0rdent_instance_group: Fix the first plan after importing an instance group with `ssh_access` proposing a replacement. The platform returns references to the keys and not the keys, so keys written in `ssh_public_keys` are recorded in place once checked against the platform
* resource/k0rdent_kubernetes_cluster: An apply interrupted while the platform refused a scale now reports the interrupt, not the platform's last refusal
* resource/k0rdent_kubernetes_cluster: Changing only how `cluster_type` spells the bound version used to leave `node_count` unknown until apply. For example, this happened after importing a cluster whose configuration pinned the current version. The plan now moves `cluster_type` alone.
* resource/k0rdent_kubernetes_cluster: Fix `terraform apply` exiting 0 with "No changes" on a cluster the platform reports `failed`. The plan now warns with the platform reason and plans an update. Apply waits up to 2m for the cluster to come back to `active`. If it doesn't recover, apply fails with `terraform apply -replace` advice. A cluster that the cancel action left `failed` warns and plans nothing.
* resource/k0rdent_kubernetes_cluster: Fix `terraform destroy` being refused at plan after its refresh removed a cluster from state because another cluster has taken its name. The create guard warns instead for that cluster within the same command. `terraform apply` is still refused when it plans again, and sends nothing
* resource/k0rdent_kubernetes_cluster: Fix `terraform destroy` refused at plan after a create's wait timed out, while the cluster was still `creating` or after it settled. A tainted cluster that carries this provider's create token now plans its replacement in any state, with a warning that says what applying it does. A cluster without the token is still refused at plan
* resource/k0rdent_kubernetes_cluster: Fix `terraform destroy` refusing at plan after the platform failed the create, with `terraform untaint` the only way past. A cluster this provider made that the platform reports `failed` now plans a replacement or a destroy as usual
* resource/k0rdent_kubernetes_cluster: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits.
* resource/k0rdent_kubernetes_cluster: A destroy could cancel or delete a different cluster if someone removed the original outside Terraform and created another with its name. Every read before a cancel or delete now checks the cluster's `uid`. When another cluster has the name, destroy sends nothing, clears the state row and warns with both `uid`s. If state holds the cluster's `uid` and destroy can't read it, it sends no delete.
* resource/k0rdent_kubernetes_cluster: Fix a destroy saying it cancelled the cluster's operation when the operation finished or failed before the cancel took effect
* resource/k0rdent_kubernetes_cluster: A tag change used to drop the provider's create token. Terraform then refused to plan a destroy of the tainted cluster, as if Terraform hadn't created it. The tag change now keeps the token.
* resource/k0rdent_kubernetes_cluster: Apply no longer waits about two minutes and then fails when a change to a `failed` cluster edits only `tags`, `display_name` or `description`. The platform keeps the cluster `failed` through those edits and apply no longer waits for `active`.
* resource/k0rdent_kubernetes_cluster: An update that sends nothing no longer waits for a busy cluster's operation. This includes a `node_pool` that stops naming a pool after import.
* resource/k0rdent_kubernetes_cluster: Fix destroying a cluster mid-operation against API v1.3.0-rc.2, which answers a cancel with 202 while it winds down
* resource/k0rdent_kubernetes_cluster: An upgrade of a `failed` cluster no longer tells you to recover it on the platform first. The platform has no call for that.
* resource/k0rdent_kubernetes_cluster: Fix the first plan after importing a cluster with `ssh_access` proposing a replacement. The platform returns references to the keys and not the keys, so keys written in `ssh_public_keys` are recorded in place once checked against the platform
* resource/k0rdent_kubernetes_cluster: Keep `ssh_access` through a teardown the platform failed, so `terraform destroy` can run again instead of stopping on a planned replacement
* resource/k0rdent_kubernetes_cluster: Keep each user's `ssh_public_keys` from state when the platform returns SSH key credential references. This keeps a refresh from planning a replacement.
* resource/k0rdent_network: Fix a change to a network imported while `creating` planning `vlan_id_resolved` and `pkey_allocated` as the values the import found
* resource/k0rdent_network: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits.
* resource/k0rdent_network: Fix an apply that changes only `tags`, `display_name` or `description` of a `failed` network failing with "did not settle after the change". The platform keeps the network `failed` through that change, so the apply no longer waits for it to settle
* resource/k0rdent_project: Fix region ids from the platform reaching the "A project needs a region" error unescaped
* resource/k0rdent_security_group: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits.
* resource/k0rdent_security_group: Fix a destroy failing with 409 when a VPC with no default security group still holds the group. If this run's binding destroy left the group attached, the provider retries within the delete timeout. It retries until the VPC goes away with its owner.
* resource/k0rdent_security_group: Fix the `A tag on this resource is not a string` warning being dropped on read when the group also holds string tags or has no prior tags
* resource/k0rdent_security_group: Fix the description saying the platform adds a permit-all ingress rule after a group's own rules, so a group of only permits filters nothing incoming. The platform adds no rules to a group, and on the `nico` fabric traffic that no rule permits is denied in both directions
* resource/k0rdent_service_account_credential: Fix every plan failing once `pgp_key` expired. A key now has to be able to encrypt only on a create or a replacement
* resource/k0rdent_service_account_credential: Fix re-exporting the same `pgp_key` with a later expiry replacing the credential. Keys are compared by fingerprint whether or not they can encrypt now
* resource/k0rdent_subnet: Fix a change to a subnet imported while `creating` planning `cidr`, `gateway` and `ip_version` as the empty values the import found
* resource/k0rdent_subnet: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits.
* resource/k0rdent_subnet: Importing a subnet whose address pool is in another region now records `allocate_gateway`. The pool is read in the region its URI names, once per run
* resource/k0rdent_vpc_peering: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits.
* resource/k0rdent_vpc_peering: Fix a rename of the cluster or instance group behind a peering replacing the peering. Name the far VPC by id, which stays known at plan, as shown in the [full tenant configuration](walkthrough-hardware-full-reference.md#resource-and-output-files)
* resource/k0rdent_vpc_security_groups: Fix `terraform destroy` failing with 409 on a VPC with no default security group. The k0rdent API v1.3.0-rc.4 makes such a VPC when it has no subnet prefixes or more than 16. Destroy drops the binding from state and leaves the groups attached. It warns that they stay until the VPC goes away with its owner.
* resource/k0rdent_vpc_security_groups: Fix the description and the destroy and replace warnings saying the VPC's default group permits all egress. From the k0rdent API v1.3.0-rc.3 it permits traffic between the VPC's own subnet prefixes and nothing else
* resource/k0rdent_vpc_security_groups: Fix the destroy and replace warnings saying traffic the tenant groups kept out is let in. With the default group back, traffic between the VPC's subnet prefixes is permitted and all other traffic is denied unless the owner's groups permit it
* resource/k0rdent_webhook_subscription: A create or rotate the platform refuses no longer prints `secret_wo` if the refusal quotes it
* resource/k0rdent_webhook_subscription: Fix `secret_wo_version` from a variable being refused as unknown. A value only the apply works out is still refused, at plan time
* resource/k0rdent_webhook_subscription: Fix a create whose answer failed to decode not finding the subscription it made
* resource/k0rdent_webhook_subscription: Fix a list answer without `subscriptions` dropping the subscription from state, so the next apply created a second one. It's now an error, and state is kept
* resource/k0rdent_webhook_subscription: Fix a secret rotation the platform accepted being made again on the next apply when the provider couldn't read the platform's answer
* resource/k0rdent_webhook_subscription: Fix the example and the walkthrough subscribing to event names that a create never sends. `io.k0rdent.cluster.ready.v1` is sent only when a degraded cluster is ready again, and `io.k0rdent.cluster.failed.v1` is retired. They now use `io.k0rdent.workflow.cluster.create.v1` and `io.k0rdent.workflow.cluster.create.failed.v1`. A walkthrough applied before this replaces its subscription on the next apply, since `event_types` can't change in place

<a id="010---2026-11-06-recorded-before-changelog"></a>

## [0.1.0] (2026-11-06), recorded before .changelog/

See the [changes recorded before the numbered changelog](release-notes-initial.md).
