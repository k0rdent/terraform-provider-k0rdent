# Performance and scale

How large a configuration can be, and how long its commands take.

## Supported limit

**1,000 managed resources in one configuration** (one root module, one
state).

At that size, these historical `da0afb34` measurements used Terraform's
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
- A higher `-parallelism` speeds up apply against a slow platform. At 50ms,
  apply of 1,000 went from 54s at 10 to 20s at 32. Past the platform's rate
  limit it stops helping, and the provider backs off when told to.

## Figures at `-parallelism=10`

These are historical measurements from `make bench` at revision `da0afb34`,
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

## Not covered

- A real platform at this size. No run at 1,000 has been made against a
  real deployment yet.
- Timeouts at size. Each timeout is tested on its own in unit tests.
- Data sources. The figures cover none. A list data source reads every
  page of its collection on each plan.
