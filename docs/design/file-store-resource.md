# File store resource design

This page lists the platform behaviors and design reasons a contributor needs before changing the file store resource in `internal/provider/resource_file_store.go`. Each entry is something the code relies on that it can't show by itself. The steps it shares with other resources are in [shared lifecycle](shared-lifecycle.md).

## Schema

- Capacity is expand-only on a settled store, by the provider's choice. `capacity_gib` isn't RequiresReplace, because that would turn a smaller number into a destroyed store and an empty new one. `ModifyPlan` refuses the shrink. That also stops a destroy, for example when a killed expansion landed and the configuration went back, so the error names the size to set first. A replacement planned for another reason is a new store, so a smaller capacity passes there.
- A store whose last change failed takes any size, and the platform decides. The store reads back the new size at once, so neither state nor a read tells which size is in force, and a killed apply can't record it. API v1.3.2 refuses a size below measured usage (`CONFLICT_CAPACITY_BELOW_USAGE`) but doesn't measure usage yet, so in practice it passes every size on. No supported storage backend applies the size to a store as a cap, so a smaller one deletes nothing. The plan warns, because Terraform plans before a destroy too and a refusal there would block it. The platform doesn't say whether the size or a consumer failed, so at an unchanged size the warning gives advice for both cases.
- `refuseGrownStore` stops a smaller size when the store as just read has settled above it. That happens when an expansion lands after the plan was saved, or after the state that `-refresh=false` uses. It also runs before an update is sent again after a wait. A store that settles after the last read has a new etag, so the platform refuses the write.
- `share_type` can't change, so it replaces. The update type carries the field only so that sending it gets a diagnosed `409`, and `Update` never sends it.
- `consumers` is a map keyed by `ref`, which the platform enforces as unique and keys `consumerStatus` by. The platform declares no order.
- `resolved_addresses` is a set. The platform normalizes addresses, declares no order, and reports an address under every entry that resolves to it.
- `export_locations` is sorted in Read, because the platform declares no order and the preferred location can move. A change to consumers or capacity sets the platform reconciling, which can republish locations, so both export attributes are planned unknown for it.
- Only `state` is stored. `stateMessage` and `stateReason` come and go with no user write, so storing either would turn a refresh into a diff. A failed wait reports them.
- `ValidateConfig` checks the consumer rules the platform answers `422` to, with one diagnostic per entry. `network` is required on an `instanceGroup` entry and refused on an `ipAddress` one, and `mac_address` goes with `ethernet` and `guid` with `infiniband`, which has no MAC address.
- Consumer values come from the response, which lets refresh expose drift in the grant list. Reads can omit the historical consumer defaults of `ipAddress` for type and `rw` for access. The provider keeps those defaults in state when the fields are absent.

## Create and settling

- A file store has no tags, so it carries no create token. The id derived from `create_token` proves that a store is this configuration's. With an id of its own, only `adopt_uid` does.
- A `504` can follow a committed create, and then names the store in `details[].metadata.fileStoreId`. The store is recorded and waited out, because a retry would answer `CONFLICT_DUPLICATE`.
- A `failed` store keeps `reconciling: true`, so `fileStoreApplied` reads `reconciling` only on an `active` store.
- An `active` store can still be applying a change. A grant shows as a consumer in `creating` or `deleting`, and an expansion only as `reconciling`. A change that failed leaves the store `active` with a reason, which the contract says to treat as terminal.
- The wait is on the store, not its consumers. A grant that resolved to no address settles the consumer `failed` while the store is `active`, and `GROUP_MEMBERSHIP_DRIFTED` is reported as `failed` while the grant is still enforced. Both happen when an instance group scales, so they're warnings.

## Update

- Optimistic concurrency is an `etag` in the body, not an `If-Match` header.
- `consumers` is sent only when it changed or a group drifted. Sending an `instanceGroup` entry again resolves the group again, and a capacity change must not change who can mount.
- A group recreated under its id since the refresh still reads as granted, and sending `consumers` would grant whatever group holds the id now. So `grantsStillAllowed` judges the grants against the live store before the PATCH, and `sendUpdate` judges them again before each resend.
- The platform refuses an update while the store is `creating`, `deleting` or `failed`, or while a capacity change or the reconcile sweep is still settling its quota. `sendUpdate` waits out `creating`, sends once more after a pause when the store reads `active`, which covers the quota causes, and reports `deleting` and `failed` at once. The reasons it waits on are under busy conflicts in the shared lifecycle page.
- A change that failed leaves the store `active`, and any accepted update starts the unfinished work again. So the write permit takes a store whose change stopped (`ChangeStopped`) and waits for one still running. The operation's status tells them apart: a failed revocation can leave no reason on the store, and a running retry can still show the old one on the consumer.
- The refresh keeps an undelivered change in private state (`stoppedChangeKey`), because the store reads `active` with the configured values. The next plan is an update that sends them again. It leaves the consumers out unless they changed, because any accepted update applies every unfinished grant and revocation.
- The platform moves the etag whenever it settles something itself, such as a create or its own repair of a grant. An update takes the etag of the last read before it, unless that read shows a change in a field an update writes. Then the old etag stays and the platform answers `CONFLICT_VERSION`, which arrives in `error.details[].reason`.
- A `422` to a re-send that only drift asked for is the one refusal `patch` settles. The rest of the change goes without `consumers`, and the refusal is kept in private state so the next plan doesn't propose the same re-send. If the PATCH without `consumers` is refused too, that answer is about the user's change and is reported.

## Consumer grants

These are the rules `file_store_grants.go` relies on.

- The platform resolves a group again on its own freshness interval. Sending a drifted group's entry again forces it at once.
- A re-send the platform refused is remembered in private state against the addresses the group had then. While they haven't moved, the plan warns and doesn't propose it again. A re-send carries every entry, so a new refusal is added to the ones already held. Private state that can't be read counts as nothing refused.
- `GROUP_NO_LONGER_GRANTABLE` means the group is being deleted or its id now names another group, so the entry must not go again. The verdict comes from the platform's report, not the configuration, and `terraform destroy` runs a normal plan first, so the plan only warns. `Update` refuses before it sends anything, even when the keys it resolved to equal state, because a drifted group in the same map still asks for a re-send and that carries the ungrantable entry with it.
- A replacement the configuration causes is refused at plan, since its delete would come before `Update`'s refusal. One that Terraform forces with `-replace` or `replace_triggered_by` reaches the provider as an update, so the plan only warns.
- A create with no `consumers` leaves the field out, which the contract documents as the way to ask for a store nobody can mount yet.
- `grantEnforced` decides what a destroy warning names. The contract says "A drift report never widens or narrows a grant": a `failed` verdict from the drift sweep writes only the state and the reason, and the sweep examines only entries that authored addresses. So `GROUP_MEMBERSHIP_DRIFTED`, `GROUP_NO_LONGER_GRANTABLE` ("the grant is not altered on its own"), `GROUP_MEMBER_SET_EMPTY`, `GROUP_NO_READY_HOSTS` and `NETWORK_MATCHED_NO_INTERFACE` on an entry with addresses leave the grant enforced. The same reasons with no addresses come from a first write that authored nothing.
- "While that repair is under way the entry reads `creating` with no reason at all", and a first grant not yet applied reads the same. So `creating` with addresses may or may not be enforced. `GRANT_ENFORCEMENT_UNAVAILABLE` is a consumer that "cannot be enforced". `deleting` is a revocation the configuration already asked for.

## Delete

- An `active` store that still lists consumers refuses a delete with `409`, so `Delete` detaches them first. The contract's `force=true` removes the record without contacting the storage backend and leaves the data in place, so the provider never sends it.
- `Delete` reads the live store first. A store still `creating` refuses both the detach and the delete, and `-refresh=false` leaves state blind to a consumer attached elsewhere.
- The detach takes access away once accepted. From then on `recordDetach` writes state from the store, and a later failure says the consumers were detached.
- The detach body carries the unchanged capacity, because the contract requires an updatable field and an etag-only body is a `400`.
- The delete is refused while a change is still being applied, so the detach waits for the revocations, not only for the list to empty.
- `deleteOnceIdle` retries a `CONFLICT_IN_USE` refusal only while the store is `active` with nothing attached. The contract's causes there are a change still being applied or a missing export being checked again. An active store with no recorded namespace looks the same and never clears, so the timeout ends it.
- The contract answers a DELETE of a store already `deleting` with `204`. A `409` from a store that reads `deleting` is taken the same way.
