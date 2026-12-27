# ADR 12: Put compatibility rules in executable repository checks

Status: Accepted

## Context

Documentation examples, schema descriptions, request boundaries, release notes, generated docs, test matrix records and comment volume drift when their rules live only in review.

## Decision

Write the repository and release gates in Go, as tests that parse the provider's registry, its documentation and its workflows. Check examples against schemas, request restrictions against the lint configuration and changelog entries against release changes. Keep ratchets and exception ledgers checked in: `ci/unknown-budget.json`, `ci/fake-drift-accepted.json` and the comment-line ceilings of existing files in `ci/comment-lines.tsv`.

## Rejected alternatives

Rules kept only by review convention, and tests that restate the implementation instead of parsing an independent source. Neither detects drift reliably.

## Consequences

A gate change needs a test that shows the gate fails on what it refuses. A new compatibility rule should gain an executable gate where practical. A ratchet only moves down. `make comment-ratchet` checks only the files listed in `ci/comment-lines.tsv`. It doesn't count doc comments, the ones go/ast attaches to a declaration, or the package doc. Go expects them on exported names, so a ceiling mustn't stop anyone documenting a new one, and review handles a doc comment that only restates the code. Directives don't count either. It fails when a listed file's other comment lines grow past its ceiling, lowers the ceiling when they shrink, carries the ceiling to a renamed file's new path and drops a deleted file's row. A new file isn't listed, so it has no ceiling, and nothing adds it. CI fails when the rewritten list isn't committed.

Governed code: [repocheck](../../internal/repocheck/), [testmatrix](../../internal/testmatrix/), [commentratchet](../../internal/tools/commentratchet/), [request_rule_internal_test.go](../../internal/provider/request_rule_internal_test.go) and [examples_internal_test.go](../../internal/provider/examples_internal_test.go).
