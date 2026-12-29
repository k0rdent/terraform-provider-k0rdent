package hardwareset

import (
	"path"
	"slices"
	"strings"
)

// The hardware steps that depend on what a release changed, and the ones that
// every release runs.
const (
	Preflight           = "preflight"
	Upgrade             = "upgrade"
	Core                = "pipeline-core"
	Shared              = "pipeline-shared"
	Recovery            = "pipeline-recovery"
	Tokens              = "pipeline-tokens"
	UpgradeWalkthroughs = "upgrade-walkthroughs"
	Storage             = "storage"
	Rest                = "rest"
	Networks            = "networks"
	Scale               = "pipeline-scale"
	EarlyDeletes        = "pipeline-early-deletes"
	Sweep               = "sweep"
)

// always is what the smallest release runs once smallerSets is on. The upgrade
// is the first step of every run. The shared cluster is one real create,
// adoption, and destroy by this build, and the early deletes are the destroys
// that a cluster can't show once it's active.
var always = []string{Preflight, Upgrade, Shared, EarlyDeletes, Sweep}

const providerDirectory = "internal/provider/"

// need is what one changed path asks for.
type need struct {
	kind       Type
	steps      []string
	every      bool
	dependency bool
}

type rule struct {
	steps    []string
	patterns []string
}

// featureRules say which steps test a provider or API client file, by its path
// below internal. A file can match several. A file that matches none is shared
// code, and needs every step.
var featureRules = []rule{
	{[]string{Upgrade, Shared, Scale}, []string{
		"provider/cluster_scale*.go", "provider/cluster_empty_pool_scale.go", "provider/cluster_update*.go",
		"provider/cluster_pool_*.go", "provider/cluster_planned_pools.go", "provider/cluster_saved_pool_base.go",
		"provider/cluster_write_base.go", "provider/pool_*.go",
	}},
	{[]string{Core, Shared, Recovery, Tokens}, []string{
		"provider/cluster_adopt.go", "provider/cluster_claim_inputs.go", "provider/cluster_create*.go",
		"provider/cluster_existing.go", "provider/cluster_failed.go", "provider/cluster_ownership.go",
		"provider/cluster_token_*.go", "provider/cluster_delete.go",
		"provider/cluster_destroy_busy.go", "provider/cluster_cancel.go", "provider/cluster_running_operation.go",
	}},
	{[]string{UpgradeWalkthroughs}, []string{
		"provider/*_read.go", "provider/*_model.go", "provider/cluster_state_projection.go", "provider/cluster_refresh.go",
		"provider/network_state.go", "provider/state_history.go",
	}},
	{[]string{Storage, Rest}, []string{
		"provider/file_store_*.go", "provider/resource_file_store.go", "provider/datasource_file_store.go",
		"provider/cluster_storage.go", "k0rdent/filestore/*",
	}},
	{[]string{Storage}, []string{
		"provider/kubeconfig_*.go", "provider/datasource_cluster_kubeconfig.go", "provider/ephemeral_cluster_kubeconfig.go",
		"k0rdent/kubeconfig/*",
	}},
	{[]string{Rest, Networks}, []string{
		"provider/network_*.go", "provider/resource_network.go", "provider/subnet_*.go", "provider/resource_subnet.go",
		"provider/security_group_*.go", "provider/resource_security_group.go",
		"k0rdent/subnet/*", "k0rdent/network/*", "k0rdent/securitygroup/*",
	}},
	{[]string{Rest}, []string{
		// The metadata walkthrough checks the workload Nodes after these writes.
		// Pool bounds and catalog validation also run for instance groups.
		"provider/cluster_pool_metadata*.go", "provider/cluster_update*.go", "provider/cluster_state_projection.go",
		"provider/cluster_create.go", "provider/cluster_create_plan.go", "provider/cluster_write_base.go",
		"provider/cluster_model.go", "provider/pool_*.go",
		"provider/instance_group_*.go", "provider/resource_instance_group.go", "provider/datasource_instance_group.go",
		"provider/vpc_*.go", "provider/resource_vpc_*.go", "provider/owned_vpc_after_create.go",
		"k0rdent/instancegroup/*", "k0rdent/peering/*",
		"k0rdent/vpc/*", "k0rdent/vpcref/*", "k0rdent/fabric/*",
	}},
	// Kind runs these against the real API code. No hardware step uses them.
	{nil, []string{
		"provider/webhook_*.go", "provider/resource_webhook_subscription.go", "provider/datasource_webhook_*.go",
		"provider/list_*.go", "provider/schema_docs*.go", "provider/replace_guard_docs.go", "provider/*.md",
		"provider/error_guidance.go", "provider/diagnostic_text.go", "k0rdent/webhook/*", "k0rdent/webhook/history/*",
		"k0rdent/*.md", "k0rdent/*.yaml",
	}},
}

// outside lists files excluded from the provider binary, apart from tests and
// test data. It includes hardware tests because changes to those tests alone
// don't change the provider.
var outside = []string{
	".github/", "ci/", "docs/", "examples/", "formal/", "scripts/", "templates/",
	"internal/acceptance/", "internal/apiaudit/", "internal/fakeserver/", "internal/gitread/", "internal/hardwareset/",
	"internal/kindtarget/", "internal/openapi/", "internal/publictext/", "internal/quiet/", "internal/realapi/",
	"internal/repocheck/", "internal/testmatrix/", "internal/testutil/", "internal/testwait/", "internal/tools/",
	"internal/walkthrough/", "internal/k0rdent/fake/", "internal/k0rdent/spec/",
	"LICENSE", "Makefile", "terraform-registry-manifest.json",
	".gitignore", ".gitleaks.toml", ".golangci.yml", ".goreleaser.yaml", ".shellcheckrc",
}

var changelogPaths = []string{"CHANGELOG.md", ".changelog/", "docs/guides/release-notes", "templates/guides/release-notes"}

// exactNeeds holds the files with a rule of their own.
var exactNeeds = map[string]need{
	"ci/real-api/record.json":          {kind: Security},
	"ci/real-api/hardware-record.json": {kind: Security},
	"ci/real-api/api-version":          {kind: Patch, every: true},
	"go.mod":                           {kind: Security, dependency: true},
	"go.sum":                           {kind: Security, dependency: true},
	".go-release-version":              {kind: Security, dependency: true},
	// A changed schema or saved state changes these snapshots.
	providerDirectory + "testdata/registered-schemas.json": {kind: Minor, every: true},
}

// needs lists the steps required by a change to file. Unmatched paths require
// every step, including paths in new directories.
func needs(file string) need {
	if exact, ok := exactNeeds[file]; ok {
		return exact
	}
	directory, base := path.Split(file)
	switch {
	case under(file, ".github/workflows/") || under(file, changelogPaths...):
		return need{kind: Security}
	case under(file, providerDirectory+"testdata/state-schemas/"):
		return need{kind: Minor, every: true}
	case strings.HasSuffix(base, "_test.go") || slices.Contains(strings.Split(directory, "/"), "testdata"):
		return need{kind: Patch}
	case under(file, outside...) || directory == "" && strings.HasSuffix(base, ".md"):
		return need{kind: Patch}
	default:
		return featureNeeds(file)
	}
}

func featureNeeds(file string) need {
	found := need{kind: Patch, every: true}
	for _, feature := range featureRules {
		if slices.ContainsFunc(feature.patterns, func(pattern string) bool { return matches(pattern, file) }) {
			found.every = false
			found.steps = append(found.steps, feature.steps...)
		}
	}
	return found
}

func matches(pattern, file string) bool {
	matched, err := path.Match("internal/"+pattern, file)
	return err == nil && matched
}

func under(file string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(file, prefix) })
}
