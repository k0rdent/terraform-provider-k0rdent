# Fake API behavior

This covers the platform behavior the fake API in `internal/k0rdent/fake` copies on purpose, and the guesses it makes where nothing recorded the real answer. Read it before changing an answer the fake gives: many of these look like bugs or inconsistencies, and making them tidy would let a provider that gets the platform wrong pass the acceptance suite.

## Parents and not found

- A child lookup or list under a missing parent returns the parent's 404. Create checks the parent separately. API v1.3.0-dev.4 answered this way for a subnet under a missing network and a peering under a missing VPC. A fake that looked the child up on its own would let a provider that named the wrong parent read "the child is gone" and drop it from state. See `kind.find` and `kind.list` in `kinds.go`.
- Whether a 404 repeats itself under `details[]` with reason `NOT_FOUND` is recorded per kind, not reasoned, since one service answers both ways. Instance groups, security groups and file stores do. Clusters, networks, subnets, peerings and VPCs don't. A create that names a missing network or VPC as its parent does carry the detail. See `detailed404` and `missingOnCreate`.
- A peering missing from a VPC that exists calls itself a `vpc peering` in its message.
- A project nobody made is the gateway's 403 before any handler runs. A project in another organization answers exactly as a missing one, the same 404 and body (`projectInOrg` in `projects.go`).
- An object in another project or region answers exactly as a missing one: the same 404 on a read or a delete, and no row in a list. Every handler for a project-owned object reads only the scope its path names (`state.in` in `main.go`).
- A missing organization is the same gateway 403 as a missing project. On an organization route `{project}` is the object asked for, not a scope, so a project missing there is the service's 404. A route naming another region than the project's is a 409 `PROJECT_REGION_MISMATCH` before anything is read or changed, and a project with no region isn't checked.
- A path with no route gets the gateway's bare 404, a `message` and a `request_id`, not the contract's envelope (`gatewayNoRoute`). The provider reads a 404 as "gone" only when the envelope is there, so a path the contract moved fails Read and Delete instead of dropping the resource. The compute routes under region `global` answer the same way, because the global tier's gateway disables them.
- An instance of a deleted group is a 410, not a 404, since an id is never reused. Its record is listed only with `showDeleted` or `inStates=deleted`, and asking for `deleted` turns `showDeleted` on. A power action on one is also a 410, although the contract doesn't list it for that operation.
- A webhook's delivery history for an id the caller's organization doesn't have is an empty page, not a 404.

## Security groups

- A group's `statusReason` is the reason of a failure, or else a warning about rules that mix IPv4 and IPv6 and so never match. An `active` group can have the warning (API v1.3.2).

## Deletes and teardown

- An accepted delete moves a row to `deleting`. Reads advance it, and once its teardown reads are done the next read is a 404. The contract describes a short tombstone for some kinds and says "clients should treat a subsequent 404 as the canonical end state", so the fake skips the tombstone.
- A file store survives its own DELETE for one more read than the other kinds, so a provider with no delete waiter fails.
- A network refuses a delete while `creating`, `updating` or `deleting`. The v1.3.0 source moves a network to `deleting` only from `active` or `failed` (`StartNetworkDelete`). A state the contract doesn't declare is deleted, so a test that steers a network into one can still clean up.
- A subnet, peering or security group is deletable only while `active` or `failed`. Anything else is a `CONFLICT_IN_USE` 409, including a second delete of a network, subnet or peering. A second delete of a security group already `deleting` is the idempotent 204 its contract promises.
- A project delete leaves it readable in `deleting` until its teardown finishes. A second delete returns 409. A project delete also returns 409 while the project holds clusters or file stores in any region. A file store counts while it is still tearing down or after force deletion while its removal is unconfirmed. The internal `confirm-removal` operation clears the project delete blocker for a force-deleted store. It accepts a store UID or a unique tombstone name. Repeating a confirmation returns 204. A count failure returns 503 and leaves the project active. The contract says networks, subnets, VPCs "and the like" survive and stay addressable under a project re-created with the same id, so the fake leaves them.
- A cluster or instance group takes its VPC and owner network with it. A deleted group's instances stay as deleted records under new ids, since a group re-created with the same id derives the same instance ids.
- A second delete of a cluster already `deleting` is a 409 with no reason and no details. For an instance group it's a 409 `CONFLICT_IN_USE`. A delete of a group still `creating` cancels the create, and "a follow-up GET shows creating, then briefly failed, then 404".
- An accepted delete releases a cluster's or instance group's SSH users at once, so `sshAccess` reads `[]` from then on, and a teardown that fails doesn't bring them back. A cluster's node pools stay until the delete finishes. A failed create or teardown stays `failed` until the next DELETE.
- A webhook delete is synchronous: 204, and the next list doesn't have it.

## Creates

- In a project being deleted, API v1.3.0-dev.4 refused only a cluster (409, no reason) and a file store (409, `CONFLICT_IN_USE`). A network, subnet, security group and instance group were made, and the group went `active`.
- A network being deleted refuses a new subnet, and a VPC that isn't `active` refuses a new peering, both with `CONFLICT_IN_USE`.
- A taken id is `ALREADY_EXISTS` on compute and networking, but `CONFLICT_DUPLICATE` on a file store. A supplied id is how a retried file store create is made safe, so the provider branches on the storage class.
- A project needs a region since API v1.3.0-dev.4, which answers a create without one with the 422 `validation: region is required`. A project is locked to its region. `legacyProject` predates the rule and reads back with none.
- A project has no `creating` state, `displayName` and `description` are always present as "" when unset, and a generated id is `proj-` and eight hex digits. Projects are keyed by id alone, so the fake can't hold one id in two organizations, although the contract promises uniqueness only inside one.
- The platform picks a webhook subscription's id, a UUID.
- A cluster or instance group create makes every pool on the bound cluster type version. The request's entries only override sizes. A pool left out gets its `nodeCountDefault`, and on an instance group a pool with no default is a 422. So a cluster reads back with more pools than its request named, which is why `gpu-training` has two.
- A cluster's or group's workflow creates its VPC. There's no create or delete call for one, so only the harness can drop one while its owner remains (`dropVPCHarness`), as an interrupted platform teardown can.
- An object made again under a deleted one's id gets a new `uid` (`newUID`).
- An unknown request field is a 400, since the contract's bodies set `additionalProperties: false`.
- The seeded `demo` project starts with the VPC, networks and subnet an earlier cluster's workflow leaves on a deployment with hardware. Their owning cluster is absent on purpose, so nothing resolves their `clusterId` (`seedLeftoverCluster`).

## Cluster types

- The fake returns relative paths for `clusterType` and `selfLink`. The contract declares both `format: uri-reference`.
- A cluster or instance group create parses the reference's form before it looks the type up. A malformed one, an absolute URL included, is the 422 `validation: clusterType is not a valid ClusterType URI`. The provider applies the same rule at plan (`clustertyperef.go`).
- An unversioned reference is answered pinned to the type's head version. The contract calls the version segment optional and also says the response "Reflects the versioned URI supplied at creation time", so the fake takes the reading that fails a provider comparing strings. Either form must name an `available` version.
- The list leaves out a type with no `available` version unless `includeDeprecated=true`, which the later contract reads as an alias of `includeUnavailable`. A get answers the type at its newest `available` version, and a 404 when it has none unless `includeUnavailable=true`. That parameter is parsed before the lookup, so a malformed value on an unknown id is a 422, not a 404.
- The version list answers an unknown `status` filter with a 422, not an empty list. Two versions can share a k0s version, since a new type version may change pools or CIDRs and leave Kubernetes alone, so the list isn't a list of Kubernetes versions. A BMaaS-only version has no `k8s` block, and no Kubernetes cluster can be upgraded into it.

## Clusters

- A write's answer is narrower than a read. It reports the transient state and never `nextAvailableClusterTypeVersion`. `operation.progress` and `operation.stages` are "present only on get-by-id with `includeStages=true`".
- The standalone fake's delayed create fixtures emit the legacy runtime event stage so Terraform's timeout diagnostics still exercise it.
- `securityGroups` is always present, `[]` when there are none. `tags` and `systemTags` are required, "{} when there are none". `clusterTypeName` is on every answer, writes included. `sshAccess` is never on a cluster, only on `listClusterSshAccess`.
- While a scale is in flight a pool carries `targetNodeCount` beside the old `nodeCount`, and the key goes once the pool settles. A scale is checked against the bound version's pool bounds.
- A settled scale-down removes marked machines first, then unready machines, then the newest machines. Only unit tests can mark machines in the fake. Surviving machines keep their IDs, and later growth allocates fresh IDs even after a pool reaches zero.
- An operation's note becomes the cluster's `stateMessage` and the operation's `message` on the first read that sees it in flight. The answer to the write that started it carries neither, and a kind stack writes no message in flight. An operation that failed or was cancelled carries the cluster's `stateReason` and `stateMessage`, and a succeeded one carries neither. A cluster never settles `failed` from `active` under one execution, so `finish` panics on it.
- Health reads `unknown` until a health writer has observed the cluster, with a reason while it's created or deleted, and `healthy` with `observedAt` once it settles. A kind stack runs no writer.
- A cluster of a `walkthrough-` type brings its own control-plane pool, as the clusters of the hardware runs do. It has no `controlPlane.hosted`, its endpoint is the URL alone, and with `-workload-nodes` its pools hold reservations.
- `controlPlane.hosted` is absent while `creating` and never published partially. `controlPlane.endpoint` is derived from it and has no CA certificate. It can appear only after the cluster is `active`, which `fake-endpoint-late` copies until the harness publishes it (`clusterEndpointHarness`).
- Metadata can change in any state but `deleting`. An absent PATCH field is left alone and an empty string clears it. `securityGroups` on its own is accepted on an `active` or `failed` cluster until a delete is accepted, answers 202, and leaves the cluster `updating`. `[]` detaches everything, so it needs no interface for a group to go on. A cluster type marked `noGroupInterface` has none, and naming a group for it is a 422.
- A pool's `labels` and `taints` are the cluster's own. A create copies them from the source pool unless its `nodePools[]` entry sends either, which replaces that field as a whole. `nodePools` on a PATCH goes on its own, needs an `active` cluster, and changes each field it sends. An entry equal to the pool's set is skipped, and a request that changes nothing answers 200. Otherwise it answers 202, the cluster reads `updating`, and each changed pool carries `targetLabels` or `targetTaints` until it settles. A failed or cancelled change settles `active` with every pool's sets as they were.
- An unchanged `storage.ceilingGiB` isn't a raise, so any state takes it.
- There's no kubeconfig create. The platform issues one after the cluster turns `active`, so the fake holds it back a few reads. Until then the list is empty and the read is the 404 the contract calls transient. Metadata uses a stable `kc-` identifier and UUID, and its self link points to the cluster's kubeconfig download. The YAML download uses `application/octet-stream`, `Content-Disposition: attachment` and `Cache-Control: no-store`.

## Paging

The lists don't page alike, and that's deliberate. Each declaration in `pager.go` follows its operation's contract, or the real handler where the two were measured to differ. Making them agree would let a provider that pages one route like another pass. What they share: a list longer than one page has its later rows only behind the cursor or the offset, and pages are small, so a handful of objects spans several and a provider that reads one page and stops fails.

- Routes supporting both paging styles use offset when `offset`, `limit` or `includeTotal` is present, even empty. A bare request uses the cursor shape. The normal offset path refuses mixed styles and out-of-range values with 422, echoes `offset` and `limit`, and includes `totalCount` unless `includeTotal=false`. It never returns a continuation token.
- The global projects and organizations lists always use the one-row offset path. They echo a positive requested `limit` and always return `totalCount`. This copies the one-row pages observed on API v1.3.0-rc.5. Advancing by the echoed limit skips rows. Organizations refuse mixed paging before applying status filters. Global projects ignore cursor parameters.
- The cursor path has no `totalCount`.
- A foreign cursor is a 422 with the reason under `details` on the networking routes using `networkingCursor`, and a 400 on the storage routes. VPC and address-pool lists have separate cursor rules.
- The cluster type list never implemented the cursor. A bare request or empty `pageToken` gets the first page with no token. A nonempty `pageToken` returns 400.
- Wherever `pageSize` is checked (`sizeChecked`), zero asks for the default. An explicitly empty `pageSize` on the instance group list returns 422.
- The instance list caps `pageSize` and `limit` at 200, and a larger one is a 422, not a clamp.
- The kubeconfig list's `total` counts every page.
- The cluster and instance group lists always include their collection key and answer `[]` when empty. The upstream API models at revision 393733a09 declare ``Clusters []Cluster `json:"clusters"` `` (`services/compute/internal/model/model.go:954`) and ``InstanceGroups []InstanceGroup `json:"instanceGroups"` `` (`services/compute/internal/model/instance_group.go:602`) without `omitempty`, so a nil slice encodes as `null`. A provider requires both keys and reads `null` and `[]` as empty.
- Cluster type versions support optional offset paging and return the whole history on a bare request. Regions and attachments return the whole list. None of these routes issues a `nextPageToken`.
- Webhook deliveries take `limit` from 1 to 200, 50 by default. A malformed query string, a repeated parameter, an invalid subscription UUID, an out-of-range limit or an undecodable cursor returns 400. An empty `cursor=` reads as absent.
- Lists answer in id order unless noted, so plans stay quiet.

## Churn

The fake answers the same bytes for an unchanged object, so a plan after a refresh can only fail on something the provider did. A live object doesn't hold still, so an object whose id carries `churnsOnEveryRead` is varied on every GET, in the fields the contract says the platform moves on its own and in nothing else (`churn.go`). A webhook subscription carries the marker in its endpoint URL, a credential churns through its service account, and a VPC binding through its owning cluster.

What moves: `updatedAt` on marked objects and on nested objects that already have that field, a file store's `etag`, a cluster's health and its `expiresAt`, with unset fields as explicit nulls as API v1.3.0-rc.5 answers, hosted control plane replica readiness, the presence of available upgrades, a pool's `targetNodeCount`, an instance group pool's ready counts but never `desiredCount`, a credential's `lastUsedAt` and `lastUsedIp`, a webhook's delivery health, and the order of lists the contract gives none for. A cluster's `state` never churns: a cluster read `failed` plans an update, and the `watchdogFails` marker covers the watchdog case.

## Instance groups

- A pool answers `desiredCount`, not the request's `size`. `readyCount` and `notReadyCount` are read live from the reservation, so they're there in flight beside a `desiredCount` that is already the new target. A pool created at size 0 holds no reservation and has no counts.
- While hosts are taken, a pool reads its `reservationId`, `hostsFired` and a `reservationPhase` of `acquiring` and then `reserved`. The phase and `hostsFired` go when the group settles, and the id stays. The answer to the create has none of them. Hardware runs in November 2026 recorded this.
- `progressUpdatedAt` is in flight only. It's absent from the answer to the create or scale that starts an operation, set from the first read while a pool with hosts reports progress, and cleared when the group settles. A group of size-0 pools never has it.
- `executionId` is present in every state but `active`, and in `failed` only when an execution was attempted.
- A failed create carries its message twice, as `stateMessage` and `statusReason`, beside `stateReason`.
- `sshAccess` is required and `[]` when there's none. Each key sent is registered as an `ssh_public_key` credential, and a read answers references, never keys. A reference sent is kept as it is. The same key, trimmed, makes the same reference.
- A scale needs the settled `active` state. On API v1.3 the refusal has no top-level reason and one `CONFLICT_IN_USE` detail. API v1.4 writes the reason at the top level too, and calls quota accounting still settling `CONFLICT_STATE`. The fake answers v1.3's shape, which the drift check compares it with, unless the display name carries `fake-api-v1.4`.
- A scale must exceed the pool's settled count, since "scale down is not yet implemented" (422). When `desiredCount` and the count the reservation holds differ, a scale is a 409 `POOL_COUNT_MISMATCH` unless it sends the held count. That correction sets `desiredCount`, provisions nothing, leaves the group `active`, and can't share a request with a grow. A pool that holds no hosts is a 409 `POOL_EMPTY`.
- A create that fails after its first pool's hosts started provisioning keeps that pool, its hosts `degraded`, until the group is deleted. Every other pool with hosts is given back, reading `reservationPhase` `releasing` and then `released` while the group is still `creating`. Then the group reads `failed` with the phases cleared. `fake-create-fails-fired` runs this (`rollBackUnfired`).

## Instances and power

- A live host answers its hardware inventory and its health with `observedAt`, `expiresAt` and a null `reason`, as hardware does. Its `reservationUuid` is its pool's.
- Instances are derived from their group on every read, never stored. A group still `creating` has none. Each host has one Ethernet interface with `macAddress` and one InfiniBand interface with `guid`, and its Ethernet address is the one a grant to its group resolves to.
- A narrowed grant selector is checked group-wide: it must match an interface somewhere in the group.
- A power action's 202 answers the instance as submitted. A second action inside the guard interval is a 409 `POWER_ACTION_IN_FLIGHT`, with the wait in `Retry-After` and `details[0].metadata.retryAfterSeconds`. A machine with no power control is a permanent 409 `POWER_ACTION_UNSUPPORTED`. A later failure shows as `lastPowerActionError`.

## Webhooks

- A signing secret is answered once, by the create or rotate that set it, and never by the list. The harness store read is how a test proves a rotation changed it.
- There's no get and no update.
- A rotation keeps only the most recent previous secret for 24 hours unless overlap is disabled. The list always includes `previous_secret_expires_at`. It is null outside the overlap window.
- The platform turns a subscription off after sustained delivery failure and nothing turns it back on. It stays listed with `is_active` false and `disabled_at` set, and rotate and delete still work. The fake sends no events, so the harness disables one at `POST /_harness/webhooks/{id}/disable`.
- `next_attempt_at` is on every delivery row and never cleared once a delivery settles.

## Upgrades and organizations

- `upgradeCluster` moves one step to the next `available` version, skipping drafts and deprecated ones, and only from `active`. A failed upgrade isn't retryable through it. Its checks run in the service's order, which decides the status when a request breaks two rules.
- A later type version can bring a pool. It's created when an upgrade into that version lands, which moves the cluster's node total though no pool the configuration names was scaled.
- An organization get and a full list row always carry `description`, `version` and both counts (API v1.3.0-rc.5).

## Harness guard

Loopback isn't private: any local account or browser page can reach 127.0.0.1, including through DNS rebinding. So `guard.go` requires a loopback Host value with the listener's port, refuses requests with `Origin`, `Sec-Fetch-Mode` or `Sec-Fetch-Site` set, and every run makes its own secrets. They're written to a file created 0600 that must not exist yet, since one already there could be another user's symlink. Secrets are compared in constant time and exactly, never by prefix.

- The token mint is anonymous, and a request carrying a bearer header is refused.
- There are two client secrets for one client id, so the suite can rotate mid-run.
- Fake service-account secrets have a fixed prefix that the acceptance log checks use to detect a leak.
- The project-scoped credential is refused what API v1.3.0-rc.3 refused one: every route under `/organizations/{orgId}` and another project's routes are a bare 403, and the flat lists show only its project and organization.
- `/_harness/requests` counts a request before serving it. The request log reaches its file through a pipe, so it can lag behind an apply.

## Assumptions

Nothing recorded the real answer for these, so the fake guesses.

- A webhook subscription's 404 wording.
- A peering can be created in a project being deleted. Its VPC needs a cluster, which that project refuses, so it was never tried.
- Every parent kind's create 404 carries `NOT_FOUND` details.
- The wording of a parent's 409 refusing a child.
- A list answers its parent's 404 before it reads paging parameters.
- The VPC list's cursor is lenient. An unparsable token starts at the first row, and a numeric offset beyond the list starts at the end.
- `listProjectsInOrg` answers the bare 422 networks do, and pages its cursor like them. The service account and credential lists page the same way.
- The cluster and instance group lists may omit an empty collection.
- `listClusters` answers a foreign token with a 400 and an out-of-range `pageSize` with a 422.
- The organizations list includes every organization for the fake's token.
- Every host is `running` and `healthy`, except a deleted record and a host of a partly failed group, which reads `degraded` with no address.
- The wording of `lastPowerActionError`.
- A power action outside the vocabulary is a 400.
- The webhook list is newest first.
- An omitted webhook event filter reads back as an empty list, and a filter reads back in reverse order.
- A delivery history page holds fewer rows than `limit` asks for.
- A webhook id that isn't a UUID is a 400.
- A webhook URL that isn't absolute http(s) is a 422.
- An instance group delete while `updating` answers as one while `deleting` does.
- A kept pool's `degraded` hosts count as not ready.
- A group whose failed create kept a pool reads `stateReason` `INTERNAL`.
