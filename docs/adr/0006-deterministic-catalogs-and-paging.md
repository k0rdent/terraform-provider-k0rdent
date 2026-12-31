# ADR 6: Make catalogs deterministic and page completely

Status: Accepted

## Context

Terraform list indexes and map keys must stay stable across refreshes. The API pages some lists by cursor and others by offset, each with its own completion rule, and sending both styles on one request is a 422.

## Decision

Read every list through one pager that reads every page and honors the operation's completion rule. Send one paging style per request. Sort a catalog by a stable provider key when the contract doesn't guarantee an order. Fail with a diagnostic, and return nothing, when a list can't be read to its end.

### Page completion and changing catalogs

A cursor walk follows a continuation token even after a short or empty page. A standard offset walk stops at an empty page even if the advertised total disagrees. Otherwise it uses the total when present and a short page when absent. The default pager asks for 500 rows and caps the walk at 40 pages. If the last allowed offset page is full and omits the total, the pager sends one extra request to check for an empty page. An empty probe completes the walk. Rows in the probe cause the walk to fail and return no rows. For endpoints with smaller limits the provider divides the same nominal row budget by the smaller page size and rounds up. Some endpoints reject a limit above their own with 422.

Share types use a separate offset rule. An unreadable class still counts toward `totalCount`, so even an empty page can have a successor. Request the total, advance by the applied `limit` and stop when the next offset reaches the total. The number of returned classes can be smaller than the total.

Offset positions can shift between requests. An insert can reintroduce a row already read, while a delete can move an unread row behind the current offset. Security groups sort newest first, so new rows particularly affect that walk. The provider keeps the first row for each known key and keeps all rows with no key. With a reported total, a walk settles when the totals received agree and the distinct result reaches the count. Without a reported total it accepts the first completed walk. On disagreement it restarts from offset zero up to three times. Persistent churn or a short deduplicated result returns an error and no rows. The project and organization APIs can answer one row per request. Both have a 20,000-page cap on data pages and a 20,000-row budget. If the last page fills the budget and reports a larger total, the provider fails immediately. If a full page fills the budget without a total, the provider asks for one extra row beyond the cap. An empty reply completes the walk. An extra row causes a row limit error. Other callers that manage their own diagnostics receive the original fetch error.

## Catalog reads

Plural data sources discover objects the credential can see. Singular data sources read a named object across state boundaries without adopting it. An absent object is an error when configuration names it explicitly. A project can share an ID with a project in another organization. The singular project lookup rejects an ambiguous ID and uses the organization in the request when a response omits it. A direct project read checks organization-scoped access. After a 403, the provider accepts an exact organization and project match from the project list, which a project-scoped credential can read. A failure to read the list remains an error.

Organization catalog rows can have their settings fields blanked when the credential lacks settings read access. Empty names and descriptions read as null to represent an unconfirmed stored value. Organization listing reaches an organization before it has its first project. That visibility still depends on the credential. The singular organization data source omits contact email and membership or invitation counts. Live organization status filters omit `deleted`, which the API refuses. Role bindings use the ID the role catalog returns.

Project-scoped data sources report the region and project they resolved from configuration or the provider. The kubeconfig metadata read writes back the selected credential identifier. Region discovery includes the global tier by default only where it hosts projects. Service account discovery uses the requested scope when specified. Without it, the provider searches the organization and its projects. A scoped list must succeed when configuration chose the parent. A parent that disappears during a broader walk can be warned about and skipped. Expired credentials cannot authenticate or become active again. The metadata data source can report expiry and active credential counts without managing the account.

A project stays in the region where it was created. Region IDs can start with a digit. The provider checks the region's syntax locally and uses the catalog to reject a project region that is absent or does not host projects. A failed catalog read leaves the decision to the create API. The provider caches successful reads of the operator-defined region topology within a provider instance.

### Filtering and order

Read the whole catalog before filtering. When the API accepts a filter, send it and verify returned rows against the same condition. Tag matching requires every configured pair and allows other tags. A regex matches the display name, distinct from the resource ID. It uses the same regular-expression syntax as Terraform's regex functions. Known patterns are validated at plan time and values first known at apply are checked before matching. State and status filters use generated API enums. An object with no user-visible tags reports null, including one whose only tag is reserved for provider ownership.

Derive parallel views like `ids` and result rows from the same sorted collection. Preserve platform order when it carries a meaning the provider cannot reconstruct. Instance data sources sort network interfaces by type, MAC address, GUID, and IP addresses. Each interface lists its IP addresses in text order. The effective security policy reports the ordered merge of the owner's security groups and its VPC floors. Binding order and group order determine precedence. VPC blocks themselves carry no precedence and are sorted. Address prefixes within a pool cannot overlap, so sorting by value gives a total order. Peering rows use the remote VPC as an additional ordering key when a peering ID is absent.

### Endpoint exceptions

- Advance the cluster type catalog by offset. An omitted, null or empty collection is a valid empty result. Read with unavailable types included for a non-available status filter and then apply the filter locally. Asking for deprecated rows with their inclusion disabled is rejected at plan. A direct API 1.4 read needs `includeUnavailable` for a type without an available version. API 1.3 ignores that parameter.
- Cluster type version history supports optional offset paging through `offset`, `limit` and `includeTotal`. The provider's unparameterized request returns the whole history. It sorts oldest first by version number and uses the version ID to break ties. The list omits version-specific Kubernetes and link information, so the provider filters before reading each selected version. A bound cluster's Kubernetes version comes from the pinned version's `k8s.k0sVersion`. References without a pinned version, missing snapshots and non-Kubernetes versions yield null. Other snapshot read failures also yield null with a warning, allowing refresh to continue.
- Instance pages are capped at 200 because the platform reads each page from the infrastructure service in one batch. Instances retain cursor paging because inventory can change while an offset walk runs. Follow a non-empty token even when a page is short. Selecting `deleted` already requests deleted instances from the API.
- Share types are operator-managed and read-only to tenants. The catalog is regional. Their capability keys can grow independently of the provider, so unknown keys remain visible in the map. A positional page can omit an unreadable stored class still included in its total. The provider uses the cursor on this endpoint so a skipped class cannot distort offset advancement or completion.
- Webhook subscriptions are read through the organization list, including singular lookup. There is no direct per-ID read and the list has no paging parameters. Sharing one in-flight read and caching a successful list for ten seconds avoids reading the entire list once per subscription. Creates, rotations and deletes invalidate the memo even if the response was lost, because the write may have taken effect. A fetch started before invalidation cannot repopulate it. The explicit empty array proves the list is empty. An absent list is an error, which keeps refresh from discarding every subscription from state. Rows without an ID cannot be addressed and are ignored. IDs use canonical lowercase UUID spelling because they become request path components.
- Webhook delivery history is a growing log. The provider reads up to 1,000 newest attempts, defaults to 50, and requests at most 200 per page. It validates the subscription first because this operation returns an empty page for an unknown subscription ID. A short page can have a continuation cursor. A best-effort cursor can return an already read delivery, so the provider deduplicates by ID. A repeated cursor or three consecutive pages with no new rows ends the read with a warning. Status filtering applies within the newest limited history. The platform retains timing data after settlement, so `next_attempt_at` is published only while a retry is scheduled.

### Read-only resource views

The tenant API exposes cluster-created networks, subnets and VPCs as read-only catalog objects. A VPC's security-group binding is a separate writable operation. Address pool mutations are an operator function. Its read exposes valid prefix lengths and whether a pool is routable. A subnet's `allocate_gateway` applies only to a routable pool. Consumers can use the catalog to check constraints beyond the scope of Terraform's per-resource validation.

Data sources can report health, operation progress and current consumer status without making those live values managed resource state. File store reads report the enforced consumer view across state boundaries. Instance reads surface Ethernet MAC addresses and InfiniBand GUIDs for file store grants targeted to a particular interface. Instance group reads can expose the same public SSH keys and usernames as the managed resource. Quota reads use the effective scope, headroom and enforcement fields. The deprecated organization-only counts cannot show which scope binds a request. Quota limits are set by operators.

## Terraform query

Terraform 1.14 and later can discover resources and generate import blocks. The list resources share the paged calls used by the plural data sources. Results carry the full managed identity for import. They sort by display name and then by the values of the identity attributes in attribute-name order. See [Adopt many at once](../guides/import.md#adopt-many-at-once).

`include_resource = true` and `-generate-config-out` both run the managed resource's own import and read, costing one extra read per object. This gives the query the same attribute values an import would produce, without a second mapping that could drift. The query skips private state and plan modifiers, including the peering default tags. The provider's protocol tests cover list registration and result behavior. Import acceptance tests validate and plan generated configuration.

An object deleted between listing and reading is omitted. When some other read fails, the provider names the object, reports the reason, and goes on to the remaining results. Catalog warnings can appear ahead of identity-bearing results because the framework can emit diagnostics on their own. Only returned objects use a place in the query limit, and the provider stops reading objects when the limit is reached.

A project-wide network query warns and omits a network kind the provider cannot import. A project-wide subnet query walks the kinds the provider can decode. A subnet query can name a network directly and read its subnets without decoding that network. A 404 under a discovered parent means that parent may have disappeared, so the provider warns and skips it. A 404 under a named parent stops the read and identifies the parent the provider requested. Other failures stop either read.

The project catalog pages by offset and uses both the organization and project ID as its key. Clusters, instance groups, file stores and instances use cursors even when their APIs also accept offset parameters. Service account listing requires both a scope and its ID, so discovery walks each scope separately.

## Rejected alternatives

Single-page reads, parameters the contract doesn't support, Go map iteration order, sets for positional catalogs and partial reads. They can omit objects or produce unstable plans.

## Consequences

Every list operation needs pager coverage tied to its contract. A contract change can switch a list's paging style. Lists are bounded by a page limit, so a server that never ends a list fails the read instead of hanging it.

Governed code: [pages.go](../../internal/provider/pages.go), [list_calls.go](../../internal/provider/list_calls.go), [datasource_instances.go](../../internal/provider/datasource_instances.go) and [datasource_cluster_type_versions.go](../../internal/provider/datasource_cluster_type_versions.go).
