# ADR 7: Keep sensitive values out of persisted and logged surfaces

Status: Accepted

## Context

Provider configuration, state, plans, logs and write-only attributes have different exposure rules. `Sensitive: true` only hides a value from the console. SSH keys, webhook signing secrets, client credentials and kubeconfig material each need their own handling.

## Decision

Use write-only attributes and a version attribute for secret rotation. Keep fingerprints instead of secret material when comparison is enough. Return credentials only from ephemeral resources. Redact diagnostics and logs, keep credentials out of URLs and listen only on loopback for the relay. Renew a token before it expires without logging it.

## Schema credential gate

The gate checks the provider block and registered resources, data sources, actions and list resources. It walks nested attributes, blocks and fields inside object and collection types, including upstream structs mapped into schema values. Nested schema attributes are checked with their own flags. Plain object fields inherit the enclosing attribute's flags. Collections add no index to a finding's path because every element has the same named fields.

Persisted surfaces reject credential-like names and sensitive attributes. The exception is a noncomputed write-only argument on a managed resource, which Terraform 1.11 and later keeps out of state and saved plans. Credential values returned by ephemeral resources must be marked sensitive, and the gate refuses credential-like arguments that configuration can set. A checked-in list query is a persisted input, too. The cluster list's exact `create_token` filter is an exception because it identifies the apply that created an object and grants no API access.

The naming rule normalizes separators and camel case. Specific credential fragments catch both `api_key` and `apiKey`, and words such as `auth` use whole-word matches so they don't catch `author`. A bare `key` would incorrectly catch an InfiniBand partition key. Identifier, policy and expiry suffixes and words that indicate counts describe credentials. A file or path can lead to a credential, so neither is exempted as metadata.

## Kubeconfig connections and relay

The direct kubeconfig connection returns embedded certificates and keys as PEM because the Kubernetes and Helm provider arguments take PEM. A file path belongs to the machine that wrote the kubeconfig. A missing current-context can use the only context when the file has exactly one. An unusable connection still leaves the original `raw` value available in direct mode, with a warning and empty parsed fields.

The connection needs an embedded token or certificate and key before it returns a host. The Kubernetes and Helm providers can fill null arguments from their environment. Returning the platform's host alone could send a local credential to that host. Returning empty parsed fields prevents that pairing, but a downstream provider can still fall back to another cluster from its environment. The ephemeral resource example checks its connection with a postcondition before using it. With a valid host and credential but no usable embedded CA, the receiving provider or the relay uses system trust roots.

Terraform cannot hand a configured Kubernetes or Helm provider a replacement token. The relay gives it a fixed loopback address and local bearer secret while supplying the upstream token to each request. It keeps the platform's kubeconfig names in the relayed `raw` value so context selection still works, and replaces the platform credentials with the relay connection. The relay CA key is used once to sign the loopback certificate and is then discarded. The listener uses HTTP/1.1 for exec, attach and port-forward upgrades. Requests omit automatic forwarding headers, and the transport sets the upstream URL and bearer for each attempt.

The relay reads the JWT expiry to schedule renewal. That timestamp has no authorization role. The upstream server verifies the token. Fetches are shared by concurrent requests and outlive the individual request that triggered them. Expired or rejected requests can wait for the shared fetch, while requests with usable tokens can keep going. The relay spaces its mints to respect the platform's rate limit, with shorter refresh margins and fetch gaps for short-lived tokens. The fetch interval is measured from completion, so a slow failed fetch passes its error to waiters without each starting a new fetch.

A request can be replayed once with a changed token after the API server authentication filter refuses it before the handler runs. The relay checks the Kubernetes Status in JSON or in its protobuf `runtime.Unknown` wrapper, and leaves `proxy` paths alone because a backend could return the same status after handling the request. It also passes through a rejection of a recently fetched replacement token and sends bodies above the 4 MiB replay buffer limit once. Closing the relay cancels open requests, including watches.

The Kubernetes API server defaults to a 3 MiB limit when decoding write requests. See the [Kubernetes API server configuration](https://raw.githubusercontent.com/kubernetes/apiserver/v0.34.0/pkg/server/config.go).

The upstream connection verifies TLS. It honors the embedded CA, TLS server name, embedded client certificate and kubeconfig proxy, with environment proxy settings as the fallback. Without an embedded CA it uses system roots. TLS and proxy settings other than the embedded connection data are not exposed as parsed attributes in direct mode. Credential values, exec command lines, proxy URLs and raw YAML decoder errors stay out of warnings.

## Diagnostic rendering

The protocol server is the diagnostic output guarantee. Every RPC delegates first, then rewrites each diagnostic summary and detail at that one boundary. The main server, acceptance factories and test-matrix recorder all use the same wrapper. List, action and state-store streams keep the same rule, including action progress messages. A reflection test enumerates every interface the framework server implements and invokes each diagnostic-bearing RPC against a fake delegate that returns a planted secret.

A process-wide registry learns webhook signing secrets when configuration reads them and client credentials when settings resolve them. It also learns ephemeral kubeconfig credentials during parsing and registers static or minted bearer tokens. A create token isn't registered: it isn't a secret, since the platform returns it as a tag on every read. Registration rejects whitespace-only values. Secrets shorter than eight runes match only as whole tokens. Letters and digits continue a token, and an apostrophe between letters keeps a contraction together. Other runes bound a token, so a short credential doesn't redact pieces of ordinary words. Longer secrets also match as substrings. Redaction decodes Go quoted and control-escaped forms and percent-encoded bytes. It also checks a form-decoded version that treats plus signs as spaces. The same match rules apply to any text that contains a registered secret under a supported decoding, including ordinary text with identical bytes. Redaction fails closed because it cannot tell those bytes from an encoded secret. It removes Unicode control and format characters and collapses whitespace runs in both the diagnostic and each secret. Matches in that canonical text map back to original byte ranges, and overlapping ranges merge before replacement. Bearer pattern redaction requires a token of at least 16 characters from the token alphabet, so ordinary prose survives.

Registrations are reference counted so releasing one owner can't expose a credential another owner still uses. The kubeconfig relay registers its own secret and each upstream token. Its HTTP server and reverse proxy logs pass through the redactor. A superseded token stays registered until every request using it has finished, then the relay releases its registration. Closing the relay releases the current upstream token and the relay secret.

Redact before escaping control characters so the comparison sees the bytes that were sent. Keep deliberate tabs and line breaks for diagnostic layout. Escape terminal control sequences and Unicode formatting and separator characters so copied server text can't alter what the terminal displays. Existing inner redaction calls remain as redundant protection. An unexpectedly successful response can contain a one-time value, so diagnostics use its status, content type and request ID without quoting its body.

## Read-only credential metadata

Kubeconfig metadata and cluster health can be read from data sources. The cluster data source excludes the control-plane CA. The ephemeral kubeconfig resource returns credentials without persisting their bodies. The direct kubeconfig operation returns a YAML string, so the provider uses the raw response and keeps the body out of diagnostics. A newly returned kubeconfig holds credentials the redactor has yet to see.

The metadata list excludes pending issuance and can retain older failed issues. An empty list for an active cluster can therefore mean a new issue is still in flight. The metadata read waits briefly for an active cluster's credential, while the ephemeral credential read can also wait for provisioning. A 503 from credential download can come from a temporary identity service outage or an identity that will never receive a kubeconfig. The provider reports the failure without resending the download. The SDK and provider retry guards refuse this operation, and its dedicated HTTP/1.1 transport disables connection reuse so the standard library can't replay it on a dropped reused connection. The outer wait's timeout diagnostic takes precedence when the request ends at that deadline.

Service-account catalogs expose account and credential metadata. The platform restricts account and credential creation to an interactive caller, so a provider using client credentials uses these catalogs for reads. Webhook delivery records contain no payload bodies, headers, signatures or signing secrets. A webhook receiver URL can contain a token, so query results display the subscription ID instead.

## Rejected alternatives

Persisting secrets for convenience, comparing secret plaintext, echoing kubeconfig bodies, logging authorization headers and replacing a resource on every secret rotation. They expose secrets or cost availability.

## Consequences

Some comparisons keep derived evidence only. Rotation, import and persisted-surface behavior need explicit tests. A new attribute must pass the schema credential gate before it can persist or expose a sensitive value.

Governed code: [credential_gate_test.go](../../internal/provider/credential_gate_test.go), [logging.go](../../internal/provider/logging.go), [ssh_key_fingerprints.go](../../internal/provider/ssh_key_fingerprints.go), [resource_webhook_subscription.go](../../internal/provider/resource_webhook_subscription.go), [kubeconfig_relay.go](../../internal/provider/kubeconfig_relay.go), [redact.go](../../internal/provider/redact.go), [error.go](../../internal/k0rdent/error.go) and [auth.go](../../internal/k0rdent/auth.go).
