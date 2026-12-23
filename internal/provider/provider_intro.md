Manages k0rdent AI infrastructure through the k0rdent AI API.

[Install the provider](guides/install.md) and set up [credentials in the environment](guides/authentication.md). Then follow [getting started](guides/getting-started.md). Terraform and OpenTofu versions are in the [support matrix](guides/support-matrix.md).

Use the [local walkthrough](guides/walkthrough.md) to try the provider without an account. Use the [GPU cluster pipeline](guides/gpu-cluster-pipeline.md) to pin a ClusterType version and configure worker pools.

Before deploying, review [known limitations](guides/known-limitations.md) and [performance and scale](guides/performance.md). For an upgrade, check [provider and platform migrations](guides/compatibility.md) or [ClusterType upgrades](guides/cluster-type-upgrades.md).

A few values still have to be written as literals, because no read a tenant credential can make supplies them. The [hardcoded values]({{hardcoded_values_link}}) guide names each known gap and the side that has to change.
