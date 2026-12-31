---
page_title: "Worker pool labels and taints"
subcategory: "Operations"
description: |-
  Understand how Terraform and the platform manage Kubernetes labels and taints on worker pools.
---

# Worker pool labels and taints

Each worker pool in `node_pool` can set the Kubernetes `labels` and `taints` its nodes register with.
Set them when you create the cluster or change them in place on a running cluster.
See the [cluster schema](../resources/kubernetes_cluster.md#nestedatt--node_pool) for the argument reference.

```terraform
node_pool = {
  cpu-workers = {
    node_count = 3
    labels     = { role = "system" }
    taints     = [{ key = "dedicated", value = "system", effect = "NoSchedule" }]
  }
  gpu-workers = {
    node_count = 2
    labels     = { role = "gpu" }
    taints     = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }]
  }
}
```

## Who manages each set

When you omit a set, the provider sends nothing for that pool's labels or taints.
A new cluster's pool takes its ClusterType's defaults. State reads the sets the platform reports without planning a change.
A create that takes over an existing cluster keeps that cluster's sets.
Once you set `labels` or `taints`, Terraform owns that pool's whole set. The platform replaces each set in one write.
The next apply removes any label or taint that another client added to a set Terraform owns.
Use `{}` or `[]` to clear the corresponding set. A pool can set its `taints` and leave its `labels` to the platform.

Removing `labels` stops Terraform managing them and leaves the labels as they are.
Removing `taints` after you set them clears the pool's taints, as in the Google, AWS and Azure providers.
The plan shows `taints` and `effective_taints` going to null. Apply sends the pool an empty set.
Removing the pool's entry from `node_pool` or the whole `node_pool` argument has the same effect.
It clears the taints you set and leaves the labels as removing `labels` does.
A pool whose `taints` you never set keeps its taints, including ClusterType defaults. Removing nothing clears nothing.

## What plan and state show

`taints` holds what the configuration writes. The platform API reports the whole pool set in `effective_taints`.
It includes ClusterType defaults and changes made another way, in the platform's order.
The provider reads this set from the platform API. It doesn't read the cluster's Node objects.
Read `effective_taints` in expressions and outputs.

On an existing cluster, the plan uses the set you write or the set the last refresh read, when it knows either.
On a create, the plan knows the ClusterType version's defaults if it already knows the version.
This requires that `cluster_type` names a version and no `create_token` or `adopt_uid` could take over an existing cluster.
Otherwise the create could bind to a later version or keep the existing cluster's sets.
In those cases, `labels` and `effective_taints` stay unknown until apply. If the create stops at its timeout,
state records the sets from the last read that proved the cluster reported them.
When a create plan uses the pinned defaults and neither the configuration nor
the ClusterType lists taints for a pool, its `effective_taints` is null.
During a ClusterType upgrade, the plan carries forward the recorded pool labels
and `effective_taints` for fields the configuration leaves unset.
The set stays unknown until apply if a taint resolves during apply or the plan has no set to use.

Import reads the pool's set into `effective_taints` and leaves `taints` null.
A configuration without `taints` imports with an empty plan.
If another client changes the set you wrote, the next apply restores it. If you never set the pool's
`taints`, the change shows in `effective_taints` and plans nothing.

```terraform
output "gpu_taints" {
  value = k0rdent_kubernetes_cluster.shared.node_pool["gpu-workers"].effective_taints
}
```

## Which nodes get the sets

The provider writes each pool's set to the platform. The plan and state show the pool's set.
The platform keeps the set for nodes that join the pool. The ClusterType's template and the platform
decide whether changes also reach existing nodes in place or reach only nodes that join later.
Check your template and platform for how Nodes take the set on scale-up, replacement and change.

The provider reads and writes the pool's set on the platform. It leaves the cluster's Node objects alone.
Labels and taints that controllers or `kubectl` put directly on a Node stay outside the pool's set.
They never show as drift and the provider sends nothing about them.
The template determines whether reconciliation keeps them on the Node. Check that behavior on your platform.

A startup taint such as `example.com/startup=pending:NoSchedule` goes in the pool's `taints`.
Your controller removes it from each node once it's ready. The pool's set still lists it
for nodes that join, so the plan stays empty and the provider doesn't put it back.
Check whether the platform's reconciliation puts it back on the Node before relying on this workflow.
Changing the pool's `labels` sends no taints. Changing its `taints` sends the whole set, including the startup taint.
Check how your platform applies a change to existing nodes before changing that pool's `taints`.

## When apply sends a change

Apply sends each pool's change in its own request. It goes after any display name, tag, security group and storage changes.
It goes before node counts change or a ClusterType upgrade begins, so a scale-up adds nodes to the updated pool.
If the cluster is still running an operation, apply waits for it to settle first, within the update timeout.
That includes a change sent by an interrupted apply. After settlement, apply compares the saved base and intended sets
even when the running operation appears to have made the change. It sends only what still differs.

Preflight, admission, and dispatch share one `timeouts.update` deadline.
If an operation fails while apply is waiting under the update deadline, apply reads the failure events within that deadline.
If apply resumes an unfinished create, the recovery wait uses `timeouts.create`.
If the first preflight read already reports `active`, the update deadline starts before admission.
It covers the remaining edit checks and dispatch.

After its request, apply waits for the cluster to settle. It fails if the platform kept the pool's previous set.
When the change fails, state records the cluster as the platform reports it.
If a read before or after the change omits the pool, apply fails because it can't check that pool's set.
Apply sends the sets the plan shows changing against the sets the plan read.
It checks them on its last read before the request. If another client changed one after the plan,
apply refuses before sending and asks you to plan again.
The platform handles any change another client makes between that read and the request.

## What an upgrade keeps

A ClusterType upgrade leaves the cluster's labels and taints in place.
A new pool starts with the defaults from the first version on the upgrade path that lists it.
Later steps keep those defaults. When you upgrade from version 1 to 3, a pool that version 2 adds
keeps version 2's defaults even if version 3 has different defaults.

During an upgrade, a pool missing from a read counts as new only if the cluster's current ClusterType version doesn't list it.
In the apply that adds the pool, another set of labels or taints is refused. The plan warns about it, and the apply sends nothing.
The upgrade can't carry those sets, so the pool's first nodes would join without them.
Sets that equal the defaults need no write and can plan with the upgrade.
Examples are `{}` and `[]` for a pool with no defaults.
Apply checks them again against the route each step takes. If a version on the route changed status after the plan,
the pool might first appear at another version with other defaults. Apply refuses that step before sending it.
To use other sets, apply the upgrade first, then set the pool's `labels` and `taints`.
If the upgrade stops before the step that adds the pool, state doesn't record the pool.
The next plan adds it with the rest of the upgrade.

Apply compares the sets the plan shows the upgrade keeping with a settled read.
If another client changed them after the plan, apply refuses before sending anything.
If such a change is still running when apply starts, apply waits for it to settle before comparing the sets.
Apply rechecks the kept sets on its last settled read before each upgrade request.
If that read already shows the planned version, apply adopts the completed upgrade without sending another request.
It leaves the platform's sets in place.
If it still needs an upgrade request, apply refuses when this read omits a pool whose sets state records.
When you remove `taints` in the apply that upgrades, apply clears them before the upgrade against the sets the plan read.
A saved plan that only scales sends no labels or taints.

## What the plan refuses

The plan refuses null label values and keys or values that Kubernetes refuses.
A pool can have up to 64 labels and 32 taints. Two taints can't share a key and effect.
If the platform refuses a set, the apply shows the platform's reason.

The checks below fail the plan of a new or replaced cluster. For a change to an existing cluster the plan only warns,
and the apply refuses the whole change before it sends anything. `terraform destroy` still works with that configuration.

Keys reserved for Kubernetes or the platform's machines are refused.
When the plan can read the ClusterType, it refuses labels or taints on pools other than worker pools
and on a ClusterType without Kubernetes. For a pool an upgrade adds, it allows only the defaults
from the first version that lists the pool on the upgrade path.
If you set one of a pool's `labels` or `taints` and the omitted set has a key reserved on the pool's machines,
the plan refuses the change. This can happen with an old ClusterType. Set both sets.
A set whose value resolves during apply still counts as set.
For a replacement with another ClusterType or `id`, the plan checks the input as a create against its ClusterType.
If the plan can't read the ClusterType, apply refuses a pool the upgrade adds before sending anything.
The platform refuses any other invalid sets.
