# ADR 12: Put compatibility rules in executable repository checks

Status: Accepted

## Context

Documentation examples, schema descriptions, request boundaries, release notes, generated docs and test matrix records drift when their rules live only in review.

## Decision

Repository quality checks fail on new lint and security findings, malformed
or unformatted fixtures, and Python in examples. SonarQube matches approvals
by rule, package directory and normalized message, with runs of digits replaced
by `<number>` and whitespace collapsed. The gosec suppression check matches
approvals by rule, package directory and normalized statement text.
The number of named functions above Sonar cyclomatic complexity 15 may not
increase within a Go package against the pull request base. Renames and
moves within a package pass. A move to a different package counts as new
there. Handwritten provider Go files may have up to 500 code lines. The
provider packages come from the Go build graph, excluding the SDK. Keep
release comparisons in `make measure`.

See the [review records](../../TESTING.md#review-records) for decisions
maintainers record by hand.

Lint runs with revive at its defaults and reports zero. On a pull request, a commit that changes a lifecycle golden under `internal/acceptance/testdata/lifecycle` together with non-test Go code is refused, so a change can't rewrite the traces that judge it.
The check quotes the paths and escapes control characters when reporting a mixed commit.

Pull requests run the jobs selected by changed paths, with one version of
Terraform, one version of OpenTofu and one formal seed. The Terraform leg
checks rendered HCL. Full CI runs the complete CLI and seed matrices, plan
quality under both CLIs, formal verification and the audit checks. Go pull
requests also run the complexity and provider file size checks. A test requires every pull request job and matrix entry to have
a full CI counterpart.

The release dispatcher calls full CI with the validated tag's commit SHA.
Signing waits for that run and the existing release checks. PR acceptance
checks gaps using its fresh observations. The release verifies the real-API
record and the published test matrix because both depend on complete runs.
OpenSSF Scorecard
measures the repository and its default branch on full runs, including
pushes to main and the nightly schedule. The release run compares the overall
score and each check with the committed baseline. A lower score or missing
measurement blocks release.

## Test matrix evidence

The recorder wraps the provider's import, read, plan and apply calls. It preserves the protocol's optional list and action interfaces so a recorded provider can serve the same operations as a normal one. In-process providers keep observations in memory. A built provider binary records only when given a record file path and writes its observations alongside that file. The acceptance wrapper supplies the top-level test name. A missing name makes the matrix check fail. A recording failure is returned to the caller so a missing observation cannot silently pass.

Finish processes the observations after the suite because one Terraform command can plan the same object more than once and make calls concurrently. It scopes configuration history to each test, resource identity and working directory, using the explicit workspace for in-process runs that share the test process's directory. An object key uses all its sorted identity fields, since some resources have no `id` attribute. A create whose identity is unknown at plan is recorded at apply. The recorder caches schemas and identity fields by server type because every server of that type in the process serves the same build.

The recorder folds collection elements into their attribute paths and sorts the values for comparison. List element indexes are included in values where their order matters. Sorting normalizes set order, and the comparison omits null leaf values. Element positions and map keys do not add new attribute paths to the matrix.

Import credit follows the import through later commands in the same directory that plan without refreshing. Within a command, an imported path must keep its value across every relevant plan. This counts only paths preserved through both the generated configuration and the copy kept in state when the test framework plans both. Update or replace credit needs a change to an object's values and a configuration value that differs from its earlier values in the workspace. A replacing plan credits only the paths that cause replacement. A write-only change alone earns no update credit because Terraform applies it only with a stored change. A run records its finish marker only if it completes successfully without skips.

## Command output and optional probes

Command output keeps and returns the first write failure even when callers use an `io.Writer` for formatted output. This lets a command report failure when its output stream breaks without checking each formatting call separately. Optional executable probes suppress stderr and return the captured stdout even after a nonzero exit. They report whether the command succeeded, and inherit the process environment and directory when those settings are omitted.

## Rejected alternatives

Rules kept only by review convention, and tests that restate the implementation instead of parsing an independent source. Neither detects drift reliably.

## Consequences

A gate change needs an executable check that demonstrates the failure.
Code review covers changes to fixture intent and larger design tradeoffs.
See the [testing guide](../../TESTING.md#go-complexity-and-file-size).

Governed code: [repocheck](../../internal/repocheck/), [testmatrix](../../internal/testmatrix/), [request_rule_internal_test.go](../../internal/provider/request_rule_internal_test.go) and [examples_internal_test.go](../../internal/provider/examples_internal_test.go).
