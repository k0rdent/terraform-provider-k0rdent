# ADR 4: Resolve uncertain creates through ownership evidence

Status: Accepted

## Context

A transport failure can leave a create's outcome unknown. Another create sent without an ownership check can duplicate an object or adopt one made elsewhere. The platform makes a create safe to repeat only when it names its id: a second create with the same id answers 409 and makes nothing. An id can also be reused after its object is deleted.

## Decision

For a resource that accepts an `id`, every create names it. Resolve a lost or refused answer by reading the object back and comparing ownership evidence before adopting it. Bind each row to the object's uid as soon as the platform names it, and drop a row whose id now holds another object rather than adopting it. Record the id for generated IDs and confirmed ownership paths so the next run can settle it. An unresolved create with a configured ID records nothing and refuses adoption. A webhook has a server-assigned UUID. Its list-and-import recovery checks for an identical URL and event set before create.

Clusters, networks, and security groups can recover an interrupted create without import. The provider requires the platform to return the object's UID and an exact match for the configured `create_token`. An object with missing or mismatched ownership evidence requires import.

A token links a retry to its first create. The platform shows tokens on reads, so use a new `create_token` for each new object, including after a destroy. The provider requires the original token, scope, UID, and applicable claim checks before recording an object. A cluster claim requires all node pool IDs and counts to match the configuration. The provider applies supported in-place edits after recovery and before final success. The [cluster create request](../../internal/k0rdent/types.gen.go#L4914) accepts an API-server audit policy. The [cluster read response](../../internal/k0rdent/types.gen.go#L4670) omits it, so a retry cannot verify the audit policy on a token match.

### IDs derived from a create token

Network, subnet, security group, VPC peering, file store, and project can omit `id` and supply `create_token`. Their ID is `tf-` and the first 16 hex digits of SHA-256 over the project scope, region, resource type and token, in that order. Each UTF-8 value is prefixed by its byte length as an unsigned varint. A project's organization is its scope. A retry derives the same ID, checks it before POST, and uses the conflict read if another request wins the race.

A create that finds an existing subnet, VPC peering, file store, or project gives its import command and writes no state. If a create loses its answer and the ID was generated at random by this apply, a read can recover that object within the same apply. Subnets and VPC peerings have no tag update operation, and file stores and projects have no tag field. Each derived ID still locates the original object, and the provider still refuses duplicate reservations within one run.

Network and security group adoption rotates the object's create receipt, with either an explicit or a derived ID. A regular cluster claim transfers its receipt before returning success. An unsettled claim fails retryably with no new state row, leaving the original state copy intact. Delete compares the receipt and UID to the recorded values before sending a write. Within one CLI run, a delete and a claim take turns on an object from the ownership read to the platform's answer, so a claim can't land between a delete's last read and its request. Addresses of one provider share a lock in memory. Provider aliases share one through the reservation store, so they take no turns when that store can't open. Two runs that start apart never share it. Cluster, network and security group state also keeps a receipt digest for tainted replacements, whose delete plan can omit private data. An earlier copy loses permission to delete after the later claim completes its receipt transfer.

When both inputs are omitted, Create still chooses a random ID. The plan warns that a retry after lost state will choose another ID.

A network's create token is a tag anyone who can tag objects in the project can copy. Recovery requires the reported fabric settings to match the planned create. Omitting EVPN DNS servers asks for an empty list, and omitting MTU asks for no MTU. InfiniBand partition names and PKeys must match exactly, including omission. A backend that reports a different PKey requires import. Omitting the NVLink partition asks for no reported partition. An unrequested value or a PKey mismatch fails with "already exists", gives the import command and leaves state empty.

The provider can still claim a network when the platform chooses an EVPN VLAN or applies InfiniBand flag defaults. It warns when the platform reports values for those settings and the configuration leaves them to the platform.

A cluster create can return HTTP 201 with an unreadable receipt. The provider uses a read to confirm the cluster's identity before saving it.

## Rejected alternatives

Blind create retries, adoption by display name and immediate failure after a lost response. They can duplicate, capture or strand resources.

Requiring the create UID before an instance group can adopt would prevent
recovery with a plain apply if the runner disappears before saving the UID.
The ID is `tf-` followed by 64 bits from `crypto/rand`, written in hex.
Other callers can't predict the ID before our create lands.
[`create_converge.go:61`](../../internal/provider/create_converge.go#L61),
[`randomHex` in `derived_create_reservation.go:22`](../../internal/provider/derived_create_reservation.go#L22).

## Consequences

Each row keeps its object's uid in private state and in its `uid` attribute. Terraform plans the replacement of a tainted object with no private data, so the delete half reads the attribute. A network or security group also keeps `create_receipt_digest`, because create-before-destroy with an unchanged token claims the same object and the uid alone can't show that. A cluster, network or security group also keeps `create_token_digest`, a SHA-256 digest that shows whether another deployment has put its own token on the object. State from before that attribute reads null there. Until a refresh fills it, a tainted replacement binds the token it reads, as before. A row with neither uid is refused, since taking the live object's uid could delete another object under a reused ID. Tests simulate a lost response before, during and after the object is made.

Governed code: [create_converge.go](../../internal/provider/create_converge.go), [create_guard.go](../../internal/provider/create_guard.go), [own_object.go](../../internal/provider/own_object.go) and [create_finish_internal_test.go](../../internal/provider/create_finish_internal_test.go).
