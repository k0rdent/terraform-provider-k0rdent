# Running the provider against the local fake

The demo runs the real provider against a control plane simulated on
loopback. Its result applies to what the fake models. For tests that talk to
the real API, see [TESTING.md](../TESTING.md#make-real-api-check).

Run `make demo` to apply, re-plan, scale, import and destroy a demo cluster.
See the [demo commands](../TESTING.md#make-demo) for keeping the fake running,
opening a shell in a runner that stops background jobs and setting up a second
shell. Go and Terraform or OpenTofu need to be installed. The first build may
need network access to populate the Go module cache.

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
