# ADR 9: Define ownership for tags and metadata

Status: Accepted

## Context

Provider `default_tags`, a resource's own `tags` and changes made outside Terraform can all put tags on one object. The platform answers a single map, so a read has to decide which half each key belongs to. Display name, description and tags are the fields a tenant can change on most resources, and each verb needs one rule for them.

## Decision

Follow AWS's shape: `default_tags` on the provider and a computed `tags_all` on each resource that carries `tags`. Plan `tags_all` in ModifyPlan, unknown when either half isn't known yet. Keep `tags` authoritative, so a tag set another way is drift the next apply removes. Leave the platform's own `systemTags` unread. Split a read by attribution: a key goes to the defaults when the configuration didn't write it and its value is or was a default's. A create leaves out what the configuration left out, and an update clears what the configuration removed.

## Write and read tenant metadata

A create leaves omitted values out. A PATCH that removes a value sends an empty string or map because an omitted key leaves the old value in place. A change confined to a provider setting, such as a resource timeout, can need no metadata write. A request uses the computed merged tags when present and the configured tags otherwise.

On read, the provider uses prior configuration or state to reconcile absent and empty metadata. An API response with an empty value can leave a Terraform null intact, and an omitted response can preserve an explicitly empty value. The tag read excludes system and ownership metadata. The security group API accepts arbitrary JSON tag values, while the Terraform schema accepts strings. A non-string tag set elsewhere is diagnosed without replacing its value in the platform.

## Rejected alternatives

Google's non-authoritative labels with a third effective attribute, ignoring all out-of-band tags and comparing whole maps without attribution. They either erase the meaning of `tags` or hide drift.

## Consequences

Resource models carry a derived `tags_all` and the attribution rule. Console edits, imports and defaults that change between runs need explicit tests.

Governed code: [tags.go](../../internal/provider/tags.go), [metadata.go](../../internal/provider/metadata.go) and [tags_internal_test.go](../../internal/provider/tags_internal_test.go).
