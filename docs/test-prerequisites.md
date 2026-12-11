# Checking local test prerequisites

Run `make doctor` from the repository root before starting the test suite.
It reports two groups. The local fake tools must be available to run
`make check`, `make demo` and `make plan-fake`. A kind cluster and its tools
are needed for the [local real API checks](../TESTING.md#make-real-api-check).
A missing kind prerequisite produces a warning. `make doctor` fails when a
local fake prerequisite is missing or the report can't be written. The
compiled doctor utility uses status 1 for a missing prerequisite and 2 for a
report write failure. Make reports its own failure status.

The Go version in `go.mod` sets the floor, including its patch number.
Install the linter through `make lint-install`. The configuration needs
golangci-lint v2, and a linter built with an older Go version can reject the
module. When local Terraform commands need a provider development override,
check that `TF_CLI_CONFIG_FILE` names a real file. Terraform can warn about
a missing file and later report a lock-file error after ignoring the override.

The kind check expects at least six CPU cores in the Docker guest. With a
small allocation the cluster can start while its pods remain pending.
