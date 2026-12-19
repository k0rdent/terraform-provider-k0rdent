# Acceptance API fixtures

The acceptance suite and local demo share a fixture launcher. It binds the server to loopback and keeps each run's credentials in a file with mode `0600`. The server requires a new credential file, so the launcher clears the chosen path before startup. The launcher parses the file as data. The owner token controls access to the fixture's management endpoints.

The launcher builds an executable before starting the server, so signals and process handles refer to the server itself. An owned child watches standard input for closure. The pipe closes even when the launching process is killed, times out, or panics. The detached mode uses its own process group and needs files for output that remain available when the launcher exits.

Startup probes TCP because an HTTP request would appear in the request audit. The separate ownership check returns HTTP 204 once the expected fixture is ready. It returns zero with no error only after confirming a direct TCP refusal. The shutdown endpoint returns HTTP 202 when it accepts the owner's request. An empty shutdown reply is provisional, and cleanup waits for a confirmed refusal before removing the run files. Owner requests connect directly to loopback with proxy routing disabled. The harness sets the owner token in the HTTP Authorization header from its own process.

## Public operation audit

The generated client exposes tenant operations. The acceptance audit checks observed requests as well, including requests built outside the generated client. The only exemption is the acceptance harness's exact user-agent value. Requests from the fixture setup, drift and teardown use that value. Requests from the provider are still checked when they carry the standard Go client user agent.

The audit matches the HTTP method and path against the OpenAPI contract. It ignores query strings. A template parameter matches one non-empty segment. A more literal path wins, and operation ID order breaks equal matches. A malformed request record or a provider call that matches no operation fails the check. Token minting is a public operation in the contract. Fixture-only management paths are outside that contract. A passing audit requires at least one provider request and covers the paths that the run exercised.

OpenAPI records the allowed planes as `x-visibility`. Client generation omits operator-only operations and does not retain that field, so the visibility data is extracted directly from the contract and embedded in the audit. The audit accounts for the generated Go method's initial uppercase letter when looking up an operation ID. The OpenAPI readers walk YAML mapping entries in source order so generated contract artifacts have stable ordering.
