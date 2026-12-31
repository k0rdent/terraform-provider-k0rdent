# Terraform provider for k0rdent AI.
#
# Target names follow the KCM provider's Makefile (build, install, testacc,
# fmt, lint, docs, mod), the convention worth taking from it.

# Keep PROVIDER_NAME and NAMESPACE in sync with internal/provider/names.go.
PROVIDER_NAME ?= k0rdent
NAMESPACE     ?= k0rdent
REGISTRY      ?= registry.terraform.io
VERSION       ?= 0.1.0

BINARY  := terraform-provider-$(PROVIDER_NAME)
OS_ARCH := $(shell go env GOOS)_$(shell go env GOARCH)
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

GOLANGCI_LINT_VERSION ?= v2.13.2
GORELEASER_VERSION    ?= v2.18.2
TFPLUGINDOCS_VERSION  ?= v0.25.0
TFPROVIDERLINT_VERSION ?= v0.31.0
TFLINT_VERSION        ?= v0.66.0
TERRAFMT_VERSION      ?= v1.0.1
GOVULNCHECK_VERSION   ?= v1.8.0
GOVULNCHECK_DB        ?= https://vuln.go.dev
ACTIONLINT_VERSION    ?= v1.7.12

# The Go the signed release is built with. release-dispatch.yml, the docs job
# and the release rehearsal in ci.yml read the same file through setup-go's
# go-version-file, so raising it is a one-line change that the build and the
# vulnerability gate both see.
RELEASE_GO_VERSION ?= $(shell cat .go-release-version)

# golangci-lint refuses to load .golangci.yml when the binary was built with a
# Go older than this module's `go` directive. `go install` without GOTOOLCHAIN
# can produce that binary even when the module itself builds (Go will download
# a newer toolchain for the module, then still compile the linter with the
# older local one). Pin the install to go.mod so `make lint-install` is enough.
MODULE_GO_VERSION ?= $(shell awk '/^go / {print $$2; exit}' go.mod)
GOLANGCI_LINT_GOTOOLCHAIN ?= go$(MODULE_GO_VERSION)

TOOLS_BIN      ?= $(CURDIR)/.tools/bin
GORELEASER     ?= $(TOOLS_BIN)/goreleaser
TFPLUGINDOCS   ?= $(TOOLS_BIN)/tfplugindocs
TFPROVIDERLINT ?= $(TOOLS_BIN)/tfproviderlint
TFLINT         ?= $(TOOLS_BIN)/tflint
TERRAFMT       ?= $(TOOLS_BIN)/terrafmt
# Workflow jobs pass the directory of the CLI they installed and checked.
# Put it first on PATH for Make recipes and the programs they start.
ifneq ($(VERIFIED_CLI_DIR),)
export PATH := $(VERIFIED_CLI_DIR):$(PATH)
endif

TF_BIN         ?= terraform
TF_REGISTRY_HOST ?= registry.terraform.io
TESTACC_PARALLEL ?= 8

.DEFAULT_GOAL := check

.PHONY: help
help: ## List targets
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

.PHONY: check
check: hygiene pin-age-check dependency-age-check public-text-check secrets-check doc-commands golden-commits-test golden-commits-check fmt-check sdk-godoc-check vet lint nolint-check test-provider-gosec deadcode test test-case-tables client-check docs-check docs-hcl-check test-hcl-ratchet provider-lint examples-fmt-check examples-lint vulncheck vulncheck-binary security-exceptions-check osv-check changelog-check actionlint zizmor provider-file-size-check build shellcheck install-syft-test signing-key-check-test repo-advisories examples-python-check ## The default local verification suite

# List the split SDK release checks for one resolved commit. Each machine uses
# a detached worktree at that commit and records its results with the full SHA.
.PHONY: sdk-gates
sdk-gates: export SDK_GATE_TREE = $(TREE)
sdk-gates: ## List the SDK release checks for TREE=<sha>
	@test -n "$$SDK_GATE_TREE" || { printf '%s\n' 'Usage: make sdk-gates TREE=<sha>'; exit 1; }
	@tree="$$(git rev-parse --verify --end-of-options "$$SDK_GATE_TREE^{commit}")" || exit 1; \
	printf '%s\n' "SDK gate tree $$tree" 'Use a detached worktree at this commit and the comparison base described in TESTING.md#sdk-verification.' \
	  '' 'Builder checks' \
	  '  make hygiene' \
	  '  sdk_base_archive=$$(mktemp -d)' \
	  '  git archive "$$BASE" | tar -x -C "$$sdk_base_archive"' \
	  '  GOSEC_BASE="$$sdk_base_archive" make gosec-check' \
	  '  git diff --exit-code "$$BASE" HEAD -- internal/acceptance/testdata/lifecycle ci/tested-resource-attributes.tsv docs/testing-matrix.md' \
	  '  make -k check GOLDEN_RANGE="$$BASE..HEAD"' \
	  '  FORMAL_TLA_JAR="$$JAR" JAVA_BIN="$$JAVA" go test ./formal/... -count=1 -v -timeout 15m' \
	  '  Run the human-facing checker on the public text and review the commit messages.' \
	  '' 'First computer' \
	  '  Use Terraform 1.15.5, 1.16.7, 1.17.3 and the 1.15.8 control, plus OpenTofu 1.12.15 and 1.13.13.' \
	  '  Put each verified CLI on PATH in turn and set CLI to terraform or tofu.' \
	  '  make test-fake-lifecycle test-fake-plan-quality test-fake-upgrade TF_BIN="$$CLI" UPGRADE_CLIS="$$CLI" PREVIOUS=v0.1.0' \
	  '  Set TESTACC_ATTRIBUTE_RECORD=1 on Terraform 1.15.5 and compare the record with ci/tested-resource-attributes.tsv.' \
	  '  Set TESTACC_HCL=1 for the rendered-HCL lifecycle check on Terraform 1.16.7.' \
	  '  make test-fake-walkthrough test-fake-walkthrough-api test-fake-pipeline test-fake-drift test-fake-configuration' \
	  "  With the authorized $$(cat ci/real-api/api-version) stack, run these in order." \
	  '  make test-kind-stack' \
	  '  make test-kind-verify' \
	  '  make test-kind-release' \
	  '  make real-api-record-release-check' \
	  '  Hardware runs once on the final tree after fake and kind pass there. Use make test-hardware-release.' \
	  '' 'Independent SDK verification' \
	  '  SONAR_CI_RUN=1 SONAR_RESULT_OUT="$$RECEIPT" go test ./internal/repocheck -count=1 -v -run "^TestSonarCI$$"' \
	  '  Run the paired mutation replay and planted checks in TESTING.md#sdk-verification.'

.PHONY: vulncheck
vulncheck: ## Gate S6: reachable known vulnerabilities, under the CI Go and the release Go
	# Reachability analysis reports the vulnerable code this build can call
	# instead of listing findings across the whole module graph.
	# It needs the network for the vulnerability database.
	# Scan each release platform to cover platform-specific source files and tags.
	# The root main package is the release's sole build target, so darwin and
	# windows scan it and its imports.
	# Linux scans every package, which adds the test helpers and tools CI runs:
	# some of them use Unix-only syscalls and don't build for windows.
	# Standard library findings belong to the Go version running the scan.
	# The CI Go can be clean while the Go that builds signed binaries has
	# advisories. GOTOOLCHAIN downloads the release Go if it isn't installed.
	# Set the target only at execution so the scanner itself runs on the host.
	@status=0; \
	for p in $(RELEASE_PLATFORMS); do \
		scan="env CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/}"; \
		case $$p in linux/*) pkgs=./... ;; *) pkgs=. ;; esac; \
		echo "govulncheck $$p (CI Go)"; \
		go run -exec "$$scan" golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) $$pkgs || \
			{ echo "vulncheck: $$p failed under the CI Go" >&2; status=1; }; \
		echo "govulncheck $$p (release Go $(RELEASE_GO_VERSION))"; \
		GOTOOLCHAIN=go$(RELEASE_GO_VERSION) go run -exec "$$scan" golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) $$pkgs || \
			{ echo "vulncheck: $$p failed under the release Go" >&2; status=1; }; \
	done; \
	exit $$status

.PHONY: build-release-binaries
build-release-binaries: ## Build release binaries into DIST=<dir> without scanning them
	# The flags mirror .goreleaser.yaml, including its release Go, VCS stamping
	# and stripped ldflags. BINARY_SHA256_MANIFEST optionally records the hashes,
	# keyed by platform directory, for scripts/check-release-binaries.sh.
	@status=0; \
	if [ -z "$(DIST)" ]; then \
		echo "build-release-binaries: set DIST to the output directory" >&2; \
		exit 1; \
	fi; \
	mkdir -p "$(DIST)" || exit 1; \
	for p in $(RELEASE_PLATFORMS); do \
		ext=""; \
		case $$p in windows/*) ext=.exe ;; esac; \
		out="$(DIST)/$${p%/*}_$${p#*/}/terraform-provider-$(PROVIDER_NAME)_v$(VERSION)$$ext"; \
		mkdir -p "$${out%/*}" || exit 1; \
		echo "go build $$p (release Go $(RELEASE_GO_VERSION))"; \
		if ! env CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} GOTOOLCHAIN=go$(RELEASE_GO_VERSION) \
			go build -trimpath -buildvcs=true -ldflags "-s -w -X main.version=$(VERSION)" -o "$$out" .; then \
			status=1; \
		fi; \
	done; \
	if [ "$$status" -ne 0 ]; then exit "$$status"; fi; \
	if [ -n "$(BINARY_SHA256_MANIFEST)" ]; then \
		: > "$(BINARY_SHA256_MANIFEST)" || exit 1; \
		for p in $(RELEASE_PLATFORMS); do \
			ext=""; \
			case $$p in windows/*) ext=.exe ;; esac; \
			relative="$${p%/*}_$${p#*/}/terraform-provider-$(PROVIDER_NAME)_v$(VERSION)$$ext"; \
			( cd "$(DIST)" && sha256sum "$$relative" ) >> "$(BINARY_SHA256_MANIFEST)" || exit 1; \
		done; \
	fi

.PHONY: vulncheck-binary
vulncheck-binary: ## Known vulnerabilities linked into release binaries, or into DIST=<dir>
	# Binary mode reads the symbols and resolved modules in the built provider.
	# DIST skips the builds and scans the binaries already under that directory.
	# security-exceptions-check validates early adoption of fixed versions.
	# Its entries don't suppress findings in source mode or binary mode.
	@work=$$(mktemp -d "$${TMPDIR:-/tmp}/vulncheck-binary.XXXXXX") || exit 1; \
	trap 'rm -rf "$$work"' EXIT HUP INT TERM; \
	status=0; \
	if [ -n "$(DIST)" ] && [ -n "$(BINARY_SHA256_MANIFEST)" ]; then \
		echo "vulncheck-binary: BINARY_SHA256_MANIFEST needs a fresh build, not DIST" >&2; \
		exit 1; \
	fi; \
	if [ -n "$(DIST)" ]; then \
		dir="$(DIST)"; \
	else \
		dir="$$work/dist"; \
		$(MAKE) --no-print-directory build-release-binaries DIST="$$dir" || exit 1; \
	fi; \
	if [ ! -d "$$dir" ]; then \
		echo "vulncheck-binary: no such directory: $$dir" >&2; \
		exit 1; \
	fi; \
	if ! find "$$dir" -type f \( \
		-name 'terraform-provider-$(PROVIDER_NAME)_v*' -o \
		-name 'terraform-provider-$(PROVIDER_NAME)' -o \
		-name 'terraform-provider-$(PROVIDER_NAME).exe' \) -print > "$$work/binaries"; then \
		echo "vulncheck-binary: couldn't list provider binaries under $$dir" >&2; \
		exit 1; \
	fi; \
	if [ ! -s "$$work/binaries" ]; then \
		echo "vulncheck-binary: no provider binaries under $$dir" >&2; \
		exit 1; \
	fi; \
	while IFS= read -r binary; do \
		echo "govulncheck binary $$binary"; \
		if ! go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) -db "$(GOVULNCHECK_DB)" -mode binary "$$binary"; then \
			echo "vulncheck-binary: $$binary failed" >&2; \
			status=1; \
		fi; \
	done < "$$work/binaries"; \
	exit $$status

BENCH_SIZES       ?= 10,100,500,1000
BENCH_PARALLELISM ?= 10,4,32
BENCH_LATENCY     ?= 3ms
BENCH_BUDGET      ?=
.PHONY: bench
bench: ## Time plan, refresh and apply at 10 to 1000 resources against the fake. BENCH_BUDGET=<file> gates
	go run ./internal/tools/bench -sizes "$(BENCH_SIZES)" -parallelism "$(BENCH_PARALLELISM)" \
		-latency "$(BENCH_LATENCY)" -terraform "$(TF_BIN)" -out .bench \
		$(if $(BENCH_BUDGET),-budget "$(BENCH_BUDGET)")

.PHONY: actionlint
actionlint: ## Lint the GitHub workflows: expression injection, types, and shellcheck on run blocks
	# It runs shellcheck over each run block when shellcheck is on PATH, as it
	# is on the CI image. Without it, the workflow checks still run and the
	# shell ones are skipped.
	# Remove the ignore and the second pass when an actionlint release supports $$/ (rhysd/actionlint#711).
	go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION) -ignore '^reusable workflow call "\$$/\.github/workflows/ci\.yml" at "uses" is not following the format "owner/repo/path/to/workflow\.yml@ref" nor "\./path/to/workflow\.yml"\. see https://docs\.github\.com/en/actions/learn-github-actions/reusing-workflows for more details$$'
	# Lint the caller with the spelling actionlint understands so it also
	# checks input expression types against ci.yml and resolves its outputs.
	sed 's|^    uses: [$$]/\.github/workflows/ci\.yml$$|    uses: ./.github/workflows/ci.yml|' .github/workflows/release-dispatch.yml | \
		go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION) -stdin-filename .github/workflows/release-dispatch.yml -

.PHONY: zizmor
zizmor: ## Audit the workflows and dependabot.yml with the locked zizmor build (requires Rustup or the pinned Rust toolchain)
	# actionlint covers syntax, expressions and shell, and zizmor the security
	# patterns, including the hash-pin policy in .github/zizmor.yml.
	go run ./internal/tools/repoaudit workflows

.PHONY: zizmor-clean
zizmor-clean: ## Remove saved zizmor builds from the user cache or ZIZMOR_CACHE_DIR and keep the shared Cargo home
	go run ./internal/tools/repoaudit zizmor-clean

.PHONY: zizmor-test
zizmor-test: ## Prove zizmor fails on a planted expression, tag pin and kept token, and on an unparseable workflow
	REPOCHECK_RELEASE_TOOLS=1 go test ./internal/repocheck -count=1 -timeout 30m -run '^TestReleaseWorkflowAudit$$'

.PHONY: build
build: ## Compile the provider binary
	go build $(LDFLAGS) -o $(BINARY) .

# Release platforms from .goreleaser.yaml, shared by cross-build and vulncheck.
# TestReleasePlatformsAgree fails if this list differs from the release config.
RELEASE_PLATFORMS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64

.PHONY: cross-build
cross-build: ## Compile for every release platform without building archives
	@for p in $(RELEASE_PLATFORMS); do \
		echo "go build $$p"; \
		CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} go build -o /dev/null . || exit 1; \
	done

.PHONY: install
install: build ## Install into the local plugin mirror for dev_overrides
	mkdir -p ~/.terraform.d/plugins/$(REGISTRY)/$(NAMESPACE)/$(PROVIDER_NAME)/$(VERSION)/$(OS_ARCH)
	mv $(BINARY) ~/.terraform.d/plugins/$(REGISTRY)/$(NAMESPACE)/$(PROVIDER_NAME)/$(VERSION)/$(OS_ARCH)

TEST_PACKAGES ?= ./...

# Many tests wait on timers, so run more of them at once than there are cores.
.PHONY: test
test: ## Unit tests
	go test -tags=testmatrix -race -count=1 -parallel 16 -timeout 25m $(TEST_PACKAGES)

.PHONY: test-case-tables
test-case-tables: ## Run the ownership table and the recovery cases without the race detector
	@output=$$(go test -p 3 -parallel 4 -tags=testmatrix -race=false -count=1 -timeout 15m -v -run '^(TestOwnershipTable|TestRecoveryWithChangedConfiguration)$$' ./internal/provider/ 2>&1); \
	status=$$?; \
	if [ "$$status" -ne 0 ]; then printf '%s\n' "$$output"; exit "$$status"; fi; \
	for name in TestOwnershipTable TestRecoveryWithChangedConfiguration; do \
		if ! printf '%s\n' "$$output" | grep "^--- PASS: $$name ("; then \
			printf '%s\n' "$$output" "test-case-tables: $$name did not pass" >&2; \
			exit 1; \
		fi; \
	done

.PHONY: test-unit test-linear test-fake-lifecycle test-fake-pipeline test-fake-drift test-fake-configuration
.PHONY: test-fake-walkthrough test-fake-walkthrough-api test-fake-plan-quality test-fake-upgrade test-fake-cbd-recovery
.PHONY: test-kind-stack test-kind-verify test-kind-upgrade test-kind-pipeline test-kind-release test-hardware-release

test-unit: ## Run Go unit tests with the race detector
	@$(MAKE) --no-print-directory test TF_ACC= ACC_REAL_CONFIRM= K0RDENT_LINEAR_TIMING=

test-linear: ## Run diagnostic growth tests without the race detector
	K0RDENT_LINEAR_TIMING=1 go test -count=1 -run Linear ./internal/k0rdent/

test-fake-lifecycle: ## Exercise resource lifecycles against the local fake
	@$(MAKE) --no-print-directory testacc ACC_REAL_CONFIRM=

test-fake-pipeline: ## Exercise interrupted pipeline operations against the local fake
	@$(MAKE) --no-print-directory testacc-pipeline ACC_REAL_CONFIRM=

test-fake-drift: ## Check that applied resources plan and refresh without changes
	@$(MAKE) --no-print-directory drift ACC_REAL_CONFIRM=

test-fake-configuration: ## Test authentication and configuration with the local fake
	@$(MAKE) --no-print-directory plan-fake ACC_REAL_CONFIRM=

test-fake-walkthrough: ## Run the Terraform walkthrough against the local fake
	@$(MAKE) --no-print-directory walkthrough-test ACC_REAL_CONFIRM=

test-fake-walkthrough-api: ## Run the API walkthrough against the local fake
	@$(MAKE) --no-print-directory walkthrough-api-test ACC_REAL_CONFIRM=

test-fake-plan-quality: ## Check clean replans and in-place metadata changes
	@$(MAKE) --no-print-directory plan-quality ACC_REAL_CONFIRM=

test-fake-upgrade: ## Replan prior-release state against the local fake
	@$(MAKE) --no-print-directory upgrade-test ACC_REAL_CONFIRM= UPGRADE_REAL=

# CI's feedback on the release's CBD recovery cases. The release dispatcher
# runs the same cases itself with go test. A cluster or network with a
# fixed create_token is replaced unchanged under create_before_destroy, and a
# failing dependent or one SIGINT stops that apply after the create. The next
# apply must send the object no DELETE, keep its UID and warn that the
# replacement adopted it. A -run that matches no test passes, so the target
# also counts the passing cases.
CBD_RECOVERY_RUN   := ^TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject$$/^(cluster|network)$$/^fixed-token$$/^(dependent-fails|sigint|interrupted-claim)$$
CBD_RECOVERY_CASES := 5
test-fake-cbd-recovery: ## A stopped create_before_destroy replacement with a fixed create_token keeps its object. TF_BIN=tofu for OpenTofu
	@tf="$$(command -v $(TF_BIN))" || { echo "test-fake-cbd-recovery: $(TF_BIN) is not on PATH" >&2; exit 1; }; \
	echo "test-fake-cbd-recovery: $$("$$tf" version | head -1) at $$tf"; \
	work=$$(mktemp -d "$${TMPDIR:-/tmp}/cbd-recovery.XXXXXX") || exit 1; \
	trap 'rm -rf "$$work"' EXIT HUP INT TERM; \
	{ ACC_REAL_CONFIRM= TF_ACC=1 TF_ACC_TERRAFORM_PATH="$$tf" go test ./internal/acceptance/ -tags=testmatrix $(TESTACC_FLAGS) -v -run '$(CBD_RECOVERY_RUN)'; \
	  echo $$? > "$$work/status"; } 2>&1 | tee "$$work/log"; \
	[ "$$(cat "$$work/status")" = 0 ] || exit 1; \
	go run ./internal/tools/release/cbdgate "$$work/log" || exit 1; \
	passed=$$(grep -cE -- '--- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/[^/ ]+/fixed-token/[^/ ]+ ' "$$work/log"); \
	if [ "$$passed" != $(CBD_RECOVERY_CASES) ]; then \
		echo "test-fake-cbd-recovery: $$passed cases passed, want $(CBD_RECOVERY_CASES)" >&2; \
		exit 1; \
	fi; \
	echo "test-fake-cbd-recovery: $$passed of $(CBD_RECOVERY_CASES) cases passed"

test-kind-stack: real-api-stack ## Set up the local kind stack and its mock API

test-kind-verify: real-api-check ## Compare the fake and local kind API, then exercise the walkthroughs

test-kind-upgrade: ## Replan prior-release state against the local kind API
	$(REALAPI) stack-check
	@$(MAKE) --no-print-directory upgrade-test-real

test-kind-pipeline: ## Exercise the pipeline suite against the local kind API
	$(REALAPI) stack-check
	@$(MAKE) --no-print-directory testacc-kind RUN='$(if $(RUN),$(RUN),^TestAccPipeline)' ACC_REAL_TOKEN_SCOPE_USE_ORG=1 "ACC_REAL_GAPS=$$REAL_API_WALKTHROUGH_GAPS"

test-kind-release: ## Verify the release candidate against kind under every required CLI
	GOTOOLCHAIN=go$(RELEASE_GO_VERSION) go run ./internal/tools/release kind

test-hardware-release: ## Run the required hardware tests and write their release proof. EXTRA_CLI_TESTS=1 adds the other CLI versions
	GOTOOLCHAIN=go$(RELEASE_GO_VERSION) go run ./internal/tools/release hardware

# The acceptance suite, the same command locally and in CI. TESTACC_FLAGS is
# every go test flag it takes, for make drift too. RUN=<regexp> runs only the
# tests it matches.
#
# A whole Terraform run records which tests exercise each schema cell.
# PRs check gaps in the fresh observations. Release CI and PRs targeting
# release branches also check the canonical record and page, which make
# testing-matrix refreshes.
#
# A TF_BIN that isn't on PATH fails here, because an empty
# TF_ACC_TERRAFORM_PATH would quietly run terraform instead.
# TESTACC_PARALLEL is how many tests run at once. Most of a test's time is
# spent waiting on the fake, so it's set above the core count.
TESTACC_SHARD ?=
TESTACC_FLAGS := -count=1 -timeout $(if $(TESTACC_SHARD),25m,75m) -parallel $(TESTACC_PARALLEL)
RUN           :=
MATRIX_RECORD := $(CURDIR)/.testing-matrix/record.jsonl
CANONICAL_MATRIX_RECORD := $(CURDIR)/ci/testing-matrix-record.jsonl
ATTRIBUTE_RECORD := $(CURDIR)/.testing-matrix/attributes.tsv
MATRIX_FLAGS = -args -matrix-record="$(MATRIX_RECORD)" $(if $(filter 1,$(TESTACC_ATTRIBUTE_RECORD)),-attribute-record="$(ATTRIBUTE_RECORD)")
MATRIX_CHECK = go test ./internal/repocheck/ -count=1 -run '^TestTheTestingMatrixIsCurrent$$' -args -matrix-record="$(1)" $(if $(2),-canonical-matrix-record="$(2)")
MATRIX_VERIFY_CHECK = $(if $(filter 1,$(MATRIX_VERIFY))$(MATRIX_UPDATE),$(call MATRIX_CHECK,$(MATRIX_RECORD),$(CANONICAL_MATRIX_RECORD)) $(MATRIX_UPDATE),$(call MATRIX_CHECK,$(MATRIX_RECORD)) -matrix-gaps-only)
MATRIX_OFF     = $(if $(filter tofu,$(notdir $(TF_BIN))),OpenTofu skips some tests,$(if $(RUN)$(filter -run -run=% -skip -skip=%,$(TESTACC_FLAGS)),only some tests ran))

# Holds the model of Terraform that the ownership table runs on to the CLI.
OWNERSHIP_CELLS = TF_ACC=1 TF_ACC_TERRAFORM_PATH="$$tf" go test ./internal/provider/ -count=1 -timeout 10m -run '^TestAccOwnership_'

.PHONY: testacc
testacc: ## Acceptance tests against the local fake, and check coverage gaps. RUN=<regexp> for some, TF_BIN=tofu for OpenTofu
ifeq ($(TESTACC_HCL),1)
	@$(MAKE) --no-print-directory testacc-hcl
else ifneq ($(TESTACC_SHARD),)
	@tf="$$(command -v $(TF_BIN))" || { echo "testacc: $(TF_BIN) is not on PATH" >&2; exit 1; }; \
	echo "testacc: $$("$$tf" version | head -1) at $$tf (shard $(TESTACC_SHARD))"; \
	mkdir -p "$(dir $(MATRIX_RECORD))" && \
	$(if $(filter 1-terraform,$(TESTACC_SHARD)-$(notdir $(TF_BIN))),$(OWNERSHIP_CELLS) &&) \
	TF_ACC=1 TF_ACC_TERRAFORM_PATH="$$tf" python3 ci/acceptance-shards.py run "$(TESTACC_SHARD)" $(TESTACC_FLAGS) $(MATRIX_FLAGS)
else
	@tf="$$(command -v $(TF_BIN))" || { echo "testacc: $(TF_BIN) is not on PATH" >&2; exit 1; }; \
	echo "testacc: $$("$$tf" version | head -1) at $$tf"; \
	mkdir -p "$(dir $(MATRIX_RECORD))"; \
	$(if $(MATRIX_OFF),,$(OWNERSHIP_CELLS) &&) \
	TF_ACC=1 TF_ACC_TERRAFORM_PATH="$$tf" go test ./internal/acceptance/ -tags=testmatrix $(TESTACC_FLAGS) $(if $(RUN),-run '$(RUN)') $(if $(MATRIX_OFF),,$(MATRIX_FLAGS))
	$(if $(MATRIX_OFF),@echo "testacc: coverage gaps not checked: $(MATRIX_OFF)",$(MATRIX_VERIFY_CHECK))
endif

.PHONY: testacc-shards-check
testacc-shards-check:
	python3 ci/acceptance-shards.py merge "$(TF_BIN)" "$(TESTACC_VERSION)" "$(TESTACC_ATTRIBUTE_RECORD)"
	$(if $(filter terraform,$(TF_BIN)),$(MATRIX_VERIFY_CHECK))
	$(if $(filter 1,$(TESTACC_ATTRIBUTE_RECORD)),go run ./internal/tools/attributeproof)

.PHONY: testacc-hcl
testacc-hcl: ## Check the HCL fixtures rendered by the Terraform fake acceptance suite
	go run ./internal/tools/repoaudit test-hcl "$(TF_BIN)"

# The acceptance suite against a real API instead of the fake. It creates and
# deletes real objects, so ACC_REAL_CONFIRM has to name the endpoint's host.
# internal/acceptance/realapi_test.go says what else it reads, and which tests
# skip. It neither records nor checks the testing matrix, which is the fake's.
# The API allows a credential ten mints a minute and every Terraform command
# spends one, so running more at once only queues them.
TESTACC_REAL_PARALLEL ?= 4
TESTACC_REAL_TIMEOUT ?= 6h

.PHONY: testacc-real testacc-kind
testacc-real: ## Acceptance tests against a real API. CREATES REAL RESOURCES. Needs ACC_REAL_CONFIRM=<endpoint host>, ACC_REAL_CLUSTER_TYPE and ACC_REAL_WORKER_POOL, RUN=<regexp> for some
testacc-kind: ## Acceptance tests against a local kind API, including failed-create recovery
testacc-real testacc-kind:
	@test -n "$(ACC_REAL_CONFIRM)" || { echo "$@: set ACC_REAL_CONFIRM to the endpoint's host" >&2; exit 2; }
	$(if $(filter testacc-kind,$@),go run ./internal/tools/release kind-pipeline-check)
	@tf="$$(command -v $(TF_BIN))" || { echo "$@: $(TF_BIN) is not on PATH" >&2; exit 1; }; \
	TF_ACC=1 TF_ACC_TERRAFORM_PATH="$$tf" go test ./internal/acceptance/ -tags=testmatrix -count=1 -timeout $(TESTACC_REAL_TIMEOUT) -parallel $(TESTACC_REAL_PARALLEL) -v $(if $(filter testacc-real,$@),-skip '^TestAccPipeline_CreateFails\z') $(if $(RUN),-run '$(RUN)')

.PHONY: testacc-pipeline
testacc-pipeline: ## Pipeline acceptance tests against the local fake. RUN=<regexp> narrows them, TF_BIN=tofu selects OpenTofu
	@$(MAKE) --no-print-directory testacc RUN='$(if $(RUN),$(RUN),^TestAccPipeline)'

.PHONY: testacc-pipeline-real
testacc-pipeline-real: ## Pipeline acceptance tests against a real API. CREATES REAL RESOURCES. Needs the same environment as testacc-real
	@$(MAKE) --no-print-directory testacc-real RUN='$(if $(RUN),$(RUN),^TestAccPipeline)'

.PHONY: testing-matrix
testing-matrix: ## make testacc, rewriting the canonical matrix record and docs page instead of checking them
	@$(MAKE) --no-print-directory testacc TF_BIN=terraform MATRIX_UPDATE=-update-matrix

.PHONY: testing-matrix-check
testing-matrix-check: ## Verify the testing matrix page against the release record
	$(call MATRIX_CHECK,$(CANONICAL_MATRIX_RECORD))

.PHONY: testing-matrix-page
testing-matrix-page: ## Rewrite docs/testing-matrix.md from ci/testing-matrix-record.jsonl
	$(call MATRIX_CHECK,$(CANONICAL_MATRIX_RECORD)) -update-matrix

# The perpetual-diff check on its own, so the nightly can name it when it
# fails: every managed resource applied, then planned, refreshed and planned
# again, against a fake that varies what the platform varies between reads.
# `make testacc` runs it too.
.PHONY: drift
drift: ## The perpetual-diff check alone: every resource, plan and refresh against a fake that moves what the platform moves
	@tf="$$(command -v "$(TF_BIN)")" || { echo "$@: $(TF_BIN) is not on PATH" >&2; exit 1; }; \
	TF_ACC=1 TF_ACC_TERRAFORM_PATH="$$tf" go test ./internal/acceptance/ -tags=testmatrix $(TESTACC_FLAGS) -v \
		-run '^(TestAccPlan_PerpetualDiff|TestPerpetualDiffCoversEveryResource)$$'

# A real API sweep needs HARDWARE_SWEEP_NAMES and HARDWARE_SWEEP_RUN from the run it cleans up.
# Only a loopback API is swept by the acc- prefix.
SWEEP_REGION ?=
.PHONY: sweep
SWEEP_TIMEOUT ?= 60m
sweep: ## Sweep with SWEEP_REGION and SWEEP_CONFIRM=<endpoint host>, by acc- prefix only on loopback. A real API needs the run's HARDWARE_SWEEP_NAMES and HARDWARE_SWEEP_RUN.
	@test -n "$(SWEEP_REGION)" || { echo "make sweep needs SWEEP_REGION, the region (or comma-separated regions) to sweep"; exit 2; }
	HARDWARE_SWEEP_SNAPSHOT='$(SWEEP_SNAPSHOT)' go test ./internal/acceptance/ -tags=testmatrix -count=1 -timeout $(SWEEP_TIMEOUT) -run '^$$' -v -sweep="$(SWEEP_REGION)"

.PHONY: vet
vet: ## go vet
	go vet -tags=testmatrix ./...

.PHONY: demo
demo: ## The whole provider working end to end against a local fake. Needs nothing secret
	go run ./internal/tools/demo

.PHONY: demo-up
demo-up: ## Start the fake and build the provider, then leave both up for hand-editing
	go run ./internal/tools/demo up

.PHONY: demo-down
demo-down: ## Stop a fake left running by demo-up
	go run ./internal/tools/demo down

.PHONY: demo-env
demo-env: ## Print the exports a new shell needs to drive examples/demo by hand
	@go run ./internal/tools/demo env

.PHONY: demo-session
demo-session: ## Keep a fake and interactive shell together for tool runners
	go run ./internal/tools/demo session

# The tests that follow a page or a promise against the fake, each in its own
# CI job. AGAINST_FAKE=1 turns them on, so make testacc leaves them out, and -v
# shows each step as it runs.
AGAINST_FAKE = AGAINST_FAKE=1 $(MAKE) --no-print-directory testacc TESTACC_FLAGS='$(TESTACC_FLAGS) -v' RUN=

.PHONY: plan-fake
plan-fake: ## The configuration-layer harness: authentication and error paths only
	$(AGAINST_FAKE)'^TestAccProviderConfig_ConfiguredScopeAndCredentials$$$$'

.PHONY: walkthrough-test
walkthrough-test: ## Run the hardware walkthrough and GPU cluster example against the fake
	$(AGAINST_FAKE)'^(TestAccWalkthrough_ApplyAndDestroy|TestAccGPUCluster_Example|TestAccGPUCluster_DestroyWithUnavailableCatalog|TestAccNetwork_PublishedSubnetDataSource|TestAccNetworkingDataSources_PublishedVPCDefaultGroup|TestAccNetwork_PublishedSingleHostSubnet)$$$$'

# Each walkthrough directory against the fake: a refresh-only plan after the
# apply finds nothing and metadata changes retain known values.
.PHONY: plan-quality
plan-quality: ## Check clean replans and in-place metadata changes in the walkthroughs
	$(AGAINST_FAKE)'^TestAccPlan_Quality$$$$'

.PHONY: walkthrough-api-test
walkthrough-api-test: ## Follow docs/guides/walkthrough-api.md against the fake, from the commands the page shows
	TF_ACC=1 AGAINST_FAKE=1 WALKTHROUGH_API_ONLY=1 go test ./internal/acceptance/ -tags=testmatrix $(TESTACC_FLAGS) -v -run '^TestAccWalkthrough_PublicAPIRequests$$'

# State the previous release wrote has to plan empty under this build, under
# each CLI in UPGRADE_CLIS. It downloads the previous release, which is why
# make testacc leaves it off, and reads its walkthrough from its git tag.
# PREVIOUS, DIRS, UPGRADE_EXCEPT and UPGRADE_KEEP are TESTING.md's. UPGRADE_KEEP
# runs go test -v, so the kept directories it names are shown. UPGRADE_RUN names
# the one test to run.
UPGRADE_CLIS ?= terraform tofu
upgrade_cases := TestAccPipeline_UpgradeFromPreviousRelease|TestAccPipeline_ScaleAClusterFromThePreviousRelease
ifneq ($(UPGRADE_REAL),1)
upgrade_cases := $(upgrade_cases)|TestAccCluster_UpgradeFromV010KeepsPoolMetadataWithoutRefresh|TestAccCluster_UpgradeFromV010AddsAnExistingPoolWithoutRefresh|TestAccCluster_UpgradeFromV010AfterExternalAdvance|TestAccKubeconfig_UpgradeMetadata|TestAccOldCluster_AFailedCheckHidesNoOther|TestAccRowWithoutUID_FromTheReleaseWarnsOfAnotherObject|TestAccCluster_UpgradeFromV010KeepsADoubtfulCreate|TestAccCluster_UpgradeFromV010StillReplaces|TestAccCluster_UpgradeFromV010LeavesAnotherClusterAlone|TestAccCluster_UpgradeFromV010WithoutAnAnswerDeletesNothing|TestAccNetwork_EVPNDHCPUpgradeFromV010|TestAccNetwork_PublishedInfiniBandRollbackToV010
upgrade_cases := $(upgrade_cases)|TestAccPlanKnown_PreviousRelease
endif
.PHONY: upgrade-test
upgrade-test: ## State from the previous release plans empty under this build, under terraform and tofu
	@if [ -z "$(strip $(UPGRADE_CLIS))" ]; then echo "upgrade-test: UPGRADE_CLIS is empty" >&2; exit 1; fi
	@for cli in $(UPGRADE_CLIS); do \
	  PREVIOUS='$(PREVIOUS)' DIRS='$(DIRS)' UPGRADE_EXCEPT='$(UPGRADE_EXCEPT)' UPGRADE_ONE_FULL='$(UPGRADE_ONE_FULL)' UPGRADE_KEEP='$(UPGRADE_KEEP)' $(MAKE) --no-print-directory testacc \
	    ACC_REAL_CONFIRM= TESTACC_HCL=0 UPGRADE_TEST=1 RUN='^($(or $(UPGRADE_RUN),$(upgrade_cases)))$$$$' TF_BIN=$$cli $(if $(UPGRADE_KEEP),TESTACC_FLAGS='$(TESTACC_FLAGS) -v') || exit 1; \
	done

# The same run against an endpoint that already exists: the kind stack make
# real-api-stack writes the env file for, or a landscape with hardware that
# UPGRADE_REAL_CONFIRM names. Refuses an endpoint off this machine without
# the confirm.
.PHONY: upgrade-test-real
upgrade-test-real: ## The same, against the kind stack's env file or a confirmed landscape
	@$(REALAPI) api-version
	@$(if $(filter-out 1,$(UPGRADE_REAL)),$(error upgrade-test-real requires UPGRADE_REAL=1))
	$(MAKE) --no-print-directory upgrade-test UPGRADE_REAL=1 \
		TESTACC_FLAGS='-count=1 -timeout $(TESTACC_REAL_TIMEOUT) -parallel $(TESTACC_REAL_PARALLEL)'

.PHONY: doctor
doctor: ## Check this machine can run the tests, before anything long fails halfway
	@command -v go >/dev/null 2>&1 || { echo "   MISS go is not on PATH. Install Go $(MODULE_GO_VERSION) or newer: https://go.dev/doc/install"; exit 1; }
	@go list -m >/dev/null || { echo "   MISS go cannot load this module. Install Go $(MODULE_GO_VERSION) or newer: https://go.dev/doc/install"; exit 1; }
	@go run ./internal/tools/doctor

# The runs that need a real k0rdent API, in internal/realapi, configured
# entirely from the K0RDENT_* environment. TESTING.md has what each reads.
# `live-preflight` is read-only and safe anywhere; `real-api-check` creates
# real resources on a local kind stack only, and writes ci/real-api/record.json,
# which CI holds every pull request to.
REALAPI := go run ./internal/tools/realapi

.PHONY: real-api-check
real-api-check: ## On a local kind stack: fake drift, then make live. Writes the record CI checks
	go run ./internal/tools/release kind-api-check

# `real-api-stack` builds that kind stack from the platform API's source, at
# REAL_API_SOURCE, and writes the env file real-api-check sources.
.PHONY: real-api-stack
real-api-stack: ## Build or refresh the local kind stack real-api-check runs against. Needs REAL_API_SOURCE
	REAL_API_STACK=1 go test ./internal/realapi/ -count=1 -timeout 60m -run '^TestRealAPIStack$$' -v

# `real-api-check-hardware` creates real clusters and hosts on a landscape with
# hardware, for hours, and writes ci/real-api/hardware-record.json.
.PHONY: real-api-check-hardware
real-api-check-hardware: ## On a landscape with hardware: what kind can't run, against the fake and the landscape
	$(REALAPI) hardware

# RUN_ID=rapi-hw-<number> judges one run. Without it, every run in the hardware
# record whose comparison hasn't passed.
.PHONY: real-api-fake-drift
real-api-fake-drift: ## Compare a hardware run's saved recording again with this tree's fake and accepted list. Needs no landscape
	$(REALAPI) fake-drift $(RUN_ID)

.PHONY: real-api-check-hardware-test
real-api-check-hardware-test: ## Run hardware mode against a fake standing in for a landscape, then kill one
	@tf="$$(command -v $(TF_BIN))" || { echo "real-api-check-hardware-test: $(TF_BIN) is not on PATH" >&2; exit 1; }; \
	REAL_API_HARDWARE_TEST=1 TF_BIN="$$tf" go test ./internal/realapi/ -count=1 -timeout 28m -run '^TestHardwareAgainstAStandIn$$' -v

.PHONY: real-api-record-check
real-api-record-check: ## Fail unless ci/real-api/record.json covers this tree's fake and API version
	$(REALAPI) verify

.PHONY: real-api-record-kind-release-check
real-api-record-kind-release-check: ## Verify all required kind evidence for the exact source tree
	$(REALAPI) verify-kind-release

.PHONY: real-api-record-release-check
real-api-record-release-check: ## Verify kind and hardware coverage for the exact source tree
	$(REALAPI) verify-release

.PHONY: real-api-check-test
real-api-check-test: ## Prove the real-API checks refuse what they should: the record, the stack, hardware mode, make live and make live-storage
	go test ./internal/realapi/ -count=1

# `live` creates real resources and requires LIVE_CONFIRM=<endpoint host>.
.PHONY: live-preflight
live-preflight: ## Read-only check against a real API: mint, list regions, list cluster types, plan
	$(REALAPI) live preflight

.PHONY: live
live: ## The full lifecycle against a real API. Creates real resources. Needs LIVE_CONFIRM
	$(REALAPI) live run

# A volume claim binds through a cluster's own storage class, reached through
# the kubeconfig the provider hands over. It needs a real deployment, since a
# MOCK_MODE kind stack has no cluster behind its kubeconfig.
# The validate target needs no endpoint, only the registry for the kubernetes
# provider.
.PHONY: live-storage
live-storage: ## A claim binds through the handed-over kubeconfig on a real deployment. Creates real resources. Needs LIVE_CONFIRM
	$(REALAPI) storage run

.PHONY: live-storage-validate
live-storage-validate: ## Init and validate examples/live/storage. Creates nothing
	$(REALAPI) storage validate

.PHONY: doctor-script-test
doctor-script-test: ## Verify doctor rejects golangci-lint v1 and a too-old linter Go
	go test ./internal/tools/doctor/ -count=1

# Batch the tracked sources so their paths fit in the formatter's arguments.
define gofmt-tracked
	files=$$(mktemp) || exit; \
	trap 'rm -f "$$files"' EXIT; \
	git ls-files -z -- '*.go' > "$$files" || exit; \
	if [ -s "$$files" ]; then xargs -0 gofmt $(1) -- < "$$files"; fi
endef

.PHONY: fmt
fmt: ## Format Go sources and Terraform examples
	@$(call gofmt-tracked,-w)
	terraform fmt -recursive examples

.PHONY: examples-fmt-check
examples-fmt-check: ## Check Terraform formatting throughout examples
	terraform fmt -check -recursive examples

.PHONY: fmt-check
fmt-check: ## Fail when sources are unformatted
	@unformatted=$$($(call gofmt-tracked,-l)) || exit; \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt needed:"; echo "$$unformatted"; exit 1; \
	fi

.PHONY: sdk-godoc-check
sdk-godoc-check: ## Require complete SDK Godoc coverage
	go run ./internal/tools/commentratchet -sdk-godoc

.PHONY: lint
lint: ## golangci-lint
	golangci-lint run ./...

.PHONY: nolint-check
nolint-check: ## Check Go lint reasons and the native gosec exception budget
	go run ./internal/tools/lintsuppressions

# Accept an unpacked source directory or a revision for the base.
define with-base
	set -eu; \
	base="$${$(1):?Set $(1) to a Git revision or unpacked source directory}"; \
	if [ ! -d "$$base" ]; then \
		revision=$$(git rev-parse --verify --end-of-options "$$base^{commit}"); \
		tmp="$${TMPDIR:-/tmp}"; \
		base=$$(mktemp -d "$${tmp%/}/quality-base.XXXXXX"); \
		trap 'rm -rf "$$base"' EXIT; \
		git archive "$$revision" | tar -x -C "$$base"; \
	fi; \
	$(2) "$$base"
endef

.PHONY: gosec-check
gosec-check: ## Reject new native gosec findings, including AIX release code, against GOSEC_BASE
	@$(call with-base,GOSEC_BASE,go run ./internal/tools/repoaudit gosec)

.PHONY: complexity-check
complexity-check: ## Reject newly complex Go functions against COMPLEXITY_BASE
	@$(call with-base,COMPLEXITY_BASE,go run ./internal/tools/measure -complexity-base)

.PHONY: provider-file-size-check
provider-file-size-check: ## Reject handwritten provider Go files over 500 code lines
	@go run ./internal/tools/measure -provider-file-size

.PHONY: test-provider-gosec
test-provider-gosec: ## Require zero unsuppressed gosec findings in the provider and print suppression reasons
	go run ./internal/tools/repoaudit provider-gosec

.PHONY: measure
measure: ## Measure each product for manual comparison
	@GOTOOLCHAIN=go$(MODULE_GO_VERSION) go run ./internal/tools/measure

.PHONY: deadcode
deadcode: ## Fail on a function the provider binary never reaches that ci/deadcode-kept.tsv doesn't list
	go test ./internal/repocheck/ -count=1 -run '^TestNoUnlistedDeadCode$$'

$(TFPROVIDERLINT):
	mkdir -p "$(TOOLS_BIN)"
	GOTOOLCHAIN=go$(MODULE_GO_VERSION) GOBIN="$(TOOLS_BIN)" go install github.com/bflad/tfproviderlint/cmd/tfproviderlint@$(TFPROVIDERLINT_VERSION)

export PROVIDER_LINT_BASE ?= HEAD

.PHONY: provider-lint
provider-lint: $(TFPROVIDERLINT) ## Run the pinned Terraform provider analyzer
	@$(call with-base,PROVIDER_LINT_BASE,go run ./internal/tools/repoaudit provider-lint "$(TFPROVIDERLINT)")

$(TFLINT):
	mkdir -p "$(TOOLS_BIN)"
	GOTOOLCHAIN=go$(MODULE_GO_VERSION) GOBIN="$(TOOLS_BIN)" go install github.com/terraform-linters/tflint@$(TFLINT_VERSION)

$(TERRAFMT):
	mkdir -p "$(TOOLS_BIN)"
	GOTOOLCHAIN=go$(MODULE_GO_VERSION) GOBIN="$(TOOLS_BIN)" go install github.com/katbyte/terrafmt@$(TERRAFMT_VERSION)

.PHONY: test-hcl-ratchet
test-hcl-ratchet: $(TERRAFMT) ## Check static Terraform fixtures in Go source
	GOTOOLCHAIN=go$(MODULE_GO_VERSION) go run ./internal/tools/repoaudit test-hcl-static "$(TERRAFMT)"
	GOTOOLCHAIN=go$(MODULE_GO_VERSION) go test ./internal/repocheck -count=1 -run '^TestComposedHCLFixturesAreFormatted$$'

.PHONY: examples-python-check
examples-python-check: ## Reject Python files and interpreter calls in examples
	go test ./internal/repocheck -count=1 -run '^TestExamplesDoNotRunPython$$'

export EXAMPLES_BASE ?= HEAD

.PHONY: examples-lint
examples-lint: $(TFLINT) ## Lint the complete examples tree with pinned TFLint
	@$(call with-base,EXAMPLES_BASE,go run ./internal/tools/repoaudit examples-lint "$(TFLINT)")

.PHONY: lint-install
lint-install: ## Install the pinned golangci-lint, built with this module's Go version
	GOTOOLCHAIN=$(GOLANGCI_LINT_GOTOOLCHAIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

.PHONY: tools
tools: $(GORELEASER) $(TFPLUGINDOCS) ## Install pinned release and docs tools

# Built with the release Go: the pinned goreleaser needs a newer Go than
# go.mod's floor, and the version scripts/run-goreleaser.sh runs is the one to
# have. No cgo, as goreleaser's own builds have none, so it links without a
# C toolchain.
$(GORELEASER):
	mkdir -p $(TOOLS_BIN)
	CGO_ENABLED=0 GOTOOLCHAIN=go$(RELEASE_GO_VERSION) GOBIN="$(TOOLS_BIN)" go install github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION)

$(TFPLUGINDOCS):
	mkdir -p $(TOOLS_BIN)
	GOBIN="$(TOOLS_BIN)" go install github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs@$(TFPLUGINDOCS_VERSION)

.PHONY: docs
docs: $(TFPLUGINDOCS) ## Generate committed provider registry documentation
	TF_BIN="$(TF_BIN)" TF_REGISTRY_HOST="$(TF_REGISTRY_HOST)" \
		PROVIDER_NAME="$(PROVIDER_NAME)" ./scripts/generate-provider-docs.sh "$(TFPLUGINDOCS)"

.PHONY: hygiene
hygiene: ## Refuse a tree that has grown a cache, an archive or a build output
	go test ./internal/repocheck/ -count=1 -v -run '^TestTheTreeHasNotGrown$$'

.PHONY: hygiene-staged
hygiene-staged: ## Refuse a staged file the per-file rules refuse, before it's committed
	go test ./internal/repocheck/ -count=1 -run '^TestStagedFilesKeepTheFileRules$$' -args -staged="$(or $(STAGED_REPO),$(CURDIR))"

.PHONY: tracked-ignored
tracked-ignored: ## Refuse a tracked file that a .gitignore rule matches
	go test ./internal/repocheck/ -count=1 -run '^TestNoTrackedFileIsIgnored$$'

# The text a public repository mustn't hold, from .github/public-text/. The
# pre-commit hook runs the same two checks on what a commit adds, and the
# commit-msg hook runs the first on its message. `make hooks` sets
# core.hooksPath in the clone's config, so every worktree of the clone
# runs the hooks its own branch carries, and a branch without them runs none.
.PHONY: public-text-check
public-text-check: ## Refuse ticket keys, internal links, people and other text that isn't for a public repo
	go run ./internal/tools/publictext
	go run ./internal/tools/publictext --docs-style $(if $(DOCS_STYLE_BASE),--base "$(DOCS_STYLE_BASE)")

.PHONY: docs-style-baseline
docs-style-baseline: ## Record the current public docs style counts after fixing a finding
	@go run ./internal/tools/publictext --docs-style --counts > .github/public-text/docs-style.tsv.new && mv .github/public-text/docs-style.tsv.new .github/public-text/docs-style.tsv

.PHONY: public-text-test
public-text-test: ## Prove public-text-check fails on a planted hit, passes an allowlisted one and exits non-zero when it can't run
	go test ./internal/tools/publictext/ -count=1

.PHONY: secrets-check
secrets-check: ## Scan the tracked files for secrets with the pinned gitleaks
	go run ./internal/tools/repoaudit secrets

.PHONY: secrets-test
secrets-test: ## Prove secrets-check fails on a planted token and passes the fake's credentials
	REPOCHECK_RELEASE_TOOLS=1 go test ./internal/repocheck -count=1 -run '^Test(ReleaseSecretScan|PreCommitChecksStagedHygiene)$$'

.PHONY: osv-check
osv-check: ## Check dependencies and GitHub Actions with the pinned OSV-Scanner
	go run ./internal/tools/repoaudit osv-scanner

.PHONY: osv-test
osv-test: ## Prove OSV-Scanner rejects the old module and passes the fixed module
	go run ./internal/tools/repoaudit osv-scanner --test

.PHONY: repo-advisories
repo-advisories: ## Check upstream GitHub advisories for direct and tool modules
	go run ./internal/tools/repoaudit repo-advisories

.PHONY: hooks
hooks: ## Opt in to the pre-commit and commit-msg hooks in scripts/hooks for this clone
	git config core.hooksPath scripts/hooks
	@echo "pre-commit and commit-msg hooks on. 'git config --unset core.hooksPath' turns it off."

.PHONY: doc-commands
doc-commands: ## Refuse comments and invalid syntax in Markdown shell blocks. FILES="a.md b.md" for some
	go test ./internal/repocheck/ -count=1 -run '^TestDocShellBlocksPasteIntoZsh$$' $(if $(FILES),-args -doc-files='$(FILES)')

# A lifecycle golden under internal/acceptance/testdata/lifecycle/ changes in a
# commit of its own, never with a Go file that isn't a test. CI checks a pull
# request's commits. Locally it checks the commits since origin/main.
export GOLDEN_BASE ?= origin/main

.PHONY: golden-commits-check
golden-commits-check: ## Refuse a commit that changes a lifecycle golden with a non-test Go file. GOLDEN_RANGE=<base>..<head>, or the commits since GOLDEN_BASE
	@range="$(GOLDEN_RANGE)"; \
	if [ -z "$$range" ]; then \
		base="$$(git merge-base -- HEAD "$$GOLDEN_BASE")" || { \
			printf 'golden commits: HEAD has no common ancestor with %s. The base may be missing from this clone.\n' "$$GOLDEN_BASE" >&2; \
			printf '%s\n' 'Set GOLDEN_BASE to the intended base ref or set GOLDEN_RANGE to the full commit range to check, then rerun make golden-commits-check.' >&2; \
			exit 1; \
		}; \
		range="$$base..HEAD"; \
	fi; \
	go run ./internal/tools/goldencommits "$$range"

.PHONY: golden-commits-test
golden-commits-test: ## Prove golden-commits-check refuses a golden committed with provider code and passes one on its own
	go test ./internal/tools/goldencommits -count=1

.PHONY: doc-commands-test
doc-commands-test: ## Prove doc-commands rejects invalid shell blocks and passes clean ones
	go test ./internal/repocheck/ -count=1 -run '^TestDocShellBlockCommentsAreRefused$$'

.PHONY: hygiene-test
hygiene-test: ## Prove each hygiene gate still fires
	go test ./internal/repocheck/ -count=1 -run '^TestHygieneGatesFire$$'

.PHONY: script-credentials-test
script-credentials-test: ## Prove the real-API runs and the demo keep credentials on https and off the command line
	go test ./internal/realapi/ ./internal/repocheck/ ./internal/tools/demo/ -count=1 -run 'Credential|OwnerToken|RunDirectory'

.PHONY: live-storage-script-test
live-storage-script-test: ## Prove make live-storage keeps KUBE_* away from Terraform and destroys a cluster whose kubeconfig won't open
	go test ./internal/realapi/ -count=1 -run '^TestStorage'

.PHONY: live-kept-vars-test
live-kept-vars-test: ## Prove LIVE_KEEP=1 keeps the cluster type and version, and a failed write doesn't cut the cleanup short
	go test ./internal/realapi/ -count=1 -run '^TestLiveKeep'

# Every tracked shell script, at warning and above. Notes are
# left out because most are single quotes around text another program
# expands, which is the point. .shellcheckrc lets -x follow a sourced file
# relative to the script that sources it. It stays in `check`, but a machine
# without shellcheck skips it locally because shellcheck isn't a tool every
# machine has. CI requires it.
SHELL_SCRIPTS = $(shell git ls-files 'scripts/*.sh' 'scripts/hooks/*' 'examples/walkthrough/*.sh')

.PHONY: shellcheck
shellcheck: ## Shellcheck every script under scripts/ and examples/walkthrough/
	@if ! command -v shellcheck >/dev/null 2>&1; then \
		echo "shellcheck: missing, install it with 'brew install shellcheck' or your OS package manager"; \
		test -z "$$CI"; \
	else \
		shellcheck -x -S warning $(SHELL_SCRIPTS); \
	fi

.PHONY: docs-check
docs-check: $(TFPLUGINDOCS) ## Fail when generated provider documentation or its static assertions are stale
	@$(MAKE) --no-print-directory changelog CHANGELOG_PUBLISH=1 | diff -u CHANGELOG.md -
	@$(MAKE) --no-print-directory docs
	@if ! git diff --quiet -- docs templates || \
		[ -n "$$(git ls-files --others --exclude-standard -- docs templates)" ]; then \
		echo "generated provider documentation is stale; run 'make docs' and commit docs/ and templates/"; \
		git status --short -- docs templates; \
		exit 1; \
	fi
	go test ./internal/repocheck/ -count=1 -run '^(TestTheAdoptOnlyGuideUsesTheTestedModule|TestAPIWalkthroughPaths|TestWalkthroughPageMatchesExamples|TestRegistryDeprecationPolicy|TestRegistryDeprecationsMatchSchema|TestRegistryReleaseNotesMatchChangelog|TestRegistryReadersCanFindProviderGuides|TestPublishedExamplesPinProviderMinor|TestRegistryWalkthroughFilesMatchExamples|TestRegistryMinorUpgradeCoversBreakingChanges|TestRegistrySupportAndVerification|TestRegistryAsksForNoReservationDirectory|TestRegistryGuideSourcesAreCanonical|TestRegistryGuidesHaveCategoriesAndEntryPoints|TestRegistryDocsOnlyLinkToAllowedGitHubDestinations|TestReleaseChecksBothRegisteredDocumentationSites)$$'
	TF_ACC= go test ./internal/acceptance/ -tags=testmatrix -count=1 -run '^(TestEveryUnimportableSurfaceIsNamed|TestReplacementRulesNameEveryDocumentedAttribute)$$'

.PHONY: docs-hcl-check
docs-hcl-check: ## Check Terraform code blocks in Markdown documentation
	go run github.com/katbyte/terrafmt@$(TERRAFMT_VERSION) diff --check --quiet --pattern '*.md' docs

# Release notes are one .changelog/<pull request>.txt per pull request, in
# go-changelog's block format, and .changelog/README.md is how to write one.
# The check refuses a malformed entry anywhere in the directory, and that's
# all it does locally. With CHANGELOG_PR and CHANGELOG_BASE set, as
# .github/workflows/changelog.yml sets them from the pull request event, it
# also diffs the directory against the base and requires the pull request's
# own entry, unless CHANGELOG_LABELS holds no-changelog-needed. The tool is in
# this module and needs only the standard library, so there's nothing to pin
# and the workflow needs no client checkout.
CHANGELOG_REPO ?= https://github.com/k0rdent/terraform-provider-$(PROVIDER_NAME)
CHANGELOG_DATE ?=

.PHONY: changelog-check
changelog-check: ## Refuse a malformed .changelog/ entry. With CHANGELOG_PR and CHANGELOG_BASE, judge that pull request's changes too
	go run ./internal/tools/changelog -check -prefix $(PROVIDER_NAME)_

.PHONY: changelog
changelog: ## Render release entries, or the published changelog with CHANGELOG_PUBLISH=1
ifeq ($(CHANGELOG_PUBLISH),1)
	@go run ./internal/tools/changelog -prefix $(PROVIDER_NAME)_ -published
else
	@go run ./internal/tools/changelog -prefix $(PROVIDER_NAME)_ -version "$(VERSION)" -date "$(CHANGELOG_DATE)" -repo "$(CHANGELOG_REPO)"
endif

.PHONY: release-snapshot
# scripts/run-goreleaser.sh fetches goreleaser and syft into a new directory
# for each run, so neither target runs a binary from .tools/bin, from PATH or
# from an earlier run.
release-snapshot: ## Build unsigned, endpoint-neutral release artifacts
	GORELEASER_VERSION=$(GORELEASER_VERSION) ./scripts/run-goreleaser.sh release --snapshot --clean --skip=sign
	./scripts/place-manifest.sh dist

.PHONY: release
release: ## Build endpoint-neutral artifacts from a release tag
	GORELEASER_VERSION=$(GORELEASER_VERSION) ./scripts/run-goreleaser.sh release --clean
	./scripts/place-manifest.sh dist

.PHONY: release-validate
release-validate: release-snapshot ## Build a snapshot and verify its provider archive layout
	REQUIRE_SIGNATURE=false go run ./internal/tools/release artifacts dist

.PHONY: release-config-test
release-config-test: ## Verify the README dev_overrides selector; go test checks the release workflows
	go test ./internal/repocheck/ -count=1 -run '^TestReadmeDevOverridesSelectorIsCanonical$$'

.PHONY: install-syft-test
install-syft-test: ## Refuse a syft download whose checksum isn't the pinned one
	REPOCHECK_RELEASE_TOOLS=1 go test ./internal/repocheck -count=1 -run '^TestReleaseTools$$'

.PHONY: workflow-actions-test
workflow-actions-test: ## Refuse an unpinned action, a kept token or keyring, or a vulncheck that skips the release Go
	go test ./internal/repocheck/ -count=1 -run '^TestWorkflowActions'

.PHONY: cli-releases-check
cli-releases-check: ## Fail when ci.yml's Terraform and OpenTofu matrices aren't what the version policy has today (reads both projects' release records)
	go test ./internal/repocheck/ -count=1 -v -run '^TestCLIVersionsFollowThePolicy$$' -args -cli-releases=fetch

.PHONY: holds-check
holds-check: ## Fail when a Dependabot hold in internal/repocheck/holds_test.go is past its review date (reads the clock, so the nightly runs it, not pull requests)
	go test ./internal/repocheck/ -count=1 -v -run '^TestHoldsAreUnderReview$$' -args -holds=now

.PHONY: pin-age-check
pin-age-check: ## Fail when a release in ci/pinned-downloads.txt was pinned less than a week after it came out (needs the whole history)
	go test ./internal/repocheck/ -count=1 -v -run '^TestPinsWereAWeekOldWhenPinned$$' -args -pin-age=check

.PHONY: dependency-age-check
dependency-age-check: ## Fail when a Go module, action or version-pinned tool was pinned less than a week after it came out (needs the whole history and reads the module proxy and GitHub)
	go test ./internal/repocheck/ -count=1 -v -run '^TestDependenciesWereAWeekOldWhenPinned$$' -args -dependency-age=check

.PHONY: security-exceptions-check
security-exceptions-check: ## Fail when a line in ci/security-exceptions.txt isn't for a vulnerability this code calls that its version fixes, or its version is a week old (reads the module proxy and the vulnerability database)
	go test ./internal/repocheck/ -count=1 -v -run '^TestSecurityExceptionsAreEarned$$' -args -security-exceptions="golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)"

.PHONY: pin-dates-check
pin-dates-check: ## Fail when a release time in ci/pinned-downloads.txt isn't its vendor's (reads each vendor's release record)
	go test ./internal/repocheck/ -count=1 -v -run '^TestPinnedReleaseDatesAreTheVendors$$' -args -pin-dates=check

.PHONY: cli-pin
cli-pin: ## Write a Terraform or OpenTofu release's checksums into ci/pinned-downloads.txt once two sources agree. CLI=terraform|tofu VERSION=x.y.z
	go test ./internal/repocheck/ -count=1 -v -run '^TestCLIPin$$' -args -cli-pin=$(CLI)/$(VERSION)

.PHONY: install-cli
install-cli: ## Install a verified CLI. Set TERRAFORM_VERSION or TOFU_VERSION
	@set -eu; \
	if [ -n "$${TERRAFORM_VERSION:-}" ] && [ -z "$${TOFU_VERSION:-}" ]; then \
		cli=terraform version="$$TERRAFORM_VERSION"; \
	elif [ -n "$${TOFU_VERSION:-}" ] && [ -z "$${TERRAFORM_VERSION:-}" ]; then \
		cli=tofu version="$$TOFU_VERSION"; \
	else \
		echo 'Set exactly one of TERRAFORM_VERSION and TOFU_VERSION.' >&2; \
		exit 1; \
	fi; \
	dir="$$(go run ./internal/tools/repoaudit install-cli "$$cli" "$$version")"; \
	"$$dir/$$cli" version

.PHONY: cli-releases-check-test
cli-releases-check-test: ## Check the version policy offline: the week's edge, a hold, refused releases and the oldest supported Terraform
	go test ./internal/repocheck/ -count=1 -run '^(TestCLIPolicyRefuses|TestCLIReleaseRecordsParse|TestOldestTerraformKeepsItsSpecialCases)$$'

.PHONY: major-release-gate-test
major-release-gate-test: ## Verify the major version gate refuses and explains
	go test ./internal/tools/release/ -count=1 -run '^TestMajorReleaseGate$$'

.PHONY: release-tag-validation-test
release-tag-validation-test: ## Run the release dispatch's tag checks against a scratch repository
	go test ./internal/tools/release/ -count=1 -run '^TestTagValidation$$'

.PHONY: signing-key-check
signing-key-check: ## Warn when the committed signing subkey is due to rotate, and fail when it's near expiry
	go run ./internal/tools/release/signingkey public docs/signing-key.asc

# The throwaway-key tests need gpg. They stay in check, with the same local
# skip and CI requirement as shellcheck.
.PHONY: signing-key-check-test
signing-key-check-test: ## Run the signing key check against throwaway keys
	@if ! command -v gpg >/dev/null 2>&1; then \
		echo "gpg: missing, install it with 'brew install gnupg' or your OS package manager"; \
		test -z "$$CI"; \
	else \
		SIGNING_KEY_TEST=1 go test ./internal/tools/release/... -count=1 -timeout 30m -run '^(TestSigningKeyCheck|TestSigningKeyReminder|TestReleaseArtifactsSignatureKey)$$'; \
	fi

.PHONY: mod
mod: ## Download module dependencies that can actually be resolved
	go build ./...

.PHONY: tidy
tidy: ## Tidy go.mod and go.sum
	go mod tidy

# ---------------------------------------------------------------------------
# The API client in internal/k0rdent, generated from spec/openapi.yaml there.
# That spec is the upstream Go client's prepared spec cut to the operations in
# spec/operations.txt. See internal/k0rdent/README.md.
# ---------------------------------------------------------------------------
CLIENT_DIR       := internal/k0rdent
CLIENT_GENERATED := $(CLIENT_DIR)/types.gen.go $(CLIENT_DIR)/client.gen.go \
                    $(CLIENT_DIR)/contract.gen.go $(CLIENT_DIR)/limits.gen.go \
                    $(CLIENT_DIR)/sdk/operations.gen.go
CODEGEN_MODULE   := github.com/oapi-codegen/oapi-codegen/v2

.PHONY: client-generate
client-generate: ## Regenerate the API client from internal/k0rdent/spec
	go generate ./$(CLIENT_DIR)

.PHONY: client-check
client-check: client-template-check ## Fail if the generated API client differs from a fresh generate
	@$(MAKE) --no-print-directory client-generate >/dev/null
	@if ! git diff --exit-code -- $(CLIENT_GENERATED); then \
		echo; \
		echo "ERROR: the generated client is stale. Run 'make client-generate' and commit the result."; \
		echo "If the spec didn't change, the generator did: check its version in go.mod."; \
		exit 1; \
	fi
	@untracked=$$(git ls-files --others --exclude-standard -- '$(CLIENT_DIR)/*.gen.go'); \
	if [ -n "$$untracked" ]; then \
		echo "ERROR: generate wrote files that aren't committed:"; echo "$$untracked"; \
		echo "Add them to CLIENT_GENERATED in the Makefile and commit them."; \
		exit 1; \
	fi
	@echo "the generated client is up to date"

# Every templates/<name>.tmpl overrides the generator's stock <name>.tmpl, and
# a generator upgrade can change the stock one without client-check noticing:
# the override keeps emitting the old shape. The <name>.stock.tmpl beside each
# override is the stock template it was made from, so this diffs it against
# the pinned generator's own copy. templates/added/ holds templates with no
# stock counterpart, and each fails here if the generator gains one of its name.
.PHONY: client-template-check
client-template-check: ## Fail if a vendored generator template drifted from the pinned generator
	@go mod download $(CODEGEN_MODULE) || exit 1; \
	dir=$$(go list -m -f '{{.Dir}}' $(CODEGEN_MODULE)); \
	[ -n "$$dir" ] || { echo "ERROR: no module directory for $(CODEGEN_MODULE)."; exit 1; }; \
	cd $(CLIENT_DIR) || exit 1; \
	fail=0; n=0; \
	for override in templates/*.tmpl; do \
		[ -e "$$override" ] || continue; \
		case "$$override" in *.stock.tmpl) continue ;; esac; \
		n=$$((n + 1)); \
		name=$$(basename "$$override"); \
		copy="templates/$${name%.tmpl}.stock.tmpl"; \
		stock="$$dir/pkg/codegen/templates/$$name"; \
		if [ ! -f "$$copy" ]; then \
			echo "ERROR: $$override has no stock copy at $$copy. See $(CLIENT_DIR)/templates/README.md."; \
			fail=1; continue; \
		fi; \
		if ! grep -qE "^[[:space:]]+$$name: $$override\$$" oapi-codegen.*.yaml; then \
			echo "ERROR: no oapi-codegen.*.yaml points user-templates at $$override, so the generator never reads it."; \
			fail=1; \
		fi; \
		if [ ! -f "$$stock" ]; then \
			echo "ERROR: $(CODEGEN_MODULE) no longer has $$stock. Find where it went and update templates/."; \
			fail=1; continue; \
		fi; \
		if ! go run ../tools/linediff "$$stock" "$$copy"; then \
			echo "ERROR: $$copy is not the pinned generator's template. Copy the new stock template"; \
			echo "over it, re-apply the changes to $$override, then 'make client-generate' and read the diff."; \
			fail=1; \
		fi; \
	done; \
	for copy in templates/*.stock.tmpl; do \
		[ -e "$$copy" ] || continue; \
		if [ ! -f "$${copy%.stock.tmpl}.tmpl" ]; then \
			echo "ERROR: $$copy has no override beside it. Delete it or add the override."; \
			fail=1; \
		fi; \
	done; \
	for added in templates/added/*.tmpl; do \
		[ -e "$$added" ] || continue; \
		if [ -f "$$dir/pkg/codegen/templates/$$(basename "$$added")" ]; then \
			echo "ERROR: $$added has the name of a stock template, so it overrides it with no stock copy to diff."; \
			fail=1; \
		fi; \
	done; \
	[ "$$fail" -eq 0 ] || exit 1; \
	echo "$$n vendored template(s) match the pinned generator"

# Needs the upstream Go client checkout, so CI never runs it. CLIENTS_GO is its go/
# directory. The checkout has to be clean, because SOURCE.json records its
# commit as the source.
.PHONY: client-sync
client-sync: ## Re-cut the spec from the upstream Go client (CLIENTS_GO), then regenerate
	@[ -n "$(strip $(CLIENTS_GO))" ] || { echo "ERROR: set CLIENTS_GO to the upstream Go client checkout's go/ directory."; exit 1; }
	@[ -f "$(CLIENTS_GO)/spec/prepared/openapi.yaml" ] || { echo "ERROR: no prepared spec under CLIENTS_GO=$(CLIENTS_GO)."; exit 1; }
	@[ -z "$$(git -C "$(CLIENTS_GO)" status --porcelain)" ] || { echo "ERROR: $(CLIENTS_GO) has uncommitted changes."; exit 1; }
	cd $(CLIENT_DIR) && go run ../tools/clientspec -from "$(abspath $(CLIENTS_GO))" \
		-commit "$$(git -C "$(abspath $(CLIENTS_GO))" rev-parse HEAD)"
	@$(MAKE) --no-print-directory client-generate

.PHONY: clean
clean: ## Remove build output
	rm -f $(BINARY)
	rm -rf dist .tools
