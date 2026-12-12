# ADR 11: Keep public provider identity stable

Status: Accepted

## Context

The registry source address, resource prefixes, environment variables, binary name and user agent are compatibility surfaces. Independent spellings make a rename inconsistent and error-prone.

## Decision

Derive public names from the type-name constants in `names.go`. Keep the registry address once published. Turn provider-name punctuation into legal environment-variable syntax. Have repository checks read the constants instead of spelling the name, and keep the Makefile's `PROVIDER_NAME` and `NAMESPACE` in step with them.

## Rejected alternatives

Repeating the prefix in every schema, and environment variables with characters a shell can't use. Both block reliable change.

## Consequences

A rename is a deliberate compatibility change. A unit test pins the registry address. Schemas and documentation can't introduce a separate public spelling without failing the repository checks that read the constants.

Governed code: [names.go](../../internal/provider/names.go), [names_test.go](../../internal/provider/names_test.go) and the [Makefile](../../Makefile).
