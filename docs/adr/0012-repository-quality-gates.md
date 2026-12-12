# ADR 12: Put compatibility rules in executable repository checks

Status: Accepted

## Context

Documentation examples, schema descriptions, request boundaries, release notes, generated docs, test matrix records and comment volume drift when their rules live only in review.

## Decision

Write the repository and release gates in Go, as tests that parse the provider's registry, its documentation and its workflows. Check examples against schemas, request restrictions against the lint configuration and changelog entries against release changes. Check in the unknown value budget in `ci/unknown-budget.json`, the accepted fake API drift in `ci/fake-drift-accepted.json` and the comment-line ceilings for existing files in `ci/comment-lines.tsv`. Record functions deadcode may find unreachable, with their reasons, in `ci/deadcode-kept.tsv`. The local cognitive complexity check holds the count of functions above 15 in `ci/cognitive-complexity.tsv`.

The SonarQube job runs the pinned scanner with the comprehensive Go profile on a fresh private CI service. Store the reviewed findings in `ci/sonar-issues.tsv` so each run has the review decisions. The check matches each finding by rule, file and enclosing function. It fails on an unlisted finding or a row that doesn't match a finding. The scorecard reports complexity and code smell measures for reference. Duplicated lines must stay at or below 0.1% across the Go source the scan covers. See [SonarQube in the testing guide](../../TESTING.md#sonarqube) for how to update the list.

Lint runs with revive at its defaults and reports zero. On a pull request, a commit that changes a lifecycle golden under `internal/acceptance/testdata/lifecycle` together with non-test Go code is refused, so a change can't rewrite the traces that judge it.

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

A gate change needs a test that shows the gate fails on what it refuses. A new compatibility rule should gain an executable gate where practical. A ratchet only moves down. `make comment-ratchet` holds the repository-wide comment count and the ratio of comment-only lines to nonblank code lines using the recorded pair in `ci/comment-density.tsv`. The peer measure includes documentation and directives in handwritten non-test Go. It excludes generated files, fixtures, vendor code, and hidden work directories. The baseline stores code lines followed by comment lines so the gate can compare exact ratios. Mixed lines and the contents of raw
strings count as code. Blank physical lines are excluded.

The per-file check in the same target holds the ceilings in `ci/comment-lines.tsv`. It exempts declaration docs, package docs, and directives, so files can document new exported names. The check lowers a listed ceiling when the count drops, carries it to a
renamed path, and drops rows for removed files. It never adds an unlisted
file. A temporary Git index lets Git detect renames against the merge base
even before a change is staged. CI requires the updated list. To check a
different list or reference, use `go run ./internal/tools/commentratchet`
with `-baseline FILE` or `-base REF`. Its `-write` flag is for establishing a
first baseline and accepts current counts, including growth.

Governed code: [repocheck](../../internal/repocheck/), [testmatrix](../../internal/testmatrix/), [commentratchet](../../internal/tools/commentratchet/), [request_rule_internal_test.go](../../internal/provider/request_rule_internal_test.go) and [examples_internal_test.go](../../internal/provider/examples_internal_test.go).
