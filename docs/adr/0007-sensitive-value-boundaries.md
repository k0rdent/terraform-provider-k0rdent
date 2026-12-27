# ADR 7: Keep sensitive values out of persisted and logged surfaces

Status: Accepted

## Context

Provider configuration, state, plans, logs and write-only attributes have different exposure rules. `Sensitive: true` only hides a value from the console. SSH keys, webhook signing secrets, client credentials and kubeconfig material each need their own handling.

## Decision

Use write-only attributes and a version attribute for secret rotation. Keep fingerprints instead of secret material when comparison is enough. Return credentials only from ephemeral resources. Redact diagnostics and logs, keep credentials out of URLs and listen only on loopback for the relay. Renew a token before it expires without logging it.

## Rejected alternatives

Persisting secrets for convenience, comparing secret plaintext, echoing kubeconfig bodies, logging authorization headers and replacing a resource on every secret rotation. They expose secrets or cost availability.

## Consequences

Some comparisons keep derived evidence only. Rotation, import and persisted-surface behavior need explicit tests. A new attribute must pass the schema credential gate before it can persist or expose a sensitive value.

Governed code: [credential_gate.go](../../internal/provider/credential_gate.go), [logging.go](../../internal/provider/logging.go), [ssh_key_fingerprints.go](../../internal/provider/ssh_key_fingerprints.go), [resource_webhook_subscription.go](../../internal/provider/resource_webhook_subscription.go), [kubeconfig_relay.go](../../internal/provider/kubeconfig_relay.go) and [auth.go](../../internal/k0rdent/auth.go).
