# ADR 12: Put compatibility rules in executable repository checks

Status: Accepted

## Context

Documentation examples, schema descriptions, request boundaries, release notes, generated docs and test matrix records drift when their rules live only in review.

## Decision

Write the repository and release gates in Go, as tests that parse the provider's registry, its documentation and its workflows. Check examples against schemas, request restrictions against the lint configuration and changelog entries against release changes. Check in the unknown value budget in `ci/unknown-budget.json` and accepted fake API drift in `ci/fake-drift-accepted.json`. Record functions deadcode may find unreachable, with their reasons, in `ci/deadcode-kept.tsv`. The local cognitive complexity check holds the count of functions above 15 in `ci/cognitive-complexity.tsv`.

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

A gate change needs a test that shows it fails on what it refuses. Add an executable check for new compatibility rules where practical. The cognitive complexity ratchet in `ci/cognitive-complexity.tsv` only moves down.

`make comment-ratchet` reports provider comment density, provider per-file counts and the SDK non-doc comment count. Exceeding a recorded count or density prints an informational warning. CI shows the results in the step summary. The report leaves the references in `ci/comment-density.tsv` and `ci/comment-lines.tsv` as supplied. Contributors can update those files as needed. Invalid input and parse errors fail the command.

The density report compares comment-only lines and nonblank code lines against the `provider` row in `ci/comment-density.tsv`. It counts documentation and directives in handwritten non-test Go outside `internal/k0rdent`, excluding generated files, fixtures, vendor code, and hidden work directories. Mixed lines and raw-string contents count as code. Blank lines are excluded.

The per-file report compares files listed in `ci/comment-lines.tsv`, including files renamed from a listed path. It excludes `internal/k0rdent`, declaration docs, package docs, and directives. Set `COMMENT_BASE` to compare renames against a different ref. To generate a per-file reference, run `go run ./internal/tools/commentratchet -write`.

The `-sdk-baseline` report compares the SDK non-doc count with the `sdk` row in `ci/comment-density.tsv`. It scans all Go under `internal/k0rdent`, including tests and generated files. It excludes package docs and top-level declaration docs, including grouped type, variable, and constant declarations. Field docs, interface method docs, local declaration docs, inline comments, loose comments, and directives count.

The `-sdk-godoc` check still requires 100% coverage of exported functions, methods, types, variables, and constants in handwritten non-test Go under `internal/k0rdent`. `make nolint-check` still requires a reason for every suppression.

Governed code: [repocheck](../../internal/repocheck/), [testmatrix](../../internal/testmatrix/), [commentratchet](../../internal/tools/commentratchet/), [request_rule_internal_test.go](../../internal/provider/request_rule_internal_test.go) and [examples_internal_test.go](../../internal/provider/examples_internal_test.go).
