# internal/k0rdent

The provider's k0rdent API client is generated from `spec/openapi.yaml`.
The [typed SDK](sdk/) uses the same wire client and credentials. Its
operations return resource values and a typed error. The SDK also provides
paging iterators, lifecycle waiters, and read retries.

## Quick start

The [runnable example](sdk/examples_test.go) uses the in-process fake, so it
needs no account or network connection.

```go
func Example_quickStart() {
	server, err := fake.New(fake.Options{})
	if err != nil {
		log.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)),
		k0rdent.WithTransport(server),
	)
	if err != nil {
		log.Fatal(err)
	}
	page, err := client.ListRegions(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	for _, region := range page.Regions {
		fmt.Println(region.Id)
	}

	// Output:
	// global
	// us-texas-1
}
```

## Go walkthrough

Create a client with `sdk.New(endpoint, k0rdent.WithCredential(credential))`.
For a service account, build the credential with
`k0rdent.NewServiceAccountCredential(id, secret, nil)`. For an existing access
token, call `sdk.New(endpoint, k0rdent.WithBearerToken(token))`. Pass a
context to every call. Its deadline bounds the full operation, including any
wait. The SDK builds its own connection pool by cloning `http.DefaultTransport`
when it is an `*http.Transport` and using Go's default transport settings for
other round trippers. The pool uses TLS 1.2 or later, allows only AEAD
cipher suites in TLS 1.2, checks peer certificate key sizes, and connects to
loopback endpoints directly. Use `k0rdent.WithTransport` for a custom round
tripper or `k0rdent.WithBaseHTTPClient` to use an existing HTTP client's
settings. A transport supplied through either option controls TLS and proxy
selection.
A shorter HTTP client timeout limits each SDK attempt, including token
minting and reading the response. An expired attempt matches
`k0rdent.ErrAttemptTimeout`, while a caller deadline matches
`context.DeadlineExceeded`.

Use a `WaitFor…` method to wait for the active state of a cluster, network,
file store, instance group, security group, subnet, or VPC peering. Each takes
a poll interval and returns the last observed resource. The corresponding
`WaitFor…Deletion` method waits for the service to report the resource absent.
Pass the network ID when waiting on a subnet and the local VPC ID when waiting
on a peering. Subnet creation, reads, waits, and listing return the same
`sdk.Subnet` values, including the ones embedded on a network response.
Call `WaitForProjectDeletion` with the organization and project IDs after the
API accepts a project delete.

Call `WaitForFileStore` to wait for provisioning or a change to settle.
Read `store.ConsumerStatus.ByRef()` for the file store's observed grants.
Call `WaitForFileStoreConsumer` when a host needs its grant to be enforced
before it mounts. Entries can still be `deleting` after they leave the desired
consumer list. A failed or canceled wait returns the last store or grant it
observed.

Use `sdk.SecurityGroupRules` for an ordered rule replacement. An empty rule
set clears both directions. Leave `Rules` nil on `sdk.SecurityGroupUpdateRequest`
to update metadata without changing the rules.

Use `sdk.NewNamedClusterCreateRequest(id, clusterType)` to create a named
cluster, or `sdk.NewClusterCreateRequest(clusterType)` to let the API choose
the name.
Use `sdk.ClusterScaleRequest` to set an absolute size on selected pools.
A create pool override can leave `NodeCount` unset to use the cluster type's
default. Scale targets always specify a count. Both requests use `int64` for
pool sizes.

With `sdk.NewInstanceGroupCreateRequest`, leave a pool's size nil to use its
default or set it to zero to provision no hosts there. For `ScaleInstanceGroup`,
use `sdk.NewInstanceGroupScaleUp` with pool sizes or `sdk.NewInstanceGroupScaleDown`
with the IDs of the instances to remove. A scale target of zero records a
correction when that pool holds no hosts. When reading a pool, nil ready and
not-ready counts mean the API couldn't report its live size.

Run the [walkthrough examples](sdk/examples_test.go) from the repository root.
They use the [in-process provider fake](fake/), so they need neither an account
nor a network connection. `fake.New` returns a transport with a loopback base
URL and a generated test service account. Pass its endpoint and transport to
the SDK along with the generated credential. The standalone `fakeapi` command
used by Terraform acceptance and the fake-drift comparison serves the same
handlers over loopback.

```sh
go test ./internal/k0rdent/sdk -count=1 -run '^Example_' -v
```

| Task | What the example verifies | SDK behavior |
| --- | --- | --- |
| `Example_createCluster` | A create sends the selected cluster type and returns the cluster ID. | Return the cluster and a single error. Let the caller decide when to wait. |
| `Example_waitForCluster` | Waiting returns the final active cluster after observing creation in progress. | Own the polling loop in the SDK. Stop immediately for a final failure. Allow two minutes for a provisional failure to recover, measured from the reported failure time when available. Keep the resource ID and last state on cancellation. |
| `Example_listClusters` | Listing visits items across multiple pages, including a short final page. | Provide an iterator with one error at most. Keep the single-page operation available. |
| `Example_handleAPIError` | `errors.As` gives the caller the HTTP status and request ID. | Return the typed API error directly from the operation, including errors with an empty or non-JSON body. |
| `Example_renewTokenDuringWait` | A later poll uses a fresh bearer and the wait succeeds. | Refresh through the credential automatically, including on read retries. |

The network examples in [the SDK tests](sdk/network_test.go) show how to
create EVPN, InfiniBand, and NVLink networks and check a returned variant.
Each checked accessor returns the corresponding generated response model
with wide values where needed. The create constructors select the generated
request variant and set its discriminator. For a tag replacement, set
`NetworkUpdateRequest.Tags` to a pointer to the new map. A pointer to an
empty map clears the labels.
`GetClusterType` and `GetClusterTypeVersion` expose Ethernet routes on each
pool. Use a type switch on `route.To` or `route.Via` to read a literal address
or a subnet reference. `sdk.UnknownRouteChoice` preserves a choice introduced
by a newer server.
Entries in the template's `NetworkSchema.Networks` use the same `AsEVPN`,
`AsInfiniBand`, and `AsNVLink` accessors as deployed networks. An unfamiliar
kind keeps its ID, VPC, and type and preserves its fields when marshaled to JSON.

### Network options and observations

Leave the create ID nil to let the API assign a name. A supplied ID uses the
lowercase name from resource URLs. A nil tag map omits tags on create. For an
EVPN network, choose `l2vpn` or `l3vpn`. Pass the VLAN ID as an unpadded decimal
string from 1 through 4094 or use `auto` to request allocation. A pointer to
`false` sends an explicit DHCP setting. A nil DNS server slice omits that setting.

InfiniBand `Partition` and NVLink `Partition` name regional partitions set up
by an administrator. InfiniBand `PKey` is hexadecimal and some fabrics
allocate it when omitted. `Index0` places that partition key at index zero,
and `IPOverIB` enables IP multicast over InfiniBand. A nil NVLink partition
lets the fabric choose the binding.

A deployed network's kind is immutable. For a cluster-provisioned network,
`ClusterID` is the owning cluster's UID, `SchemaEntryID` names its template
schema entry, and `VPC` is its fabric VPC. The API supplies read-only subnets
and system tags. Accept new lifecycle states from newer servers. Use
`StateReason` for decisions and `StateMessage` for diagnostics. `StatusReason`
is the legacy field.

### Paging and request policy

Single-page reads keep the service's pagination metadata. The `All` methods
retain the original filters. They follow opaque cursors until the service
returns an empty cursor and return one error if a cursor repeats. An empty
or short page may still have a continuation. Offset walks use the returned
row count, or the effective limit for catalogs that omit unreadable rows.
A page with a positive total or a continuation needs its collection array.
For older servers, the final page may omit pagination metadata. A cursor
walk checks the final count only when it starts at the beginning. The
provider's complete-list adapter discards partial results on error.

SDK collection walks stop with `behavior.ErrPageLimit` after 1,000 pages by
default. Helpers with a `maxPages` argument enforce a positive budget instead.
A zero or negative budget selects the same 1,000-page default. Catalogs with
their own limit error keep that error when their budget ends the walk.

The shared read retry policy counts retries after the first attempt. A zero
budget permits one attempt. Each attempt rebuilds and authenticates its
request and closes the response body within the attempt deadline. If a retry
ends with an incomplete body, the client can still return an earlier complete
API refusal. `Retry-After` accepts delay seconds and HTTP dates. Terraform
also accepts delay seconds with a leading plus sign.

### Scope and lifecycle

Shared readers verify the requested identity against the identifiers and
recognizable self links in a reply. A recognized address pool or VPC link
keeps its own scope. Bare IDs use the caller's scope. A network catalog row
can still identify the wrong project when the SDK can't decode its fabric
settings. A file store read refuses a self link that names another store, even
when the reply's `id` is the requested one, as the project read does.

A complete write refusal carries the HTTP answer for Terraform's lifecycle
policy. An accepted write with an unreadable receipt can still carry its
status and identity. For VPC bindings, confirmation uses the UID from the
receipt or the first read that reports one. A later read has to agree with
that UID, and a refusal, including a 404, can't establish identity.
`SetVPCSecurityGroups` preserves group order. An empty or nil list requests
the platform's default group. Use `WaitForVPCBinding` to wait for the
replacement and get the last confirmed observation if the wait ends early.

For the template model, Ethernet, InfiniBand and NVLink attachment maps are
keyed by interface ID. The MAC address comes from the attachment annotation.
Template subnets can use a fixed IPv4 prefix or draw one from a regional
address pool. Route references can select a subnet's full prefix, its
rail-scoped prefix or its gateway.

Cluster and instance group size fields use `int64` in Go. Instance group
requests still have to fit the API's signed 32-bit size range. A response
that omits an observed size leaves it nil. The settled total comes from the
server when it reports one and from the observed pools otherwise. Desired
counts for a cluster scale go in separate increase and decrease requests.
Treat a desired pool with no settled count as an increase. A short page of
cluster runtime events may still have a resume cursor.

Older kubeconfig responses may omit the total or return credentials as YAML.
The SDK also accepts the pinned API's octet-stream response. The metadata
selector prefers the first active entry and falls back to the first entry.
Webhook delivery history can return partial results when progress stalls.
A failed page returns its error with no deliveries.

## Generated client transport and errors

Use `k0rdent.New` when you need the generated response types. Pass the API base
URL at construction and the region and project to each operation. The client
accepts HTTPS, with plain HTTP reserved for loopback. Supply `WithCredential`
for automatic renewal or omit it if you set authorization yourself. Generated
request editors and base-URL options still work. To customize the HTTP client,
use `WithBaseHTTPClient`, `WithTransport`, or `WithTimeout`. Generated options
that wrap or replace the authenticated request doer are refused.

Use a service account for automation. An API key inherits the intersection of
its roles and its owner's current roles. The platform accepts an API key grant
after the owner first signs in through OIDC. The client shares a bearer and
any in-flight renewal across callers, keeping concurrent requests from exhausting
the mint limit. It reads the lifetime from the mint response, refreshes with a
default lead time of one minute, and caps the lead time at half that lifetime.
Authorization applies to the configured scheme and host. The operation and
mint transports refuse redirects before following them or reporting their location.

Check the generated operation's Go error first, then call
`k0rdent.CheckResponse(result.HTTPResult())` to check the HTTP status. The
generated method can return a nil response pointer when the transport fails.
`HTTPResult` uses a pointer receiver and returns nil for both values in that
case. The ordinary generated getters use value receivers and need a response.
Use `errors.As` to inspect the status, operation, request ID and structured
details. `errors.Is(err, k0rdent.ErrTokenMint)` distinguishes a failed mint or
grant from a resource refusal. A caller whose context ends while waiting for a
mint slot or preparing a grant gets its context error directly.

The error code from the body is kept even when it differs from the HTTP
status. The client uses the body request ID when available, followed by
`X-Kong-Request-Id` and `X-Request-Id`. Calls with no response report status
zero and keep the underlying cause. `DetailReasons` omits empty reasons and
preserves their order. `HasReason` checks the top-level reason too. Quota
helpers require the expected reason and the fields for that detail shape.

## Where it comes from

| What | Source |
| --- | --- |
| `spec/openapi.yaml` | The prepared public contract cut to the operations in `spec/operations.txt` by `internal/tools/clientspec` |
| `spec/SOURCE.json` | The verified API release asset and the SHA-256 digests of the prepared contract and provider subset |
| `*.gen.go` | Generated here from `spec/` by `go generate` |
| `sdk/operations.gen.go` | Typed SDK operations generated from the pinned contract and wire client |
| `auth.go`, `client.go`, `error.go`, `httpresult.go`, the tests, `oapi-codegen.*.yaml`, `templates/`, `internal/tools/clientlimits` | Originally copied from the upstream Go client |

The prepared spec holds the public operations from the API release asset. This
package holds the subset the provider sends.

Changed from the copy:

- The generator paths point at this directory.
- Automatic token renewal reads the generated operation's HTTP response before
  validating the token. This preserves response status and request ID on a
  malformed mint without including credentials in the error body.
- `httpresult.go` asserts `HTTPResulter` on `MintTokenResponse`, because the
  operation it named isn't here.
- The tests use operations that are here. The typed enum path parameter case,
  and the null enum member test, are left out because no operation here has
  one.

## Make targets

| Target | What it does | In CI |
| --- | --- | --- |
| `make client-generate` | Regenerates `*.gen.go` from `spec/` | No |
| `make client-check` | Regenerates, then fails if `*.gen.go` differ from what's committed or a new one appears. Runs `client-template-check` first | Yes, and in `make check` |
| `make client-template-check` | Fails if a vendored template in `templates/` no longer matches the pinned generator's stock one | Yes, through `client-check` |
| `make client-sync CLIENTS_GO=/path/to/checkout/go` | Re-cuts `spec/` from a clean upstream Go client checkout, then regenerates | No, it needs the checkout |

## Changing which operations it has

1. Add or remove the operationId in `spec/operations.txt`.
2. Run `make client-sync CLIENTS_GO=/path/to/checkout/go` with the upstream checkout's `go/` directory.
3. Commit `spec/` and `*.gen.go` together.

`TestTheClientHoldsOnlyTheOperationsTheProviderCalls` in `internal/provider`
fails if the generated client exposes an operation the provider no longer calls.
A call to a missing operation fails to compile.

## Moving to a newer API release

Verify the new API release asset and prepare its public contract. Point
`clientspec` at a directory containing `spec/prepared/openapi.yaml` and
`spec/prepared/PREPARE.json`. Run these commands from the provider repository.

```sh
go run ./internal/tools/clientspec -from "$PREPARED_API_DIR" \
  -ops internal/k0rdent/spec/operations.txt \
  -out internal/k0rdent/spec/openapi.yaml \
  -source internal/k0rdent/spec/SOURCE.json
make client-generate
go run ./internal/tools/apivisibility "$PREPARED_API_DIR/spec/openapi.yaml"
```

The visibility generator reads the full release asset and its adjacent
`SOURCE.json`. Commit the subset, its source record, the regenerated Go
files and `internal/apiaudit/data/visibility.json` together.

The generator is pinned by the `tool` line in `go.mod`. After an upgrade, run
`make client-template-check` and see `templates/README.md`.
