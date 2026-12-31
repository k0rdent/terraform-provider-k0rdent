---
page_title: "Performance and scale"
subcategory: "Reference"
description: |-
  Estimate configuration size and operation times.
---

# Performance and scale

How large a configuration can be, and how long its commands take.

## Supported limit

**1,000 managed resources in one configuration** (one root module, one
state).

At that size, these historical measurements used Terraform's
default `-parallelism=10`:

| Command | Local fake (3ms a request) | Remote platform (50ms a request) |
| --- | ---: | ---: |
| `terraform plan` | 2s | 7s |
| `terraform plan -refresh-only` | 1s | 6s |
| `terraform apply`, creating all 1,000 | 29s | 54s |

Apply times leave out how long the platform takes to build each object. The
50ms column is a model against the same historical baseline, not a measurement
of a real deployment.

- Plan and refresh read each resource about once, so their time grows in
  step with the resource count.
- Past 1,000, Terraform's own work grows faster than the count. Split the
  configuration instead.

## Larger estates

Split into several configurations, each with its own state:

1. Shared networking: networks, subnets, security groups and VPC
   peerings.
2. One per cluster or instance group, with its file stores and VPC
   security group bindings.
3. Notifications: webhook subscriptions.

A configuration reads what another manages through data sources
(`k0rdent_networks`, `k0rdent_security_groups`, `k0rdent_vpcs` and others),
or through `terraform_remote_state`.

- Don't use `-target` or `-refresh=false` to speed up routine plans. Both
  hide part of the estate from the plan.
- Higher `-parallelism` can speed up an apply. At 50ms per request, the
  historical model estimated 54s for 1,000 resources at 10 and 20s at 32.
  See [rate limits and retries](known-limitations.md#behavior-under-load) for what
  happens when the platform throttles requests.

## Figures at `-parallelism=10`

These are historical measurements from an earlier run of `make bench`,
against the local fake at 3ms a request. The restored target and nightly run
provide the current regression check. These figures remain the historical
baseline, not a measurement of the current build:

| Resources | plan (s) | refresh (s) | apply (s) | destroy (s) |
| ---: | ---: | ---: | ---: | ---: |
| 10 | 0.14 | 0.14 | 1.52 | 0.85 |
| 100 | 0.36 | 0.25 | 2.95 | 2.51 |
| 500 | 1.18 | 0.69 | 14.00 | 11.56 |
| 1,000 | 2.22 | 1.24 | 29.01 | 28.34 |

- 3ms is the median request time of a local kind stack.
- Apply makes about 7 requests a resource against the fake. Two of them are
  the plan-time reads that refuse a network, subnet or security group the
  platform owns, once in the plan and once in the apply's own plan. A real
  platform takes longer to settle each object, so it needs more reads, one per
  `poll_interval`.
- The provider's memory grows by about 0.1 MiB a resource during a plan,
  about 140 MiB at 1,000.

## Operation timeout defaults

The provider's `operation_timeout` defaults to `2h`. Cluster and instance
group creation and deletion allow `3h` when that setting is omitted because
hardware provisioning and release can exceed the general wait. Cluster updates
allow `6h30m`, because an upgrade can replace the control plane nodes one at a
time. An explicit provider timeout applies to all operations unless the
resource overrides it.
These are wait limits. Actual durations depend on the operation and deployment.

| Resource or action | Operation | Default | Published platform timing used by the default |
| --- | --- | --- | --- |
| [File store](../resources/file_store.md#timeouts) | `create` | `2h` | No published figure |
| [File store](../resources/file_store.md#timeouts) | `update` | `2h` | No published figure |
| [File store](../resources/file_store.md#timeouts) | `delete` | `2h` | No published figure |
| [Instance group](../resources/instance_group.md#timeouts) | `create` | `3h` | No published figure |
| [Instance group](../resources/instance_group.md#timeouts) | `update` | `2h` | No published figure |
| [Instance group](../resources/instance_group.md#timeouts) | `delete` | `3h` | No published figure |
| [Kubernetes cluster](../resources/kubernetes_cluster.md#timeouts) | `create` | `3h` | No published figure |
| [Kubernetes cluster](../resources/kubernetes_cluster.md#timeouts) | `update` | `6h30m` | No published figure |
| [Kubernetes cluster](../resources/kubernetes_cluster.md#timeouts) | `delete` | `3h` | No published figure |
| [Network](../resources/network.md#timeouts) | `create` | `2h` | No published figure |
| [Network](../resources/network.md#timeouts) | `update` | `2h` | No published figure |
| [Network](../resources/network.md#timeouts) | `delete` | `2h` | No published figure |
| [Project](../resources/project.md#timeouts) | `delete` | `2h` | No published figure |
| [Security group](../resources/security_group.md#timeouts) | `create` | `2h` | No published figure |
| [Security group](../resources/security_group.md#timeouts) | `update` | `2h` | No published figure |
| [Security group](../resources/security_group.md#timeouts) | `delete` | `2h` | No published figure |
| [Subnet](../resources/subnet.md#timeouts) | `create` | `2h` | No published figure |
| [Subnet](../resources/subnet.md#timeouts) | `delete` | `2h` | No published figure |
| [VPC peering](../resources/vpc_peering.md#timeouts) | `create` | `2h` | No published figure |
| [VPC peering](../resources/vpc_peering.md#timeouts) | `delete` | `2h` | No published figure |
| [VPC security group bindings](../resources/vpc_security_groups.md#timeouts) | `create` | `2h` | No published figure |
| [VPC security group bindings](../resources/vpc_security_groups.md#timeouts) | `update` | `2h` | No published figure |
| [VPC security group bindings](../resources/vpc_security_groups.md#timeouts) | `delete` | `2h` | No published figure |
| [Ephemeral cluster kubeconfig](../ephemeral-resources/cluster_kubeconfig.md#timeouts) | `open` | `2h` | No published figure |
| [Cluster cancellation action](../actions/cluster_cancel_operation.md#timeouts) | `invoke` | `2h` | No published figure |
| [Instance power action](../actions/instance_power.md#timeouts) | `invoke` | `2h` | No published figure |

Webhook subscriptions declare no resource timeout block. Their API calls
return synchronously.

The [cluster resource reference](../resources/kubernetes_cluster.md#measured-run-times)
records a hardware cluster create that took 112 minutes on Terraform 1.15.5.
The published record gives the run date (2026-12-12) and hardware family.
Use the figure only for that run. The node count and exact platform and
ClusterType versions are unavailable. Compare hardware
figures using the same platform and provider versions, ClusterType version,
hardware, pool sizes and phase boundaries. Time API acceptance to authenticated
`/readyz`, all Nodes Ready, and delete confirmation separately.

## Not covered

- A real platform at this size. No run at 1,000 has been made against a
  real deployment yet.
- Timeouts at size. Each timeout is tested on its own in unit tests.
- Data sources. The figures cover none. A list data source reads every
  page of its collection on each plan.
