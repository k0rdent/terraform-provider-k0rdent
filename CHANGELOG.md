# Changelog

This changelog lists notable provider changes. Provider versions use Semantic Versioning.

Each release's section is rendered by `make changelog` from the entries in
[`.changelog/`](.changelog/README.md), in
[HashiCorp's changelog format](https://developer.hashicorp.com/terraform/plugin/best-practices/versioning#changelog-specification):
BREAKING CHANGES, NOTES, FEATURES, ENHANCEMENTS and BUG FIXES, with each line
naming the resource it changes. A pull request adds its entry there, not here.

Changes merged before `.changelog/` existed shipped in 0.1.0 too. The section headed
`recorded before .changelog/` links to the original changes, written by hand in the
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) format.

## [Unreleased]

No changes yet.

## 0.2.0 (December 28, 2026)

BREAKING CHANGES:

* provider: A create of a network, subnet, security group, VPC peering, file store, or project needs an `id` or a `create_token`. The provider no longer generates a random ID. If a run stopped before saving state, the next run couldn't find the object by that ID. Without either, the plan warns and the apply sends nothing. Objects already in state keep their ID and plan no change. See [upgrade steps for new objects](docs/guides/upgrade-to-0-2.md#provider).
* provider: The first plan after the upgrade can replace a failed object that v0.1.0 left alone. This applies to a file store, a subnet of your own without a `cidr`, and a cluster whose create failed or was cancelled. `allow_replace` isn't needed. An apply over a `failed` network, VPC peering, instance group or other subnet now fails, also if it changes nothing. v0.1.0 could record an edit and exit without an error. Before you upgrade, look for `failed` objects in each workspace, and set `on_failed = "keep"` for a cluster that has to stay. No setting keeps a failed file store or such a subnet. See [upgrade steps for failed objects](docs/guides/upgrade-to-0-2.md#steps-for-failed-objects).
* resource/k0rdent_kubernetes_cluster: On the API 1.3 line before v1.3.2-rc.1, apply refuses to grow a worker pool when the live count is zero or missing. The same guard applies on v1.4.0 development builds before v1.4.0-dev.10 and when the version is missing or invalid. Empty pools can grow on API v1.3.2-rc.1 and later supported 1.3.x builds. Set `api_version` or `K0RDENT_API_VERSION` to the full deployed version. Choose a positive `node_count` at creation. See [upgrade steps for worker pools](docs/guides/upgrade-to-0-2.md).
* resource/k0rdent_project: Destroy refuses to delete a project if it still holds tenant objects or the provider can't check its holdings. The provider's `delete_nonempty_projects = true` or `K0RDENT_DELETE_NONEMPTY_PROJECTS=true` allows the provider to submit the delete. On API v1.3.2 the platform requires registered file stores to be fully removed first.
* resource/k0rdent_webhook_subscription: Create refuses an active subscription with the same URL and event types in the organization. For a replacement using `create_before_destroy`, use a different URL to overlap both subscriptions. To keep the URL, remove that lifecycle setting and allow a brief pause in deliveries. See [upgrade steps for subscription replacement](docs/guides/upgrade-to-0-2.md#resourcek0rdent_webhook_subscription).

NOTES:

* provider: Require TLS 1.2 or later for platform API and cluster relay connections. The provider rejects server certificates with RSA keys below 2048 bits or ECDSA keys below 256 bits.
* provider: Warn when a platform API operation advertises a deprecation or sunset date in its HTTP response.
* provider: Document pre-1.0 version constraints and publish the [0.2 upgrade guide](docs/guides/upgrade-to-0-2.md), examples, support and release verification on the registries.
* provider: Check the live object's identity and ownership before writes and write retries. If the provider can't verify ownership, check the object and explicitly import it before retrying.
* provider: Target API v1.3.2 and build the client from its OpenAPI spec. API v1.3.1 remains supported. Building the provider from source requires Go 1.26.12 or later.
* data-source/k0rdent_cluster_kubeconfig: Deprecated. API 1.4 removes kubeconfig records, and provider v1.0.0 removes this data source. Read `raw` from the `k0rdent_cluster_kubeconfig` ephemeral resource and use the cluster's `state` to check readiness.
* action/k0rdent_cluster_cancel_operation: On API v1.3.1, a scale cancelled before it changes the cluster can leave it `active` at its old size. A cancelled create or upgrade leaves it `failed`.

FEATURES:

* **New Action:** `k0rdent_instance_power`
* **New Data Source:** `k0rdent_kubernetes_clusters`
* **New Data Source:** `k0rdent_webhook_deliveries`
* resource/k0rdent_kubernetes_cluster: Add `adopt_only` for recovery before destroy. When an active, failed or still-creating cluster has no state entry, use the [recovery module](docs/guides/import.md#recover-a-cluster-after-a-lost-runner) to import the verified cluster in an unattended apply.

ENHANCEMENTS:

* provider: Set `api_version` per provider alias, with `K0RDENT_API_VERSION` as the fallback.
* resource/k0rdent_kubernetes_cluster: Add an optional write-only `create_token` for recovering an interrupted create. A retry can recover a settled cluster when the original ID, token and create inputs match. Add `on_create_timeout = "keep"` to retain a verified create in state without taint when the wait times out.
* resource/k0rdent_kubernetes_cluster: Read the cluster's `uid`, `api_endpoint` and `cluster_ca_certificate` when the platform reports them.
* resource/k0rdent_kubernetes_cluster: Set a worker pool's `node_pool.labels` and `node_pool.taints` at create and change them in place. Leave them out to keep the platform's set. The new read-only `node_pool.effective_taints` reports the pool's whole set of taints, including ClusterType defaults. This needs API v1.3.2-rc.2 or later.
* data-source/k0rdent_kubernetes_cluster: Read `uid`, `api_endpoint` and `cluster_ca_certificate`.
* resource/k0rdent_instance_group: Read the group's `uid`. If a scale adds only some of its hosts, apply again. The provider resets the pool's desired size to its current host count before retrying the increase.
* resource/k0rdent_instance_group: Set `release_instances` to release named hosts when reducing a pool's count. After a lost answer, an interrupted apply, or a failed release, apply again. The provider waits for an operation that's still running, then sends only what's left.
* data-source/k0rdent_instance: Expose the platform's hardware inventory in the singular and plural instance data sources.
* data-source/k0rdent_instance_group: Read the group's `uid`.
* data-source/k0rdent_instance: Read `last_power_action_error`, the reported reason the latest machine power operation failed. The plural instance data source also exposes it.
* provider: Read `uid` on networks, subnets, security groups, VPC peerings, file stores, projects and VPC security group bindings.
* provider: Set `on_create_timeout = "keep"` on instance groups, networks, subnets, security groups, VPC peerings and file stores to keep a timed-out create in state without taint. The next apply waits for the same object. The default stays `taint`.
* provider: Networks, security groups, subnets, VPC peerings, file stores and projects derive a repeatable ID from an optional `create_token` when `id` is unset. Use a fresh token when replacing a resource whose ID was derived this way.
* resource/k0rdent_webhook_subscription: Read `disabled_at` when the platform turns off a subscription after delivery failures. The singular and plural webhook subscription data sources also expose it.
* resource/k0rdent_security_group: Warn on every plan when a rule permits all protocols from any source to any destination.
* provider: Warn at plan when a new network, subnet, security group, VPC peering, file store or project sets neither `id` nor `create_token`. A retry after an interrupted create can then create a second object.
* ephemeral-resource/k0rdent_cluster_kubeconfig: Add an opt-in local relay that renews the platform token during the run.

BUG FIXES:

* resource/k0rdent_network: Refuse recovery by create token when EVPN DNS servers or MTU appear unexpectedly or the InfiniBand partition or PKey differs. The apply gives the import command and leaves state empty.
* resource/k0rdent_kubernetes_cluster: Refuse recovery by create token when any node pool ID or count differs. The apply gives the import command and leaves state empty.
* release tooling: Fail the release check when hardware coverage is missing for any resource kind the kind run omitted.
* test tooling: Restrict the drift recorder to loopback Host values, require a new output file, and escape control characters in field diagnostics.
* CI tooling: Quote paths and escape control characters in the lifecycle golden commit check.
* CI tooling: Reject malformed Terraform and OpenTofu version pins before constructing download URLs or paths.
* provider: Bound HTTP retries by the operation deadline or five minutes, and read only a small prefix of discarded responses.
* provider: Reject platform API responses larger than 32 MiB and report the operation that received them.
* provider: Refresh a rejected cached access token and retry a read once after a 401. A write returns its 401.
* provider: Fix Ctrl-C missing a read or plan that starts at the same moment. While the token endpoint gave no answer, the run could keep retrying for minutes and then blame the endpoint.
* provider: Retry a token request after a 502, 503, 504, dropped connection, timeout or cut-off answer. One of these while a create waited used to fail the create and taint its object. If no token can be had, the create's error now says how to keep the object.
* resource/k0rdent_kubernetes_cluster: Fix a retry with `create_token` refusing the cluster its own interrupted create made when `node_pool` leaves out a pool. A pool left out is accepted at the default count of the ClusterType version the cluster is bound to, and stays unmanaged.
* provider: Fix the advice after a read fails while a create, a claim or a VPC security group binding waits, for example on an HTTP 500. The error said to apply again, which replaced the tainted object. It now gives the `terraform untaint` steps that keep it.
* provider: Fix `terraform destroy` failing at plan when an earlier destroy of an unfinished create was interrupted or timed out. It now waits for the delete already under way. An apply still refuses without a write.
* resource/k0rdent_kubernetes_cluster, resource/k0rdent_network and resource/k0rdent_security_group: Fix a second address with the same `id` and `create_token` adopting the object another address in state holds. Removing the second address then deleted the object. The provider now refuses the second address before it sends a write.
* resource/k0rdent_kubernetes_cluster, resource/k0rdent_network and resource/k0rdent_security_group: Fix renaming an object that has a `create_token` without a `moved` block sometimes deleting it. The old address's delete and the new address's claim now take turns, and a delete that waited for a claim removes its old address from state and sends nothing.
* provider: Keep one operation's short deadline or cancellation from failing other operations that wait on the same token request or webhook subscription list.
* resource/k0rdent_webhook_subscription: Recover an interrupted create only by the UUID from its accepted response. Verify and import the subscription when the response didn't identify it.
* provider: Keep the last verified identity and progress of an interrupted create so a later apply can resume it. Stop if the live object has a different UID, and report when the object has entered teardown.
* provider: Preserve explicit import IDs when a refresh omits them. Finish a delete retry when a fresh ownership check confirms the object is gone.
* provider: Finish offset-paged catalog reads when the final page is full and the API omits `totalCount`.
* resource/k0rdent_kubernetes_cluster: Report a failed or cancelled scale even if the cluster returns to `active`. Keep the node counts the platform reports.
* resource/k0rdent_kubernetes_cluster: On saved-plan retry, skip an upgrade that already reached its target. Ask for a fresh plan when the live binding or pool counts no longer match the saved evidence.
* resource/k0rdent_kubernetes_cluster: Keep an unchanged version pin after a verified platform advance within the same ClusterType, and warn about the observed version.
* resource/k0rdent_kubernetes_cluster: Keep polling through an HTTP 403 with no reason for up to 60 seconds. This applies while waiting on a create, scale, update, upgrade or delete the provider sent. `k0rdent_instance_group` does the same for its create and scale.
* resource/k0rdent_kubernetes_cluster: Reject invalid or cross-region `cluster_type` references at plan time. Send the path when the configuration uses a full URL. The same checks apply to `k0rdent_instance_group`.
* resource/k0rdent_kubernetes_cluster: Wait for the VPC when the bound ClusterType version declares one. Keep the VPC ID in state during teardown so a destroy can resume after the VPC is gone. `k0rdent_instance_group` handles VPCs the same way.
* resource/k0rdent_instance_group: Keep only configured pools in `node_pool`. Leaving a pool out stops managing it, and adding an existing pool can scale it in place. After a failed scale, record managed pool sizes using the counts the platform reports.
* resource/k0rdent_file_store: Wait for provisioning to settle before editing a store. Retry consumer detach when a capacity change is still settling during destroy.
* resource/k0rdent_network: Accept `"auto"` or VLAN IDs from `1` to `4094` at plan time. Let the fabric choose InfiniBand defaults when `index0` or `ip_over_ib` is unset.
* resource/k0rdent_security_group: Warn when ingress and egress rules share a name.
* resource/k0rdent_vpc_peering: Expose the observed peering state and warn about failed peerings in the resource and singular data source.
* resource/k0rdent_vpc_security_groups: Remember the accepted security group list when a wait is interrupted. Verify the settled list before the next edit and report differences without resending the earlier write.
* data-source/k0rdent_webhook_deliveries: Read past repeated deliveries and warn if repeated cursors or a lack of progress leave the result short.
* provider: Keep an object in state when a cancelled pipeline sends SIGTERM to the whole process group during its create. The next apply takes the object over instead of failing because it already exists.
* provider: Reject endpoints that contain `@` in `endpoint` or `K0RDENT_ENDPOINT` to prevent embedded usernames or passwords. Omit the rejected endpoint from the error.
* provider: Reject private keys supplied as public keys in `ssh_access` or `ssh_public_keys_wo` and omit the rejected key from the diagnostic.
* resource/k0rdent_kubernetes_cluster, resource/k0rdent_network and resource/k0rdent_security_group: Show other changes made outside Terraform after something replaces the object's tags. The plan hid them when the provider's own create token tag was gone.
* resource/k0rdent_kubernetes_cluster, resource/k0rdent_network and resource/k0rdent_security_group: Refuse to replace a tainted object whose create token tag no longer matches the recorded one. The new computed `create_token_digest` holds a digest of that token. After an upgrade, a refresh fills it.
* resource/k0rdent_vpc_security_groups: Change or destroy a binding whose last change failed to apply. Both were refused, so a destroy left the cluster running. The next plan now sends the binding again instead of showing no changes.
* resource/k0rdent_security_group: Change a group whose last rule change failed to apply. The next plan now sends the rules again instead of showing no changes.
* resource/k0rdent_file_store: Change a store after a failed expansion or a failed consumer removal, and destroy it after a failed removal. After a failed expansion, `capacity_gib` can go back to the size before it. The next plan now sends the change again. A change or destroy sent while the platform repairs a grant by itself waits for it.
* resource/k0rdent_kubernetes_cluster: Change `security_groups` on a cluster whose last group change, sent by Terraform, failed. The next plan now sends the groups again, unless `on_failed` is `keep` or the change was cancelled. If state has no record of that change, for example after a killed apply, an import or a change made outside Terraform, the apply refuses and gives the API request that finishes it.
* resource/k0rdent_security_group: Fix the create failing with "Provider produced inconsistent result after apply" when a rule's `name` is empty, a prefix isn't in canonical form, such as `2001:DB8::/32`, or a port has leading zeros.
* resource/k0rdent_kubernetes_cluster and resource/k0rdent_instance_group: Fix the create failing with "Provider produced inconsistent result after apply" when `sudo` or `display_name` in `ssh_access` is empty.

DOCUMENTATION:

* provider: Add [upgrade steps for 0.1.x](docs/guides/apply-lifecycle.md#upgrading-from-01x) and document how to recover an interrupted create or replace a resource.
* resource/k0rdent_kubernetes_cluster: Show the [recovery module](docs/guides/import.md#recover-a-cluster-after-a-lost-runner) for importing before an unattended destroy.
* provider: Record the pinned API in the [support matrix](docs/guides/support-matrix.md).

## 0.1.0 (November 6, 2026)

BREAKING CHANGES:

* list-resource/k0rdent_service_account: Removed with the resource it adopted into
* list-resource/k0rdent_service_account_credential: Removed with the resource it adopted into
* resource/k0rdent_instance_group: `id` is required for the same reason as on a cluster. Add `id = "<the id in state>"`. Read the ID from `terraform state show k0rdent_instance_group.<name>`. See [how to pin instance group IDs](docs/guides/migrate-initial-release.md#pin-cluster-and-instance-group-ids).
* resource/k0rdent_kubernetes_cluster: `id` is required. The provider no longer generates a `tf-` ID so the plan can look it up before create. If the configuration left it out, add `id = "<the id in state>"`. Read the ID from `terraform state show k0rdent_kubernetes_cluster.<name>`. The plan then shows no change. See [how to pin cluster IDs](docs/guides/migrate-initial-release.md#pin-cluster-and-instance-group-ids).
* resource/k0rdent_service_account: Removed. Only a person can create a service account, so the resource could never apply with the provider's credentials. Read accounts with `k0rdent_service_account` or `k0rdent_service_accounts`. Before upgrading, take managed accounts out of state without deleting them. Replace each block with a `removed` block that sets `destroy = false` and apply on Terraform 1.7 or later. You can also run `terraform state rm`. See [migration steps for service accounts](docs/guides/migrate-initial-release.md#detach-managed-service-accounts).
* resource/k0rdent_service_account_credential: Removed for the same reason as the service account resource. Read credentials and their expiry with `k0rdent_service_account_credentials`. Take a managed credential out of state with a `removed` block and `destroy = false` so it keeps working. See [how to detach managed credentials](docs/guides/migrate-initial-release.md#detach-managed-service-accounts).

NOTES:

* provider: Every plan warns when you use a deprecated resource, data source or attribute. It stays until the next major version. See [the compatibility guide](docs/public-compatibility.md).
* provider: Building from source now needs Go 1.26.10 or later, the first 1.26 with the crypto/x509 certificate validation fix. Released binaries are unaffected ([#19](https://github.com/k0rdent/terraform-provider-k0rdent/pull/19))
* provider: Each version is published as a GitHub Release holding the zips, the signed `SHA256SUMS` and its `.sig`, and the registry manifest. The Terraform and OpenTofu registries download it from there
* provider: Release notes now follow HashiCorp's changelog format, with BREAKING CHANGES, NOTES, FEATURES, ENHANCEMENTS and BUG FIXES sections and each line naming the resource it changes
* provider: Releases are signed with key `B21783BFD3FD4F365F33DE67F36CA5FCE570B234`. The [release verification guide](docs/guides/release-verification.md) includes the public key and the steps to check a release ([#18](https://github.com/k0rdent/terraform-provider-k0rdent/pull/18))
* provider: Terraform 1.16.0 to 1.16.4 can crash on one ctrl-C during an apply that creates two or more resources. The crash can leave the state file empty and the new resources unmanaged. Use Terraform 1.16.5 or later, or OpenTofu. See [known limitations](docs/guides/known-limitations.md) for how to import what a crashed run created. ([#91](https://github.com/k0rdent/terraform-provider-k0rdent/pull/91))
* provider: The hardware walkthrough adds `network/` for a network, subnet and security group without a cluster. It adds `full/` for nearly every tenant resource in one apply. Turn off any part the deployment lacks.
* provider: The [hardware walkthrough](docs/guides/walkthrough-hardware.md#example-files) now provides directories to copy. Each has one `terraform.tfvars` to fill in. The new `nodes/` directory prints an `ssh` command for each node.
* action/k0rdent_cluster_cancel_operation: Cancel the create, scale or upgrade in progress and keep the cluster. The platform settles it as `failed`. By default the invocation cancels whatever is running, even an operation that started after the plan. With `execution_id` set, it cancels only that operation and refuses any other. A cluster with nothing in flight succeeds with a warning. The plan warns what it will cancel. The invocation streams each state it reads. Actions need Terraform 1.14. A configuration with no actions still runs where it ran before, including OpenTofu.
* resource/k0rdent_instance_group: A plan to create an `id` that another state holds now passes with a warning. The plan can't distinguish that create from replacement of a tainted group. Apply fails with "already exists" and leaves everything in place. ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* resource/k0rdent_instance_group: The first refresh after upgrading reads `ssh_public_key_refs` for each SSH user. The plan stays empty ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_instance_group: If a failed group reports no SSH users, the warning now says its hosts may still take the keys. Running hosts keep their SSH access. Destroying or replacing the group revokes it. ([#22](https://github.com/k0rdent/terraform-provider-k0rdent/pull/22))
* resource/k0rdent_kubernetes_cluster: A plan to create an `id` that another state holds now passes with a warning if the cluster carries this provider's create token. The plan can't distinguish that create from replacement of a tainted cluster. Apply fails with "already exists" and leaves everything in place. ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* resource/k0rdent_kubernetes_cluster: Document that a run killed before the create returns saves nothing: `terraform destroy` finds nothing to destroy while the cluster is still built, and the next apply's "already exists" gives the import ([#74](https://github.com/k0rdent/terraform-provider-k0rdent/pull/74))
* resource/k0rdent_kubernetes_cluster: The first refresh after upgrading reads `ssh_public_key_refs` for each SSH user. The plan stays empty ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_kubernetes_cluster: If a failed cluster reports no SSH users, the warning now says its nodes may still take the keys. Running nodes keep their SSH access. Destroying or replacing the cluster revokes it. ([#22](https://github.com/k0rdent/terraform-provider-k0rdent/pull/22))
* resource/k0rdent_webhook_subscription: A subscription receives events from every project in its organization. It has no project or cluster filter. A receiver that serves one project should check each event's `project`. ([#25](https://github.com/k0rdent/terraform-provider-k0rdent/pull/25))

FEATURES:

* **New Action:** `k0rdent_cluster_cancel_operation`
* **New Data Source:** `k0rdent_service_account_credentials`
* **New Data Source:** `k0rdent_service_accounts`

ENHANCEMENTS:

* provider: A 429 on the token request now reports the platform's wait and the limit it hit. The limit can be tokens per minute across every run that shares a credential. It can also be the gateway's limit for one client address. ([#53](https://github.com/k0rdent/terraform-provider-k0rdent/pull/53))
* provider: If the platform fails a delete, the error asks you to run `terraform destroy` again. If it still fails, report it and stop managing the object with a `removed` block. Skip `terraform state rm`. A security group held by a failed cluster gives the same advice.
* provider: A stopped wait reports timeout or interruption. It also reports the last observed state and the command to run next.
* provider: Errors now give a next step before the request ID for known platform refusal reasons, 5xx responses and refusals about platform-owned objects.
* provider: After an update waits for a resource, its next read can find the resource busy again if the platform started late. The update waits again before returning.
* provider: Name the credential, not the resource, when a token mint fails
* provider: Point a `PROJECT_REGION_MISMATCH` whose region the project list doesn't show at `k0rdent_project` with `organization_id` set, instead of at a read of the same list ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* provider: Raise the `operation_timeout` default from 30m to 2h
* provider: The new `walkthrough.sh` builds a fresh run folder from a ref. It runs the walkthrough commands to apply and destroy a directory there. Every shell block in the docs now pastes into zsh as written.
* provider: In hardware walkthrough `full/`, in-place changes plan with known values. Examples include editing a display name or one security group rule.
* provider: The plan warns if a resource would move only because its configuration inherits `region` or `project` from the provider block. The warning names the line that keeps it. The import warning now says it applies when the configuration leaves the scope unset.
* provider: Word a timed-out wait as "waited 30m0s for the cluster to finish creating", instead of "the cluster to finish creating did not settle after 30m0s"
* data-source/k0rdent_instance_group: Add `ssh_public_key_refs` to each `ssh_access` user ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* data-source/k0rdent_organization: A 403 says which role the read needs and why a project-scoped credential can't have it. It points to `k0rdent_organizations` to list what that credential can see. ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_project_quota: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_roles: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_security_group: Add `ingress` and `egress`, the group's rules in the order they're matched. A VPC's default group can't be managed, so this is the way to read what it allows ([#42](https://github.com/k0rdent/terraform-provider-k0rdent/pull/42))
* data-source/k0rdent_service_account: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_service_account_credentials: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_service_accounts: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_tenant_quota: Say on a 403 which role the read needs, and that a credential scoped to a project can't have it ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_webhook_subscription: Describe what `is_active` = `false` means ([#55](https://github.com/k0rdent/terraform-provider-k0rdent/pull/55))
* data-source/k0rdent_webhook_subscriptions: Describe what `is_active` = `false` means ([#55](https://github.com/k0rdent/terraform-provider-k0rdent/pull/55))
* ephemeral-resource/k0rdent_cluster_kubeconfig: Warn if the kubeconfig cluster sets `insecure-skip-tls-verify`, `tls-server-name` or `proxy-url`. The parsed attributes omit these fields. The warning names the argument each maps to in the Kubernetes and Helm providers.
* resource/k0rdent_file_store: An in-place change to an `active` store now plans `state` as `active`. If the plan sends nothing, it knows `etag`. If `consumers` and `capacity_gib` stay the same, it knows `consumer_status`, `export_locations` and `preferred_export_location`.
* resource/k0rdent_instance_group: A replacement plan for a group the platform failed now warns that apply deletes the failed group first. The delete can fail too. Use `terraform destroy` to remove the group alone.
* resource/k0rdent_instance_group: Add `ssh_public_key_refs` to each `ssh_access` user, the references to the credentials the platform holds the keys in. `ssh_public_keys` is now optional, and `ssh_access` left out is read from the platform ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_instance_group: Add write-only `ssh_public_keys_wo` to send public keys by username on create without storing them. An import with the same configuration plans no changes. This needs Terraform or OpenTofu 1.11. A changed key in either attribute plans a replacement. After import the provider compares keys with fingerprints the platform holds. It needs `credentials.metadata.read` in the group's project. Without that permission, a plan that sets keys warns and apply stops. ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_instance_group: Plan `state` as `active` on an in-place change to an `active` group, and keep `node_pool` known when the configuration leaves it out
* resource/k0rdent_instance_group: Warn on every plan when an SSH key's credential has been revoked. Revoking can't take a key off running nodes ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_kubernetes_cluster: A create may find a cluster with this provider's create token from another apply. The error says this most often happens when apply stops before saving state. Examples include a killed process or a lost CI runner. It shows the `terraform import` command to take the cluster back. ([#74](https://github.com/k0rdent/terraform-provider-k0rdent/pull/74))
* resource/k0rdent_kubernetes_cluster: If a create wait times out or stops, it reports that the platform is still creating the cluster and shows its progress. It advises `terraform untaint <address>` followed by `terraform apply`. Apply waits for the same cluster without creating another. Every resource that waits on create gives the same advice.
* resource/k0rdent_kubernetes_cluster: A destroy that stopped waiting is picked up by the next `terraform destroy`, which waits for the same delete without sending a second DELETE. The same for every resource that waits on its delete
* resource/k0rdent_kubernetes_cluster: A replacement plan for a cluster the platform failed now warns that apply deletes the failed cluster first. The delete can fail too. Use `terraform destroy` to remove the cluster alone.
* resource/k0rdent_kubernetes_cluster: The plan refuses to create a cluster if the platform already holds the `id` and isn't deleting it. This guards a running create against Terraform's replacement plan for a tainted cluster. `allow_replace = true` lets a deliberate replacement through. The same applies to `k0rdent_instance_group`.
* resource/k0rdent_kubernetes_cluster: Add `on_failed`. `keep` warns about a `failed` cluster and plans nothing, for a cluster kept as it is, such as one whose upgrade failed. It's stored without raising the state's schema version, so a workspace applied with this release can still go back to the one before ([#77](https://github.com/k0rdent/terraform-provider-k0rdent/pull/77))
* resource/k0rdent_kubernetes_cluster: Add `ssh_access`, the Linux users and public keys written onto every node when the cluster is created
* resource/k0rdent_kubernetes_cluster: Add `ssh_public_key_refs` to each `ssh_access` user, the references to the credentials the platform holds the keys in. `ssh_public_keys` is now optional, and `ssh_access` left out is read from the platform ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_kubernetes_cluster: Add write-only `ssh_public_keys_wo` to send public keys by username on create without storing them. An import with the same configuration plans no changes. This needs Terraform or OpenTofu 1.11. A changed key in either attribute plans a replacement. After import the provider compares keys with fingerprints the platform holds. It needs `credentials.metadata.read` in the cluster's project. Without that permission, a plan that sets keys warns and apply stops. ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_kubernetes_cluster: Create and delete default to 3h, because building or freeing hardware can take more than 2 hours. `operation_timeout`, once set, still applies. The same for `k0rdent_instance_group`
* resource/k0rdent_kubernetes_cluster: Follow the runtime event log while a delete waits, and name the operation's execution id when any cluster wait fails or times out
* resource/k0rdent_kubernetes_cluster: Log each new line of the platform's runtime event log at INFO while waiting, and name the last one when a wait times out
* resource/k0rdent_kubernetes_cluster: The resource description now names the `k0rdent_cluster_cancel_operation` action to cancel an operation and keep the cluster. The timeout errors for a change and a destroy also name the action.
* resource/k0rdent_kubernetes_cluster: Plan `state` as `active` on an in-place change to an `active` cluster, and `node_count` as known unless the change scales or upgrades the cluster
* resource/k0rdent_kubernetes_cluster: Read `ssh_access` from the platform on refresh, so an import fills it in and a difference from the configuration shows in the plan. Where the platform doesn't report it, state keeps what was sent
* resource/k0rdent_kubernetes_cluster: The plan can refuse a tainted cluster without this provider's create token, such as an imported cluster. The error now says it also refuses `terraform destroy`. Run `terraform untaint` first, or use `terraform destroy -refresh=false` when state doesn't hold it. ([#74](https://github.com/k0rdent/terraform-provider-k0rdent/pull/74))
* resource/k0rdent_kubernetes_cluster: Warn on every plan when an SSH key's credential has been revoked. Revoking can't take a key off running nodes ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_network: Plan `state`, `vpc` and `cluster_id` as their current values on an in-place change, rather than as known after apply
* resource/k0rdent_network: Plan `type` from the fabric block set, rather than as known after apply
* resource/k0rdent_project: Name the role a 403 on create, update or delete needs, `organizations-admin` or `organizations-member` ([#70](https://github.com/k0rdent/terraform-provider-k0rdent/pull/70))
* resource/k0rdent_project: A 403 reading a project now names the roles the read needs. It explains that a missing organization ID gets the same 403. The `k0rdent_project` data source reads the project-scoped credential's own project. ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* resource/k0rdent_security_group: Plan `state` and `owner_kind` as their current values on an in-place change, and `rule_count` as the number of `ingress` and `egress` rules
* resource/k0rdent_subnet: A `prefix_length` outside its address pool's range, or larger than any prefix the pool holds, fails the plan instead of the create
* resource/k0rdent_subnet: Plan `state` as `active` when a change to `timeouts` or a recorded value is applied in place
* resource/k0rdent_vpc_peering: Plan `state` as `active` when a change to `timeouts` is applied in place
* resource/k0rdent_vpc_peering: `remote_vpc` takes a VPC id for a VPC in the peering's own region and project, such as a cluster's or instance group's `vpc`. Moving between an id and the `self_link` of the same VPC replaces nothing
* resource/k0rdent_vpc_security_groups: Plan `state` as `active` on a change to an `active` VPC, and `attached` as `security_groups` when that names any group
* resource/k0rdent_vpc_security_groups: The plan warns that you can't later remove a binding on a VPC with no default security group. If the plan doesn't know the VPC, apply warns instead. ([#57](https://github.com/k0rdent/terraform-provider-k0rdent/pull/57))
* resource/k0rdent_webhook_subscription: Plan `secret_version`, `is_active` and `rotated_at` as their current values on a change that doesn't rotate the secret
* resource/k0rdent_webhook_subscription: A refresh with `is_active` set to `false` now plans a replacement and warns. The platform turns off a subscription after sustained delivery failure and never turns it back on. The old plan reported no changes for a subscription that received nothing. The replacement gets a new ID. Without `secret_wo` the plan only warns. ([#55](https://github.com/k0rdent/terraform-provider-k0rdent/pull/55))

BUG FIXES:

* provider: The provider redacts errors it writes to `TF_LOG` the same way it redacts diagnostics. A credential the endpoint echoes in an error stays out of the log.
* provider: Control characters in a display name, tag key or kubeconfig CA path the platform returns are shown escaped in warnings and `terraform query` results
* provider: Fix `terraform query` result names showing the platform's id unescaped, and keeping newlines and tabs from a display name ([#20](https://github.com/k0rdent/terraform-provider-k0rdent/pull/20))
* provider: A timed-out create used to record only ID and scope. After `terraform untaint`, refresh read the resource as an import would. A `k0rdent_kubernetes_cluster` adopted all node pools and planned to drop any pool the configuration omitted. The tainted row now holds the plan.
* provider: Fix a refresh taking over an object made under the id of one this state held, after that one was deleted outside Terraform. A destroy then deleted the other object. Each resource with a configured id now keeps the object's `uid`, and a refresh that finds another one drops the row with a warning ([#20](https://github.com/k0rdent/terraform-provider-k0rdent/pull/20))
* provider: An update with `display_name = ""` or `description = ""` used to fail if the platform omitted the empty field. It no longer reports "Provider produced inconsistent result after apply" in that case. ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* action/k0rdent_cluster_cancel_operation: Accept the 202 that API v1.3.0-rc.2 answers a cancel with, and wait for the cluster to settle ([#15](https://github.com/k0rdent/terraform-provider-k0rdent/pull/15))
* action/k0rdent_cluster_cancel_operation: Cancel used to report success if the operation finished or failed before cancellation took effect. It also did so if the cluster disappeared before the action could read it. It now reports the outcome and warns when it cancelled nothing or couldn't read the outcome. ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* action/k0rdent_cluster_cancel_operation: Fix the docs saying a cancelled cluster waits for the platform to recover it, which the platform has no call for. They now say when to use the action, and what to do after cancelling a create, scale or upgrade ([#33](https://github.com/k0rdent/terraform-provider-k0rdent/pull/33))
* data-source/k0rdent_cluster_types: Read every page of the catalog. Before, only the first page was read, at most 500 types ([#28](https://github.com/k0rdent/terraform-provider-k0rdent/pull/28))
* data-source/k0rdent_cluster_types: `status = "draft"` finds a type whose only versions are drafts on a platform that hides types with no `available` version unless asked. The pinned API, v1.3.0-rc.2, already lists them ([#28](https://github.com/k0rdent/terraform-provider-k0rdent/pull/28))
* data-source/k0rdent_organization: Fix `description` and `display_name` reading as `""` for an organization created before the platform required them. They're now null ([#54](https://github.com/k0rdent/terraform-provider-k0rdent/pull/54))
* data-source/k0rdent_organizations: Fix `description` reading as `""` for an organization the credential can't read the settings of, such as with `compute-admin` alone or a project-scoped credential. It's now null, as are `description` and `display_name` for an organization created before the platform required them ([#54](https://github.com/k0rdent/terraform-provider-k0rdent/pull/54))
* data-source/k0rdent_project: Fix `description` and `display_name` reading as `""` for a project created without them. They're now null ([#54](https://github.com/k0rdent/terraform-provider-k0rdent/pull/54))
* data-source/k0rdent_project: Fix a credential scoped to a project getting a bare 403 for its own project. Without `organization_id` the project is now read from the project list in one request, and with it a refused read falls back to that list ([#40](https://github.com/k0rdent/terraform-provider-k0rdent/pull/40))
* data-source/k0rdent_projects: Fix `description` and `display_name` reading as `""` for a project created without them. They're now null ([#54](https://github.com/k0rdent/terraform-provider-k0rdent/pull/54))
* data-source/k0rdent_webhook_subscriptions: Fix a list answer without `subscriptions` reading as no subscriptions. It's now an error
* list-resource/k0rdent_service_account_credential: Fix `scope` or `service_account_id` from a variable being refused beside the other before its value is known
* list-resource/k0rdent_webhook_subscription: Fix a list answer without `subscriptions` reading as no subscriptions. It's now an error
* resource/k0rdent_file_store: A destroy interrupted while the platform refused the delete now reports the interrupt, not the platform's last refusal
* resource/k0rdent_file_store: An update that sends `consumers` now reads the store first. It refuses a group the platform no longer grants using that read. It used to check the previous refresh.
* resource/k0rdent_file_store: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_instance_group: An apply interrupted between scale requests the platform refused now reports the interrupt, not the platform's last refusal
* resource/k0rdent_instance_group: The plan used to refuse `terraform destroy` after a create wait timed out. This happened both while the group was still `creating` and after it settled. Groups have no tags to carry a create token, so the plan now uses state alone. If the group is still creating and you skip untaint, apply warns and replaces the tainted group, cancelling its create. ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* resource/k0rdent_instance_group: Fix `terraform destroy` refusing at plan after the platform failed the create, with `terraform untaint` the only way past. A group the platform reports `failed` now plans a replacement or a destroy as usual
* resource/k0rdent_instance_group: Fix a `failed` group with `ssh_access = []` warning on every refresh that the platform reports no SSH users for it
* resource/k0rdent_instance_group: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_instance_group: Fix an apply that changes only `display_name` or `description` of a `failed` instance group failing with "did not settle after the change". The platform keeps the group `failed` through that change, so the apply no longer waits for it to settle ([#39](https://github.com/k0rdent/terraform-provider-k0rdent/pull/39))
* resource/k0rdent_instance_group: Fix the first plan after importing an instance group with `ssh_access` proposing a replacement. The platform returns references to the keys and not the keys, so keys written in `ssh_public_keys` are recorded in place once checked against the platform ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_kubernetes_cluster: An apply interrupted while the platform refused a scale now reports the interrupt, not the platform's last refusal
* resource/k0rdent_kubernetes_cluster: Changing only how `cluster_type` spells the bound version used to leave `node_count` unknown until apply. For example, this happened after importing a cluster whose configuration pinned the current version. The plan now moves `cluster_type` alone. ([#17](https://github.com/k0rdent/terraform-provider-k0rdent/pull/17))
* resource/k0rdent_kubernetes_cluster: Fix `terraform apply` exiting 0 with "No changes" on a cluster the platform reports `failed`. The plan now warns with the platform reason and plans an update. Apply waits up to 2m for the cluster to come back to `active`. If it doesn't recover, apply fails with `terraform apply -replace` advice. A cluster that the cancel action left `failed` warns and plans nothing. ([#77](https://github.com/k0rdent/terraform-provider-k0rdent/pull/77))
* resource/k0rdent_kubernetes_cluster: Fix `terraform destroy` being refused at plan after its refresh removed a cluster from state because another cluster has taken its name. The create guard warns instead for that cluster within the same command. `terraform apply` is still refused when it plans again, and sends nothing ([#78](https://github.com/k0rdent/terraform-provider-k0rdent/pull/78))
* resource/k0rdent_kubernetes_cluster: Fix `terraform destroy` refused at plan after a create's wait timed out, while the cluster was still `creating` or after it settled. A tainted cluster that carries this provider's create token now plans its replacement in any state, with a warning that says what applying it does. A cluster without the token is still refused at plan ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* resource/k0rdent_kubernetes_cluster: Fix `terraform destroy` refusing at plan after the platform failed the create, with `terraform untaint` the only way past. A cluster this provider made that the platform reports `failed` now plans a replacement or a destroy as usual
* resource/k0rdent_kubernetes_cluster: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_kubernetes_cluster: A destroy could cancel or delete a different cluster if someone removed the original outside Terraform and created another with its name. Every read before a cancel or delete now checks the cluster's `uid`. When another cluster has the name, destroy sends nothing, clears the state row and warns with both `uid`s. If state holds the cluster's `uid` and destroy can't read it, it sends no delete. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_kubernetes_cluster: Fix a destroy saying it cancelled the cluster's operation when the operation finished or failed before the cancel took effect ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* resource/k0rdent_kubernetes_cluster: A tag change used to drop the provider's create token. Terraform then refused to plan a destroy of the tainted cluster, as if Terraform hadn't created it. The tag change now keeps the token. ([#16](https://github.com/k0rdent/terraform-provider-k0rdent/pull/16))
* resource/k0rdent_kubernetes_cluster: Apply no longer waits about two minutes and then fails when a change to a `failed` cluster edits only `tags`, `display_name` or `description`. The platform keeps the cluster `failed` through those edits and apply no longer waits for `active`. ([#35](https://github.com/k0rdent/terraform-provider-k0rdent/pull/35))
* resource/k0rdent_kubernetes_cluster: An update that sends nothing no longer waits for a busy cluster's operation. This includes a `node_pool` that stops naming a pool after import.
* resource/k0rdent_kubernetes_cluster: Fix destroying a cluster mid-operation against API v1.3.0-rc.2, which answers a cancel with 202 while it winds down ([#15](https://github.com/k0rdent/terraform-provider-k0rdent/pull/15))
* resource/k0rdent_kubernetes_cluster: An upgrade of a `failed` cluster no longer tells you to recover it on the platform first. The platform has no call for that. ([#33](https://github.com/k0rdent/terraform-provider-k0rdent/pull/33))
* resource/k0rdent_kubernetes_cluster: Fix the first plan after importing a cluster with `ssh_access` proposing a replacement. The platform returns references to the keys and not the keys, so keys written in `ssh_public_keys` are recorded in place once checked against the platform ([#86](https://github.com/k0rdent/terraform-provider-k0rdent/pull/86))
* resource/k0rdent_kubernetes_cluster: Keep `ssh_access` through a teardown the platform failed, so `terraform destroy` can run again instead of stopping on a planned replacement
* resource/k0rdent_kubernetes_cluster: Keep each user's `ssh_public_keys` from state when the platform returns SSH key credential references. This keeps a refresh from planning a replacement.
* resource/k0rdent_network: Fix a change to a network imported while `creating` planning `vlan_id_resolved` and `pkey_allocated` as the values the import found
* resource/k0rdent_network: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_network: Fix an apply that changes only `tags`, `display_name` or `description` of a `failed` network failing with "did not settle after the change". The platform keeps the network `failed` through that change, so the apply no longer waits for it to settle ([#39](https://github.com/k0rdent/terraform-provider-k0rdent/pull/39))
* resource/k0rdent_project: Fix region ids from the platform reaching the "A project needs a region" error unescaped ([#20](https://github.com/k0rdent/terraform-provider-k0rdent/pull/20))
* resource/k0rdent_security_group: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_security_group: Fix a destroy failing with 409 when a VPC with no default security group still holds the group. If this run's binding destroy left the group attached, the provider retries within the delete timeout. It retries until the VPC goes away with its owner. ([#57](https://github.com/k0rdent/terraform-provider-k0rdent/pull/57))
* resource/k0rdent_security_group: Fix the `A tag on this resource is not a string` warning being dropped on read when the group also holds string tags or has no prior tags
* resource/k0rdent_security_group: Fix the description saying the platform adds a permit-all ingress rule after a group's own rules, so a group of only permits filters nothing incoming. The platform adds no rules to a group, and on the `nico` fabric traffic that no rule permits is denied in both directions ([#56](https://github.com/k0rdent/terraform-provider-k0rdent/pull/56))
* resource/k0rdent_service_account_credential: Fix every plan failing once `pgp_key` expired. A key now has to be able to encrypt only on a create or a replacement
* resource/k0rdent_service_account_credential: Fix re-exporting the same `pgp_key` with a later expiry replacing the credential. Keys are compared by fingerprint whether or not they can encrypt now
* resource/k0rdent_subnet: Fix a change to a subnet imported while `creating` planning `cidr`, `gateway` and `ip_version` as the empty values the import found
* resource/k0rdent_subnet: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_subnet: Importing a subnet whose address pool is in another region now records `allocate_gateway`. The pool is read in the region its URI names, once per run
* resource/k0rdent_vpc_peering: A timed-out, interrupted or failed create wait used to leave no `uid` in state. The next refresh took whatever object it found by name. If someone deleted the original outside Terraform and reused the name, `terraform untaint` then `terraform destroy` deleted the other object. Create now records the `uid` from the response or the read that claims the object before it waits. ([#75](https://github.com/k0rdent/terraform-provider-k0rdent/pull/75))
* resource/k0rdent_vpc_peering: Fix a rename of the cluster or instance group behind a peering replacing the peering. Name the far VPC by id, which stays known at plan, as shown in the [full tenant configuration](docs/guides/walkthrough-hardware-full-reference.md#resource-and-output-files)
* resource/k0rdent_vpc_security_groups: Fix `terraform destroy` failing with 409 on a VPC with no default security group. The k0rdent API v1.3.0-rc.4 makes such a VPC when it has no subnet prefixes or more than 16. Destroy drops the binding from state and leaves the groups attached. It warns that they stay until the VPC goes away with its owner. ([#57](https://github.com/k0rdent/terraform-provider-k0rdent/pull/57))
* resource/k0rdent_vpc_security_groups: Fix the description and the destroy and replace warnings saying the VPC's default group permits all egress. From the k0rdent API v1.3.0-rc.3 it permits traffic between the VPC's own subnet prefixes and nothing else ([#38](https://github.com/k0rdent/terraform-provider-k0rdent/pull/38))
* resource/k0rdent_vpc_security_groups: Fix the destroy and replace warnings saying traffic the tenant groups kept out is let in. With the default group back, traffic between the VPC's subnet prefixes is permitted and all other traffic is denied unless the owner's groups permit it ([#57](https://github.com/k0rdent/terraform-provider-k0rdent/pull/57))
* resource/k0rdent_webhook_subscription: A create or rotate the platform refuses no longer prints `secret_wo` if the refusal quotes it
* resource/k0rdent_webhook_subscription: Fix `secret_wo_version` from a variable being refused as unknown. A value only the apply works out is still refused, at plan time
* resource/k0rdent_webhook_subscription: Fix a create whose answer failed to decode not finding the subscription it made
* resource/k0rdent_webhook_subscription: Fix a list answer without `subscriptions` dropping the subscription from state, so the next apply created a second one. It's now an error, and state is kept
* resource/k0rdent_webhook_subscription: Fix a secret rotation the platform accepted being made again on the next apply when the provider couldn't read the platform's answer ([#22](https://github.com/k0rdent/terraform-provider-k0rdent/pull/22))
* resource/k0rdent_webhook_subscription: Fix the example and the walkthrough subscribing to event names that a create never sends. `io.k0rdent.cluster.ready.v1` is sent only when a degraded cluster is ready again, and `io.k0rdent.cluster.failed.v1` is retired. They now use `io.k0rdent.workflow.cluster.create.v1` and `io.k0rdent.workflow.cluster.create.failed.v1`. A walkthrough applied before this replaces its subscription on the next apply, since `event_types` can't change in place ([#25](https://github.com/k0rdent/terraform-provider-k0rdent/pull/25))

<a id="010---2026-11-06-recorded-before-changelog"></a>

## [0.1.0] (2026-11-06), recorded before .changelog/

See the [changes recorded before the numbered changelog](docs/guides/release-notes-initial.md).

## Release procedure

[`RELEASE.md`](RELEASE.md) says how to cut a release and what has to be in
place before the first one.
