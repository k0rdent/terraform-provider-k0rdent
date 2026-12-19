# Generating the provider API client

See [the client README](../internal/k0rdent/README.md) for syncing the pinned
contract and regenerating the client.

## Input validation limits

The API client generator emits enums but omits the other schema constraints.
The provider can validate inputs before sending a request, so
`internal/tools/clientlimits` reads the same OpenAPI file and emits constants
for patterns, lengths, numeric bounds and item counts. It covers component
properties, inline request body properties and path parameters. Constant
names follow the generated Go types or operation names. This keeps the
provider's validation tied to the contract when the spec is updated.

OpenAPI patterns use ECMA-262. Constants preserve the pattern from the spec.
Patterns that Go cannot compile directly are marked where they are used.

## Operation subset

`make client-sync` runs `internal/tools/clientspec` against the prepared public
contract in the upstream checkout's `go/` directory. The tool retains the requested
operations, path metadata, tags, schemes and transitively referenced
components. The client can compile calls only to the operations in that
subset. A later generation pass records the API contract from
`internal/k0rdent/spec/SOURCE.json` in the Go client. `make client-check`
verifies the generated outputs. When `CLIENTS_GO` points to the upstream checkout's `go/`
directory, `make client-sync` also records the source commit and spec path.

## Operation visibility inventory

The visibility audit needs the full contract because its purpose is to catch
a provider calling an operator-only operation. The generator reads
`x-visibility`, `operationId` and the description together from each operation
mapping. This handles scalar and sequence visibility values and keeps a
neighboring operation's metadata out. Differences between visibility and the
operation description are reported.

After a contract update, run `go run ./internal/tools/apivisibility path/to/openapi.yaml`
with the full contract. With `CLIENTS_GO` set to the upstream checkout's `go/`
directory, the tool can also read `spec/openapi.yaml` there. The acceptance
check compares recorded requests with the inventory's method and path
templates. The audit checks its contract hash and tag against the pinned
contract.
