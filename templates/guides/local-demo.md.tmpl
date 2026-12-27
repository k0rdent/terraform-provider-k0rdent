---
page_title: "Running the provider against the local fake"
subcategory: "Walkthroughs"
description: |-
  Try the provider against a simulated control plane.
---

# Running the provider against the local fake

The demo runs the provider against a control plane simulated on loopback.
To check a real deployment, follow the [hardware walkthrough](walkthrough-hardware.md)
or the [API walkthrough](walkthrough-api.md).

From a writable copy of the source, run `make demo` to apply, re-plan, scale,
import and destroy a demo cluster. Install Go and Terraform or OpenTofu
first. The first build may need network access for Go modules.
See [building from source](build-from-source.md#build-it) for the source files.

Use `DEMO_KEEP=1 make demo` to leave the fake running. Run
`make demo-env` to print the environment setup for a second shell,
`make demo-session` to open a shell tied to the fake, and
`make demo-down` to stop a fake you kept running.

| Variable | Purpose |
| --- | --- |
| `DEMO_RUN_DIR` | Run files and fake ownership, under `.demo` by default. Use a distinct directory for concurrent runs. |
| `DEMO_TF_DIR` | Disposable Terraform working directory, under the run directory's `terraform` subdirectory by default. |
| `TF_BIN` | CLI to launch. The default lookup tries Terraform, then OpenTofu. |
| `DEMO_KEEP=1` | Leave the fake started by a full demo running. |
| `DEMO_WORKERS` | Target number of workers at the scale step, four by default. |
| `DEMO_CLUSTER` | Name of the cluster to import. |

## Ownership and cleanup

Before any cleanup, the demo refuses preexisting `terraform.tfstate`,
`terraform.tfstate.backup` or `.terraform.lock.hcl` in a working directory
outside its run directory. Use a disposable directory for `DEMO_TF_DIR`.
Cleanup removes `.terraform`, `.terraform.lock.hcl`, `terraform.tfstate` and
`terraform.tfstate.backup` from that directory.

The demo keeps credentials in the run directory and passes them to the
provider through Terraform's environment. It checks the run directory
again after creation to catch a path planted during setup. Reading the mode
back catches filesystems that ignore permission changes. Cleanup verifies
the fake's owner token before stopping it, so another run can keep using
its own server.

A normal demo lets the active CLI command finish handling the interrupt and
starts no further CLI commands. An interactive session shares its process
tree with the fake for runners that stop child processes when a command exits.
Interrupting the session or leaving its shell stops the fake.
The compiled demo command returns the shell's exit status, or 128 plus the
signal number if a signal killed the shell. `make demo-session` runs the demo
through `go run`, and Make reports a failed recipe with its own exit status.

## Import

Import records every node pool the platform returned. The example manages
one, so the first plan can narrow the set tracked in state. Applying that
change without changing the configured pool sends no request to change the
cluster.
