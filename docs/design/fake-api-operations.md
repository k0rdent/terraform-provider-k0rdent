# Fake API operations

Platform behavior the fake API in `internal/k0rdent/fake` copies on purpose.
Each item would look like a fake bug, or break parity if changed.

## Display-name markers

A marker stands for platform state a client can't create. It rides in the
display name because every object with a waiter has one, and the provider
doesn't manage a subnet's tags.

- `fake-watchdog-fails` (`main.go`) settles a cluster's create `failed` with
  reason `TIMEOUT`, then turns it `active` on its own a few reads later, as
  the contract says a cluster the watchdog failed may.
- `fake-pool-short` provisions one host fewer than each pool asks for, which
  is what a scale that found no candidate hosts leaves behind.
- `fake-scale-settling` refuses the first two scales with the 409 of quota
  accounting still settling, then admits the same request.
  `fake-scale-unconfirmed` does the same with the 503 `UNAVAILABLE` of a
  pool size that can't be confirmed.
- `fake-pool-metadata-fails` (`pool_metadata_writes.go`) fails a cluster's
  `nodePools` change and settles it `active` with the pools' previous
  labels and taints, as a change the cluster's template can't take does.
  The cluster and operation report `INVALID_CONFIGURATION`, with the detail
  in the message.
- `fake-pool-metadata-rollback-unconfirmed` settles a failed or cancelled
  `nodePools` change `failed` with reason `INTERNAL`, as the contract says
  when the previous sets can't be confirmed back in place.
- `fake-pool-metadata-cancel-early` settles a cancelled `nodePools` change
  `failed` with reason `CANCELLED`, as a cancel that came before the change
  began to run does.
- `fake-legacy-reserved-taint` gives the `cpu-workers` pool the reserved
  taint `node.kubernetes.io/not-ready:NoExecute` at create, as a cluster
  built from a ClusterType stored before such keys were refused has. An
  update that leaves out that pool's taints is refused with 422.
- A cluster id carrying `no-subnets` gets a VPC with no network or subnet,
  as a cluster type with no subnets in its `networkSchema` does, so it has
  no default security group.
- `fake-busy-until-refused` (`busy.go`) holds an operation in flight until a
  busy write against it is refused, then lets it settle. A read count can't
  put the refusal inside the operation, since the create that starts it
  waits too.
- `fake-busy-at-first-upgrade` starts another run's operation when the first
  upgrade arrives. The provider settles the cluster before each upgrade
  step, so no request a test sends can land in that gap.
- `fake-cancel-loses` (`cancel.go`) answers the cancel 202 `cancelling`, then
  lets the operation succeed anyway. The platform does this when a cancel
  arrives too late.
- `fake-kubeconfig-expires` and `fake-kubeconfig-expires-opaque` give a
  cluster a TLS API with expiring bearer tokens and Kubernetes-shaped
  401 responses. The separate `fake-kubeconfig-reissue-denied` marker
  makes the second kubeconfig download return 403 `PERMISSION_DENIED`.

## Id markers

- A peering id carrying `fake-vpc-lock-lost` answers its first create with
  the contract's 503 for a lost VPC row lock: a generic body, no
  `Retry-After`, nothing written. The same id sent again goes through.
- The platform repairs a file store grant whose group membership moved. A
  consumer group id carrying `fake-drifts` turns that off, so the grant
  reads `GROUP_MEMBERSHIP_DRIFTED` until the list is sent again. With
  `fake-unknown-host` sending it again is a 422. With `fake-ungrantable` the
  grant settles `failed` with `GROUP_NO_LONGER_GRANTABLE`.
- A file store display name carrying `fake-expansion-fails` fails the next
  expansion while the store stays `active`, which the contract says a waiter
  must treat as terminal. Any later update starts the expansion again.
  `fake-expansion-fails-once` lets that second attempt succeed.
  `fake-revoke-fails-once` does the same for the first consumer taken off:
  the entry stays `deleting` with a reason, `reconciling` stays true and the
  store carries no reason of its own. `fake-update-settling` refuses the first update
  with `CONFLICT_IN_USE` and takes the same update sent again.

- A security group id carrying `fake-render-fails-once`
  (`render_failures.go`) fails the first render of a change to that group,
  and the first one that binds it to a VPC or a cluster. The object settles
  `failed` with the change committed, and takes the next write.
- The platform's own repair of a grant, like any change it settles, moves the
  file store's etag when it settles.

## Cancel

- A missing cancel `executionId` returns 400. When an operation is in
  flight, a different ID returns 409 with reason `CONFLICT_VERSION`, so a
  stale view can't stop a newer operation. A cancel with no operation in
  flight can return a general conflict.
- On API v1.3.1 a cancelled scale settles `active` with its old counts, no
  `stateReason`, an operation `cancelled` with reason `CANCELLED`, and the
  stateMessage "Scale cancelled, nothing changed." Other cancelled
  operations and scales marked `fake-scale-cancel-unconfirmed` settle
  `failed` with reason `CANCELLED`. The `fake-cancel-loses` case still
  completes the original operation.

## Service accounts

- Accounts are keyed by id alone, as projects are. One in another
  organization answers the same 404 as a missing one.
- `expiresAt`, not a stored status, decides whether a credential
  authenticates. A disabled account mints nothing.
- An unset description reads `null`, not `""`.
- Every built-in role includes self-service entries in its `permissions`
  array, so the fake returns that array populated.

## SSH key credentials

A read answers the SHA-256 fingerprint, never the key. Refusal is per key, so
one test can refuse its key's reads without touching another's.

## Harness store read

`storeRead`, behind the owner token, reads the store directly. The gateway
answers 403 under a missing project whether objects were deleted or left
behind, so only here can a test prove they're gone.

## Latency

`delayed` holds each `/v1/` request before the state lock, so concurrent
requests wait concurrently and a benchmark charges for extra requests.

## Networks, subnets and VPCs

- `vlan.id` and an InfiniBand `pkey` read back as written: `auto` stays
  `auto` and an omitted PKey stays omitted. The create workflow reports only
  the id and status, so nothing writes an allocated value back.
- A network that still holds a subnet refuses its delete with a 409. A
  cascade would hide a provider that deletes in the wrong order.
- An unset `displayName` or `description` reads `""` on a network and a
  subnet, and is left out on a security group and a peering. Unset `tags`
  read `{}` on all four. A network's `infiniband` object leaves unset fields
  out and can be `{}`.
- A subnet's `prefixLength` is checked against its pool's own bounds, not 1
  to 32. On create, `addressPool` requires a relative URI. A pool's is
  `/v1/regions/{region}/networking/address-pools/{id}` or
  `/v1/regions/{region}/compute/address-pools/{id}`. For example, set
  `addressPool` to `/v1/regions/r/compute/address-pools/tenant` or
  `/v1/regions/r/networking/address-pools/tenant`. `gateway` is
  "Server-populated when the parent AddressPool is routable and the create
  request set `allocateGateway: true`". `excludeRanges` is always present,
  `[]` when empty, on a subnet and an address pool.
- The address pool catalog holds 501 pools because the provider asks for
  the offset contract's largest page, 500. The filler ids sort between the
  named ones, so a sorted list ends on `vip` only when every page was read.
  The share type catalog holds three against a page of two.
- A VPC has no create operation. A cluster's or instance group's workflow
  makes it (`vpcForOwner`).
- `setVPCSecurityGroups` answers 202 and the VPC reads `updating` until the
  change is rendered. An omitted `securityGroups` is a 422, not "change
  nothing". A VPC with no default group refuses `[]` with a 409, and a `ufo`
  VPC refuses every binding with a 409.
- A peering's `remoteVpc` must be the full path
  `/v1/regions/{region}/projects/{project}/networking/vpcs/{id}` in the local
  VPC's region, with or without a scheme and host. A bare id is a 422. A
  remote in another project isn't looked up.

## Security groups

- An update changes "Only the fields present in the body". An empty string
  clears a field and an empty object clears every tag.
- A delete refuses a VPC's default group first, then a held group, then an
  unsettled one. The contract lists holders before state.
- Both rule lists are always present, `[]` when empty. `ownerKind` and
  `ownerId` are only on a group the platform owns.

## File stores

- Every 409 and 422 carries its reason under `details[].reason`, not at the
  top level (`storageError`).
- Capacity goes up or down. A size below measured usage is a
  409 `CONFLICT_CAPACITY_BELOW_USAGE`, and an unmeasured store takes any size.
  Only a test measures one, with `POST .../file-stores/{id}/usage/{gib}` under
  `/_harness`.
  A new size shows in `capacityGiB` at once while the backing storage catches
  up.
- An update is checked in this order: `shareType` present (409
  `CONFLICT_IMMUTABLE`), no field but `etag` (400), store not `active` (409
  `CONFLICT_IN_USE`), stale `etag` (409 `CONFLICT_VERSION`), then the values.
  `etag` is a body field and `If-Match` is ignored, as the contract declares.
  An empty string clears `displayName` or `description`.
- `consumers` is desired state, replaced whole, and one bad entry refuses
  the whole create or update. `consumerStatus` is a superset: a removed
  entry stays there as `deleting` until the backend confirms it. A grant
  settles two reads after its store, the contract's case of an `active`
  store still applying one.
- An `ipAddress` ref is "A single literal IPv4 address". An IPv4-mapped IPv6
  spelling isn't one, and `0.0.0.0`, the NFS export wildcard, is refused.
- An `instanceGroup` entry must name its `network`, since the platform never
  infers the fabric. A missing group is a 422, not a 404, because the
  addressed resource is the store. A group with no addressed member yet is
  refused with `group_no_ready_hosts`. A drifted grant keeps the addresses
  it still enforces.
- `reconciling` stays true on a `failed` store and after a failed expansion,
  so a waiter must stop on `state`.
- A `creating` store refuses a delete, `force=true` included. A plain delete
  of a `deleting` store is a 204. An `active` store that lists consumers, or
  has an expansion or a grant in flight, refuses a plain delete. A `failed`
  store's grants were never enforced, so they don't hold it.
- The list is newest first. Its `consumer` filter matches an entry's `ref`,
  never a resolved address. An unknown `state` or `shareType` filter value is
  a 422, not an empty page.
- `exportLocations` is absent until the store is `active`.

## Quota

`gpu_count` has no limit but is enforced, so it has usage and no headroom.
`cpu_cores` has a limit but isn't enforced, so its usage is absent, and a
provider that read that as 0 would report headroom nobody vouches for.
`node_count` is capped at the organization and, in the project read, at the
project, whose smaller headroom binds. The project read is a 404 for a
project the organization doesn't have.

## Assumptions

Where nothing recorded the platform's answer:

- Every role can be granted, with no check of the caller's roles or the
  role's tiers.
- A role list keeps each slug once, in first-given order.
- A scope target the organization doesn't hold is a 422. Folder ids aren't
  checked.
- `updateNetwork` is a PATCH like `updateSecurityGroup`: only present fields
  change and an empty value clears one.
- A subnet's `excludeRanges` reads back as `first-last` ranges. The contract
  doesn't say which of its three spellings a read uses.
- A file store settling out of `creating` takes a new etag. The contract
  doesn't say whether settling is a modification.
- A failed expansion keeps `reconciling` true but doesn't hold a delete.
- A refused group delete names VPCs before clusters in one message. A group
  both held and unsettled is refused for being held.
- The effective security group list gives the owner's groups first, then
  the VPC's, with a group bound to both once at the owner's position. The
  order is precedence. Only a cluster's own binding is included.
