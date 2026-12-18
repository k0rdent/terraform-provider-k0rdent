---
page_title: "What happens to resources during an apply"
subcategory: ""
description: |-
  Why a resource can survive an interrupted apply and when Terraform replaces it.
---

# What happens to resources during an apply

The platform can accept a create before Terraform records it in state.
If the runner stops in that gap, the object may already exist or still
be provisioning. Terraform can plan another create because its state
has no record of the first one.

## How the provider recognizes an earlier create

A resource ID names an object within its scope. An object with that ID
could also have come from another configuration or the console. The create
token lets the provider match the object to an earlier create request.

### How a create token identifies an earlier create

A Kubernetes cluster or network can recover without an import when a retry
reuses the original `create_token`. The provider requires an exact token
match and the object's UID. Use a unique token for each object across all
states and workspaces. Set it before the first apply, and keep the same
token, `id`, `region` and `project` on every retry.

If a network's values differ from the plan, a retry refuses to record
the network even when its `create_token` matches. The error shows the
platform's values as HCL. Set those values in your configuration and
apply again. If you no longer have the original token, import the
network with `terraform import <address> <region>/<project>/<id>`.

Without a `create_token`, the provider sends a random token with each create.
Two configurations with the same `id` can't claim one object in separate
Terraform states. A `create_before_destroy` replacement that finds the object
it replaces fails with "already exists" and leaves that object in place.

### Why some retries need an import

A retry refuses to adopt the existing object if its token is missing or
differs. Subnets, security groups and VPC peerings have no `create_token`, so
a retry with an explicit `id` needs an import.
Instance groups, file stores and projects can't carry create tokens.
If a retry plans a create for one of those resources and finds its ID in
use, the plan warns with the import command. The [import guide](import.md)
covers how to adopt an existing object when a retry needs an import.

### When Terraform already has the UID

If Terraform saved the cluster's platform UID, a later apply can wait for
that same cluster. The UID identifies one object even if another object
later takes the same name. The [import guide](import.md#recover-a-cluster-after-a-lost-runner)
covers recovery after runner loss and explains how recovery can record a
cluster before a separate destroy.

## Why some changes replace an object

The API can change a network's display name in place. A network's fabric,
a subnet's address pool and a project's region are fixed at creation.
Changing any of those needs a new object. For those resources, the provider
blocks a plan that requires replacement unless `allow_replace` is true.
The [network](../resources/network.md), [subnet](../resources/subnet.md)
and [project](../resources/project.md) references list the changes that require replacement.

The platform can increase a file store's capacity in place. A store's share
type determines which class of storage the platform provisions at creation.
Changing the share type therefore requires replacement.
Replacement deletes the old store and its data before creating an empty one.

By default, the provider blocks file store replacement at plan time to
protect stored data. Setting `allow_replace = true` lets an apply replace
the store. The
[`k0rdent_file_store` reference](../resources/file_store.md) lists the changes
that require replacement and the limits on changing scope.
