# Measuring each product the same way every time

This repository holds four products: the Terraform provider, the Go SDK, the fake k0rdent API and the docs. `make measure` reports each product on its own, with the same scope, tools and settings every run. A count for the whole repository is never a count for the provider.

## Run it

```sh
make measure
```

It writes `measure-out/results.tsv` and prints a table with one row per product and measure. Every row carries the method digest, so two results only compare when they used the same method.

Run `make measure` by hand before a release to compare with peer projects or an
earlier checkout. Compare reports produced with the same measurement method.
CI compares the number of named functions above Sonar cyclomatic complexity 15
per package against the PR base. Renames and moves within a package pass.
CI limits handwritten provider Go files to 500 code lines using the Go build
graph. Both CI checks run independently of `products`.

## What owns each file

[`products`](products) gives every tracked file exactly one bucket. The first matching entry wins. A file no entry matches fails the run, so nothing goes uncounted.

| Bucket | What it is | Ships to users |
| --- | --- | --- |
| provider | the Terraform provider, what `go list -deps .` links minus the SDK | yes, in the provider binary |
| sdk | the hand-written Go SDK under `internal/k0rdent` | yes, in the provider binary |
| generated-client | code generated from the OpenAPI spec | yes, in the provider binary, owned by no product |
| fake-api | the in-process fake of the k0rdent API | no, tests only |
| docs | guides, registry docs, examples, README, changelog | yes, on the registry |
| test-harness | acceptance tests and their shared helpers | no |
| dev-tools | repository tooling, CI, release tooling, formal models | no |
| meta | licence, security policy and similar files | no |

The run also checks the split against the build. Every non-test Go file in a first-party package the provider binary links must be in provider, sdk or generated-client. Every non-test Go file in provider must be in a linked package directory. SDK packages may sit outside the binary, because the SDK also serves its own users. Files selected by other build tags in those directories still belong to the package. A build ownership failure leaves the measurement table available for diagnosis and returns a failing exit status.

Use `go run ./internal/tools/measure -tree DIR` to measure another checkout. It uses that checkout's Git index for the file list and reads its working files. Add new files to the index before measuring a local change. `-products FILE` overrides the checkout's products file. Relative override and receipt paths resolve from the directory where you launch the command.

## What it measures

Size measures count non-test Go lines with comments and blank lines left out. Finding measures count what each tool reports at the settings below, attributed to a bucket by file path. The tool reports suppression-free counts where the scanner supports them. Each finding measure is reported as a total and per 1,000 non-test lines of that bucket.

| Measure | Tool and settings |
| --- | --- |
| lines | non-test Go lines, physical lines containing Go code |
| gosec | pinned `ci/gosec`, `-nosec`, default rules, one analysis worker |
| staticcheck | pinned `ci/staticcheck`, default checks with `-show-ignored`. The standalone pin is `honnef.co/go/tools v0.8.1`, the engine in golangci-lint v2.13.2. |
| golangci-lint | pinned version and the repository's `.golangci.yml` with its generated-file exclusion turned off, both issue caps set to zero and `nolintlint` disabled. Version 2 still applies its built-in suppression filter. |
| nolint-lines | physical Go comment lines with a golangci-lint suppression directive, counted once per line |
| cognitive complexity | functions over 15 using the cognitive ratchet's gocognit scorer. Generated files are scored too. Tests are scored apart from other files in the same package. |
| function-parameters | Go function and method declarations with at least 6 entries in the parameter list. Each parameter field, including a group of names sharing a type or a variadic parameter, contributes one. Each comment at the parameter-list level also contributes one. Receivers, result lists, type parameters and function literals are outside this check. |
| boolean-logic | Go `&&` and `\|\|` expressions at logical depth 4. Each logical ancestor adds one level, including across intervening parentheses or other node types. The finding marks the expression at that depth. |
| file-complexity | Go files with cognitive complexity of at least 50 under Qlty's whole-file traversal. The sum includes nested control flow, alternatives, labeled jumps, direct recursion and changes between logical operators in source order. Logical operator runs can span functions. |
| govulncheck | distinct vulnerability IDs reported at symbol level in the provider binary, using the live database pinned by URL. The denominator combines provider, SDK and generated-client lines. |
| SonarQube | issues from the SonarQube receipt when `SONAR_RESULT` is set, using its `issues` entries and their `component` paths. A receipt with only aggregate totals cannot provide bucket counts. |

The Go package loaders and provider build use Linux/amd64, CGO disabled and the Go version in the measured checkout's main module. All scanners run from the repository root. The pinned gosec build loads each package by directory, keeping its file and import metadata together. Generated files are graded like hand-written ones, because the generated client ships in the binary. Each scanner's normal test-file behavior applies. A finding with no tracked owner makes that scan unavailable.

A measure that cannot run has `not-measured` in `total` and its reason in `per_kloc`. A numeric row uses `n/a` for a line count or an empty denominator. The SonarQube receipt is optional and a missing receipt produces one row for the whole scan.

Every source measure also has an `sdk+generated-client` row for the SDK together
with the generated client it is built on. The cyclomatic row counts named
functions above 15 using SonarGo 1.47's rule.

The three Go structure measures use `go/ast` and scan tracked Go files outside `**/testdata/**`, including test and generated files elsewhere. They ignore suppression directives. The thresholds are inclusive and come from [Qlty v0.677.0's default configuration](https://github.com/qltysh/qlty/blob/v0.677.0/qlty-config/default.toml#L494-L507). The scoring follows the [Go language rules](https://github.com/qltysh/qlty/blob/v0.677.0/qlty-analysis/src/lang/go.rs), [structure checks](https://github.com/qltysh/qlty/tree/v0.677.0/qlty-smells/src/structure/checks) and [cognitive visitor](https://github.com/qltysh/qlty/blob/v0.677.0/qlty-smells/src/metrics/metrics/cognitive.rs).

## Changing the method

The method digest covers this file, `products`, `scanners.go`, the gosec build patch, the scanner modules and their checksums, `.golangci.yml`, the Makefile, the Go version in the main module, the measurement tool’s Go compiler version and the scanner versions used. The Go structure measures add their Qlty reference version, all three thresholds and the rule sources `qlty.go` and `qlty_complexity.go`. The cyclomatic measure adds its rule source and threshold. A SonarQube receipt contributes its scanner image when present. A change needs the maintainer's approval in the pull request and a line in the changelog below. Before a new result is compared with an old one, the old tree is measured again under the new method.


## Method changelog

| Date | Change |
| --- | --- |
| 2026-12-16 | First version. |
| 2026-12-16 | Before the first baseline: generated files in nested folders belong to generated-client, SDK packages may sit outside the provider binary, generated code is graded by every scanner, and the generated client and the SDK with it are gated. |
| 2026-12-16 | Update the standalone Staticcheck tool's dependency graph to address GO-2026-6179 and GO-2026-6180. |
| 2026-12-17 | Add three Go structure measures using Qlty v0.677.0's defaults, measured at the existing baseline revision `05db9f389`. Gate both increases and drops in applicable totals. |
| 2026-12-17 | Extract direct-recursion detection from the Qlty cognitive visitor. Re-measure the baseline with the updated rule source and the same scoring. |
| 2026-12-17 | Exclude `**/testdata/**` from the three Go structure measures, matching Qlty and Sonar's fixture exclusion. |
| 2026-12-17 | Run gosec on Unix through a short temporary symlink under `/tmp` so the largest provider package fits in one loader batch. Include `scanners.go` in the method digest. |
| 2026-12-17 | Use the shared `internal/tools/internal/gosecpath` helper from `scanners.go` to give the Unix gosec loader a short path. |
| 2026-12-18 | Build pinned gosec with directory-based package loading on all platforms. File-argument batches can omit imports used only by later batches. Directory loading also stops counting the root package a second time for each test-only directory. |
| 2026-12-18 | Count named functions above 15 using the SonarGo cyclomatic complexity rule and include its source and threshold in the method digest. |
| 2026-12-31 | Assign the hardware and ownership helpers to the test harness and the signal handlers to the provider. |
