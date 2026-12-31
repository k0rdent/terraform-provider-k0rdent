# ADR 13: Resolve provider settings before building the client

Status: Accepted

## Context

One provider configuration can serve global discovery, regional catalogs and resources scoped to projects. The same provider instance also coordinates asynchronous waits and reads within a Terraform run. It needs one set of resolved settings while allowing each operation to choose and validate its own scope.

## Decision

### Provider settings and scope

An explicit provider setting wins over its environment variable. Empty or whitespace-only strings fall through to the environment and then to an applicable default. An explicit boolean `false` wins over its environment value. Invalid booleans and durations produce diagnostics. Durations need a unit and a positive value.

No setting names the platform's API version, and the API doesn't report one. The provider sends each request and shows the platform's refusal, and reads the object again after a change to confirm it.

The endpoint defaults to the server declared in the API contract. A base path can route to an installation, while API version segments, query strings and fragments are refused. The generated client supplies the operation paths and their versions. The provider's region-discovery message and cluster type examples are explanatory strings. The cluster type reference parser checks a supplied value at plan time using the platform's reference form.

Region and project are optional when the provider configures. Region discovery works before a region is known, and region-wide catalogs need no project. Each scoped call checks the identifiers it uses, including values from state and imports. The provider applies the contract's identifier form early so it can name the invalid attribute. The client also guards against empty and dot path segments, which URL normalization could remove. The `global` region is valid where the installation lists it for projects. See [provider configuration](../index.md).

### Credentials and the endpoint

Provider credentials come from the environment. Configuration refuses a partial service account credential and refuses an API key supplied alongside either service account value, so an apply cannot silently switch identities. The service account grant is the pipeline choice because the account owns its roles. The API key grant depends on the creating user's current roles. Selecting a project addresses the request through its URL. The provider leaves token narrowing unset and the API enforces the credential's roles.

The token mint sends the credential in its body, so remote endpoints require HTTPS. Plain HTTP is accepted for the literal `localhost` name and loopback IPs. The validation uses the host spelling or address directly to avoid letting a DNS lookup decide whether a credential can travel in cleartext. See [authentication](../guides/authentication.md).

### Waits and state retained for one provider instance

The provider owns lifecycle waits because a successful create response can still name an object that is provisioning. The normal operation timeout defaults to two hours. Cluster and instance group create and delete default to three because provisioning and freeing hardware can take longer. A cluster update defaults to 6h30m because the platform allows up to 6h for an upgrade. The same limit covers a change that a create sends while it takes over an existing cluster, within the create's own timeout. An explicit `operation_timeout` replaces all three defaults. A later apply or destroy can resume supported operations that outlast a wait. Polling defaults to ten seconds, and remote endpoints have a one-second floor because lifecycle polling has no backoff.

The provisional failure window allows two minutes for a cluster's reported failure to recover or a just-deleted network's old state to clear. A project destroy waits up to three minutes for platform-owned objects whose owners have disappeared. A zero provisional window reports the failure immediately, and a zero leftover window warns immediately. Timeout diagnostics name the settings that lengthen the relevant wait. Acceptance tests can explicitly override the provisional window in process or when linking a test binary. A loopback address can serve the real platform, so it does not shorten that window.

A configured provider can reuse region and project lookups and address-pool reads that support plan checks. The plan cache keeps the first successful lookup for each key so multiple resources can share it. A failed lookup leaves the next caller free to try again.

The short-lived webhook subscription list shares an in-flight result, including an error, across concurrent lookups without holding a lock during the request. An error is shared only with those waiting for that request. Every attempted subscription write invalidates the remembered list and detaches the in-flight request. Its late reply cannot repopulate the list.

Other bookkeeping also lives with the configured provider. A teardown read can identify a VPC whose released owner stopped listing it. A binding ledger lasts for one plan or apply and lets a destroy distinguish a replacement's write from its own. The API binding has no generation, and its update timestamp can change without a provider write. The ledger tracks the last write by scope and VPC using the writer's private token. The same lock covers submitting and recording a binding, and it covers a destroy's read and restore through any busy retries. This prevents a destroy from clearing a binding that a replacement just wrote. The ledger also tracks bindings left in place when a VPC has no default group, so related group deletion can wait for the VPC.

Kubeconfig relays stay available to the matching ephemeral close operation. An absent default-tag map is known and empty. Unknown tag inputs remain unknown for planning. See [lifecycle policy](0003-provider-owned-lifecycle.md) and [tag ownership](0009-tags-and-metadata.md).

## Framework entry points

A null provider configuration object takes the environment and defaults path. An unknown endpoint, scope, timeout or project-delete setting gets a plan diagnostic naming the setting and its environment alternative. Unknown default tags are allowed and propagate into planning. Resource and data-source Configure methods may receive nil provider data during validation. A call that needs the API fails with a diagnostic if no configured client exists.

Organization is absent from the top-level provider schema. Project requests address region and project, and access comes from the authenticated identity. Provider credentials have no schema field because sensitivity markings alone do not keep a value out of saved plans. Ephemeral or write-only surfaces have separate rules. List resources share their managed resource's name for schema and identity pairing. Actions run when explicitly invoked or attached with `action_trigger`, which requires Terraform 1.14 or later. See [credential boundaries](0007-sensitive-value-boundaries.md), [catalog and query behavior](0006-deterministic-catalogs-and-paging.md) and [lifecycle admission](0008-lifecycle-admission.md).

## Rejected alternatives

Requiring scope at configure time would block discovery. Inferring credential precedence would make the actor depend on ambient configuration. Caching across provider instances would let stale reads survive a new run.

Governed code: [config.go](../../internal/provider/config.go), [endpoint.go](../../internal/provider/endpoint.go), [provider.go](../../internal/provider/provider.go), [scope.go](../../internal/provider/scope.go), and [webhook_list_memo.go](../../internal/provider/webhook_list_memo.go).
