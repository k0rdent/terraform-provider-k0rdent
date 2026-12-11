# ADR 11: Keep public provider identity stable

Status: Accepted

## Context

The registry source address, resource prefixes, environment variables, binary name and user agent are compatibility surfaces. Independent spellings make a rename inconsistent and error-prone.

## Decision

Derive public names from the type-name constants in `names.go`. Keep the registry address once published. Turn provider-name punctuation into legal environment-variable syntax. Have repository checks read the constants instead of spelling the name, and keep the Makefile's `PROVIDER_NAME` and `NAMESPACE` in step with them.

## Registry address and user agent

The registry source address is the lookup key for local development overrides. Terraform pairs resource and data-source names with their provider type and an underscore separator. Derive the public spellings from the shared type-name constants. Normalize hyphens to underscores in the environment prefix so a Terraform type name can also produce shell identifiers.

Requests identify the Terraform version first when it is known, then the provider name and version. Any additional product tokens from `TF_APPEND_USER_AGENT` follow those fields after trimming. This uses the same Terraform token shape as the SDK, so gateway logs can identify the runner and provider release, including on credential mints.

## Rejected alternatives

Repeating the prefix in every schema, and environment variables with characters a shell can't use. Both block reliable change.

## Consequences

A rename is a deliberate compatibility change. A unit test pins the registry address. Schemas and documentation can't introduce a separate public spelling without failing the repository checks that read the constants.

Governed code: [names.go](../../internal/provider/names.go), [names_test.go](../../internal/provider/names_test.go) and the [Makefile](../../Makefile).
