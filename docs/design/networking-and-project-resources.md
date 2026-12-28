# Networking and project resources

This doc holds the platform behaviors and contract rules that the project,
security group, subnet, VPC peering, VPC security group binding, network,
instance group and webhook subscription resources rely on, plus the teardown
reads and replacement guard they share. Each item looks wrong in the code or
is a guard that must stay. The code is in `internal/provider`.

## Projects (`resource_project.go`)

- A create doesn't wait: the platform inserts the project `active` and
  `ProjectStatus` has no in-progress create state. A delete waits for the
  first 404, because a `deleting` project still holds its id.
- A project has no tags, so it carries no create token. The id derived from
  `create_token` proves that a project is this configuration's. With an id of
  its own, only `adopt_uid` does.
- `deleteProjectInOrg` answers 409 both for a project already `deleting` and
  for one that still holds clusters. A project reports `status`, not `state`.
- The contract refuses an empty PATCH, so a `timeouts`-only update sends
  nothing.
- A project is locked to the region it's created in, so `region` replaces.
  One made before that reads back with no region. `planRegion` keeps the null
  and refuses a configured region, because the platform refuses a region on
  an update and one that sent none would read the null back and fail as
  inconsistent.
- `findProject` resolves a bare import id from the project list, the only
  project read a project-scoped credential can make. `search` matches
  substrings, so only an exact id counts. An id is unique only inside an
  organization, so every page is read and a second match is an error rather
  than adopting, and later deleting, the wrong project.

## Project holdings (`project_holdings.go`)

- A project delete removes nothing the project holds in the regional
  services. The contract's `deleteProjectInOrg` says its networks, subnets,
  VPCs "and the like" key the project id and "remain addressable under the
  new project", and that "deleting a project does not free quota". Only
  clusters hold the delete up.
- So a destroy refuses a project that still holds objects, or whose lists
  couldn't all be read, unless the provider block sets
  `delete_nonempty_projects`. It's a provider setting because the provider
  block is read when the destroy runs, and a resource attribute counts only
  once an apply has written it to state.
- Subnets are listed per network and peerings per VPC, so the network or VPC
  stands for them.
- A cluster's own network, every VPC and a VPC's default security group are
  the platform's. They go with their owner and the tenant API won't delete
  them, so they never refuse a delete. The contract's VPC schema says "there
  is no tenant create/PATCH/DELETE for a VPC", so a VPC counts as owned
  whether or not `ownerKind` is set.
- An owner is found by its uid or its id. The contract has a network's
  `clusterId` carry the cluster's uid, and the fake has it carry the id.
- An owned object whose owner is still listed, or whose owner's list failed,
  isn't named. One whose owner is gone is a leftover.
- A cluster's VPC can stay listed for about a minute after the cluster's
  delete finishes, then go by itself. So `awaitLeftovers` lists the
  leftovers' kinds again until none is left outside `deleting`, and only
  then warns. The wait takes at most half of what's left of the destroy's
  deadline, so the project's DELETE and its wait keep the rest. A kind whose
  list fails keeps its rows in the warning.

## Security groups (`resource_security_group.go`)

- Rules are evaluated first-match in list order, per direction. So `ingress` and
  `egress` are ordered lists, never sets or one list with a `direction`.
- There's no rule resource on purpose. `rules` is replaced wholesale, so a
  per-rule resource would race with itself.
- An omitted `rules` keeps the platform's current rules and empty lists clear
  them, so both lists are sent with every change.
- A `failed` group takes a PATCH, which is how a change that didn't render is
  repaired. The group reads back with the new rules while they aren't in
  force, so a refresh that reads `failed` plans an update that sends them
  again. The apply refuses if the rules changed since the plan, so it can't
  put older ones back. A VPC's binding works the same way, and its destroy
  takes a `failed` VPC too.
- A group still applying an earlier change refuses a PATCH. The PATCH is the
  whole desired state, so it's resent once the group settles.
- `sourcePortRange` on an `icmp` rule is a 422, so `ValidateConfig` rejects it
  before an approved apply starts.
- Every create sends an id, which makes a retry safe: a repeat is a 409, since
  there's no idempotency key header.
- A `deleting` group still holds its name, so the delete waits it out.
- A delete 409 doesn't say what holds the group. `nameTheHolders` reads the
  attachments on that path only and adds a warning, never replacing the
  platform's error. A failed cluster holds its groups for good.
- The contract answers a repeated delete of a `deleting` group with 204, not
  409, but a 409 is read too. "Only `active` and `failed` are deletable".
- The platform stores `"80-80"` as `"80"`, so `rulesFrom` keeps the
  configured spelling.

## Subnets (`resource_subnet.go`)

- There's no `updateSubnet`, so every attribute replaces, and renaming one
  tears down its CIDR allocation. The contract says `cidr` "must not be
  supplied".
- `allocate_gateway` isn't in the response. After an import a populated
  `gateway` proves it was set, and on a routable pool (`poolIsRoutable`) an
  empty one proves it wasn't. Otherwise it stays null and
  `replaceUnlessUnrecorded` records the configured value without replacing.
- `exclude_ranges` takes a single IP, a CIDR or a range for the same
  addresses, and the read can respell them, so `replaceExcludeRanges`
  compares addresses and a configured list is kept.
- A cluster-provisioned subnet reads back with no `addressPool`. Dropping the
  configured value would plan a replacement nobody can make.
- A subnet declares no `updating`, so that value stops a wait as a newer API.
- A create is refused while its AddressPool isn't active. A `creating` or
  `updating` pool is waited for, a `deleting` or `failed` one is reported.
- The platform checks `prefix_length` against the pool's `minPrefixLength`
  and `maxPrefixLength` only at create, which can be hours into an apply
  that creates a cluster first. `checkSubnetFitsPool` refuses it at plan
  from the pool's read. Only a new subnet, or one replaced onto another pool
  or size, asks, because an existing subnet keeps its size whatever the pool
  says now. The pool doesn't report its free space, so a pool too full for
  the size still fails at create with `INSUFFICIENT_CAPACITY`.
- A new subnet's `address_pool` has to be a path that the API takes on create,
  and `checkSubnetPoolURI` refuses anything else at plan. A row can hold a
  full URI or a bare id. To compare those, `addressPoolRef` reads both. A URI's
  segments arrive unescaped and go into a request path, so it
  accepts only plain path segments.

## VPC peerings (`resource_vpc_peering.go`)

- Each side declares its own peering, and traffic flows only once both exist.
  `state: active` means this side is applied, not that anything is
  reachable, so `counterpart` warns after every create.
- `counterpart` reads the remote VPC only when it's in this peering's region
  and project, and its warnings go through `redactDiagnosticText`. A failed
  read is never an error. Any active mirror wins over list order.
- There's no `updateVPCPeering`, so every attribute replaces. That isn't
  guarded, since it leaves the counterpart alone.
- The create schema has `additionalProperties: false`, so a body built from a
  GET is rejected.
- A 504 can leave a committed peering in `creating`, so the read must find
  this id and token before waiting.
- The platform answers `remote_vpc` as a URI. State keeps the configured id
  while it names the same VPC.
- `systemTags` stays out of `tags`, or every plan would remove it.

## VPC security group bindings (`resource_vpc_security_groups.go`)

- A VPC has no create and no delete, so the binding is a resource under the
  VPC's id. One call, `setVPCSecurityGroups`, replaces the whole list, so
  create and update are the same write. It answers 202 with the binding
  already committed, so `apply` writes state before it waits.
- An empty list reinstates the VPC's default group, and nothing detaches
  every group, so that's all a destroy can do. Skipping it would leave the
  groups enforced on a VPC Terraform no longer tracks.
- A VPC with no default group refuses the empty list with a 409. `leaveBound`
  then warns and drops the resource from state, because an error would leave
  a destroy only `terraform state rm` gets past. `leftOnVPC` records the
  groups so a delete of one in the same run waits for the VPC to go.
- `CONFLICT_IMMUTABLE` on the write is a VPC off the `nico` backend. The
  message doesn't name the backend, so `apply` adds a warning that does. The
  other 409s are a change in flight or a VPC being deleted, and say so.
- A VPC has one binding and the platform has no conditional write. Delete
  reads the VPC and clears it only when `destroyVerdict` finds the list this
  instance last read, in order, because another order is another filter.
  Each write is recorded in `bindingLedger` with a token that private state
  keeps too. A replacement's new instance starts without that token, which
  is how the old instance's destroy knows the newer write isn't its own,
  even when `-replace` wrote the same groups. `hold` keeps this run's other
  writes to the VPC out between the read and the clear. A write from
  anywhere else in that gap is still overwritten.
- A destroy plan shows no provider text, so the ModifyPlan warning is its
  only notice that the default group comes back. A schema that
  `plannedReplacements` can't read counts as a replacement, since a warning
  is the cautious side.
- From API v1.3.0-rc.4, a VPC with no subnet prefixes, or more than 16, has
  no default group. The default is the group whose `ownerKind` is `vpc` and
  whose `ownerId` is the VPC's uid. A binding can replace the default in the
  VPC's own list, and the security group list has no owner filter, so
  `defaultGroupOf` reads every group in the project.
- The refusal's reason, `CONFLICT_IN_USE`, is shared with other refusals.
  `refusedForNoDefault` tells this one apart by its message.
- A VPC left bound goes when its owner finishes deleting, usually in the
  same destroy, and Terraform doesn't order the two deletes. So
  `releasedByLeftVPCs` sends a group's delete again while those VPCs alone
  hold it. A VPC tearing down holds the group but isn't listed among its
  attachments, so an empty attachment list counts. Anything else holding
  the group ends the wait with the refusal.

## Networks (`resource_network.go`)

- `Network` is a union on `type` whose branches share almost nothing. So the
  fabric is a block and `type` is derived from it, and a wrong combination
  fails validation instead of answering 422.
- Every fabric attribute is immutable and the platform can default it, so
  each is Optional and Computed. A null would plan a replacement.
- The contract's 409s on a delete are a read-only network and one that still
  has subnets, and neither is waited on. A 409 is taken for a running delete
  only while the network reads `deleting`.

## Instance groups (`resource_instance_group.go`)

- The contract calls `nodePools` immutable and also defines
  `scaleInstanceGroup`, which changes it. The API only scales up, so growth
  is in place and a shrink replaces the group.
- `scaleOnce` resends a scale on two answers, and the platform writes nothing
  on either. A lifecycle 409 on an `active` group is quota accounting
  settling, which the contract says clears within seconds. On a `creating`
  or `updating` group it's another operation in flight. An HTTP 503 can
  report a pool size the platform couldn't confirm, which can clear by itself.
  Other 503s need operator action, so the provider only retries within the
  provisional failure window.
- API v1.3's contract calls the lifecycle 409 reason-less, and the service
  writes `details[].reason` `CONFLICT_IN_USE`. v1.4 writes `CONFLICT_IN_USE`
  and `CONFLICT_STATE`, at the top level too. `isLifecycleConflict` takes
  both.
- The contract on a refused delete: "the group is in `updating` or `deleting`
  and cannot be deleted yet." and "Clients SHOULD retry after the group
  reaches `active` or `failed`."

## Webhook subscriptions (`resource_webhook_subscription.go`)

- The platform picks a subscription's id, so a create whose answer is lost
  can't be read back by a name the provider chose. The next create finds the
  subscription by its URL and event types, refuses, and gives the `adopt_uid`
  line. A secret can't be compared, so a takeover rotates it first.
- An empty `event_types` means every event, the same as none, and the
  platform answers both as an empty list. So a read records null and
  `everyEventIsUnset` refuses an empty set.
- The filter declares no pattern, but the event catalog refuses a type
  outside `eventTypePattern`, so such a filter matches nothing. Whether the
  platform accepts one is an assumption, so `eventTypesInCatalogForm` warns
  and doesn't refuse.
- Repeated delivery failures disable a subscription permanently. Replacing it
  needs a configured signing secret and creates a new subscription ID.
  Read the delivery history before replacing it, since deleting the old
  subscription removes its history.

## Reads during teardown (`teardown_read.go`)

When a delete starts, the platform blanks a group's and a cluster's SSH users
in the same transaction that sets `deleting`, and a failed teardown leaves
them blank. Written into state, the blank is a replacement the guard refuses,
which stopped `terraform plan` and `terraform destroy` mid-delete. So in a
released state, `failed` included, a blank answer keeps a previously known
value. The read sets `releasedKey` when it keeps that value. In `failed` it also
warns. When the configuration then drops those SSH users, the plan reads the
marker and allows the change in place.

Cluster node pools remain until the delete reaches `deleted` in API v1.3.0.
The provider marks released states only for clusters and instance groups.

If a released cluster or instance group stops reporting its VPC, this
provider run remembers the held VPC by region, project and ID. The VPC data
source can then return its identity and warn on a matching service-level
404 so the teardown can finish. A missing VPC without that held identity
remains a data source error.

`warnHeldVPCWrite` warns rather than errors, because the pre-destroy refresh
is a plan. A 404 means a missing VPC only when the message names it, as API
v1.3.0's `not found: vpc "<id>"` does. A missing remote VPC is a 422 told
apart only by its message.

## Replacement guard (`replace_guard_resource.go`)

`allow_replace` never reaches the platform. State takes it from the plan and
keeps it through reads and failed updates.

Terraform plans a tainted object's replacement as a create, and `terraform
destroy` runs that same plan to refresh. So `createGuard` warns, not refuses,
for an object a Terraform apply made: a cluster with this provider's create
token, or an instance group, which has no tags. See "Resuming a create" in
`shared-lifecycle.md`.
