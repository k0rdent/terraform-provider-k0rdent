package repocheck

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/schemadocs"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

// Checks that hold a serviceability page to the files it describes. A page
// that names the contract the client is generated from goes stale when the
// client is regenerated against a different release.

// The support matrix can name both the build contract and deployment releases.
const releaseSuffix = `(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?`

var generatedContract = regexp.MustCompile(`generated from (?:API )?(v\d+\.\d+\.\d+` + releaseSuffix + `)\b`)
var apiReleaseTag = regexp.MustCompile(`\bv1\.\d+\.\d+` + releaseSuffix + `\b|\bv\d+\.\d+\.\d+-[a-z]+\.\d+\b`)

var supportedAPIReleases = []string{"v1.3.1", "v1.3.2"}

// clientVersion is a client version a page names in prose, from when the
// client was a separate module pinned by version.
var clientVersion = regexp.MustCompile(`client version\W+(v\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?)\b`)

// clientCommit is a client commit a page names, from when the client was
// pinned by commit.
var clientCommit = regexp.MustCompile(`client commit\W+([0-9a-f]{40})\b`)

// clientContractIsNamed asserts that the page at doc names release, the
// contract the client in internal/k0rdent is generated from. No page under docs/ may name a client version or a client commit:
// the client is generated in this repository, so either is stale. A
// regenerate from a newer contract that leaves the prose on the old one fails
// here.
func clientContractIsNamed(root, doc, release string) error {
	page, err := os.ReadFile(filepath.Join(root, doc))
	if err != nil {
		return fmt.Errorf("read %s: %w", doc, err)
	}
	target, err := os.ReadFile(filepath.Join(root, "ci", "real-api", "api-version"))
	if err != nil {
		return fmt.Errorf("read the API deployment target: %w", err)
	}
	if problems := proseMatchesTheContract(root, doc, string(page), release, strings.TrimSpace(string(target))); len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

// clientContract is the contract release internal/k0rdent/spec/SOURCE.json
// records the client's spec was cut from.
func clientContract(t *testing.T, root string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "internal", "k0rdent", "spec", "SOURCE.json"))
	if err != nil {
		t.Fatalf("read the client's source record: %v", err)
	}
	var src struct {
		Contract struct {
			ReleaseTag string `json:"releaseTag"`
		} `json:"contract"`
	}
	if err := json.Unmarshal(raw, &src); err != nil || src.Contract.ReleaseTag == "" {
		t.Fatalf("internal/k0rdent/spec/SOURCE.json has no contract release (%v)", err)
	}
	return src.Contract.ReleaseTag
}

// proseMatchesTheContract lists what in the docs disagrees with release.
func proseMatchesTheContract(root, doc, page, release, target string) []string {
	var problems []string
	contracts := generatedContract.FindAllStringSubmatch(page, -1)
	if len(contracts) == 0 {
		problems = append(problems, fmt.Sprintf("%s doesn't name %s, the contract the client is generated from", doc, release))
	}
	for _, match := range contracts {
		if named := match[1]; named != release {
			problems = append(problems, fmt.Sprintf("%s names contract %s, and the client is generated from %s",
				doc, named, release))
		}
	}
	for _, named := range apiReleaseTag.FindAllString(page, -1) {
		if named != release && named != target && !slices.Contains(supportedAPIReleases, named) {
			problems = append(problems, fmt.Sprintf("%s names unlisted API release %s", doc, named))
		}
	}
	pages, err := rootMarkdownPages(root)
	if err != nil {
		return append(problems, err.Error())
	}
	for _, path := range pages {
		raw, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			return append(problems, err.Error())
		}
		for _, m := range clientVersion.FindAllStringSubmatch(string(raw), -1) {
			problems = append(problems, fmt.Sprintf("%s names client version %s, and the client is generated "+
				"in internal/k0rdent", path, m[1]))
		}
		for _, m := range clientCommit.FindAllStringSubmatch(string(raw), -1) {
			problems = append(problems, fmt.Sprintf("%s names client commit %s, and the client is generated "+
				"in internal/k0rdent", path, m[1]))
		}
	}
	return problems
}

func rootMarkdownPages(root string) ([]string, error) {
	var pages []string
	for _, pattern := range []string{"docs/*.md", "docs/guides/*.md"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil, err
		}
		for _, match := range matches {
			pages = append(pages, strings.TrimPrefix(match, root+string(filepath.Separator)))
		}
	}
	return pages, nil
}

func TestTheClientContractIsNamed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"named", map[string]string{
			"docs/guides/support-matrix.md": "the client in internal/k0rdent, generated from v1.3.0-dev.4. Deployments can use v1.3.2 or v1.3.1.",
		}, ""},
		{"a page naming an older contract", map[string]string{
			"docs/guides/support-matrix.md": "the client is generated from v1.3.0-dev.3. Deployments can use v1.3.0-dev.4.",
		}, "docs/guides/support-matrix.md names contract v1.3.0-dev.3, and the client is generated from v1.3.0-dev.4"},
		{"a page naming a stale deployment release", map[string]string{
			"docs/guides/support-matrix.md": "generated from v1.3.0-dev.4. Deployments can use v1.2.9.",
		}, "docs/guides/support-matrix.md names unlisted API release v1.2.9"},
		{"a page naming no contract", map[string]string{
			"docs/guides/support-matrix.md": "the client",
		}, "docs/guides/support-matrix.md doesn't name v1.3.0-dev.4"},
		{"another page still naming a client version", map[string]string{
			"docs/guides/support-matrix.md": "generated from v1.3.0-dev.4",
			"docs/release-signing.md":       "builds against the client version\n`v0.1.0`, from",
		}, "docs/release-signing.md names client version v0.1.0"},
		{"a page still naming a client commit", map[string]string{
			"docs/guides/support-matrix.md": "generated from v1.3.0-dev.4",
			"docs/release-signing.md":       "the pinned client commit `8bca31ed9bba55263b3e57b654ec7aa3f940fd00`",
		}, "docs/release-signing.md names client commit 8bca31ed9bba55263b3e57b654ec7aa3f940fd00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files["ci/real-api/api-version"] = "v1.3.2\n"
			err := clientContractIsNamed(writeTree(t, tc.files), "docs/guides/support-matrix.md", "v1.3.0-dev.4")
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The real files.
func TestTheRepositorysClientIsDocumented(t *testing.T) {
	root := repoRoot(t)
	if err := clientContractIsNamed(root, "docs/guides/support-matrix.md", clientContract(t, root)); err != nil {
		t.Error(err)
	}
}

func TestSDKReadmeQuickStart(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(filepath.Join(repoRoot(t), "internal", "k0rdent"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	readme, err := root.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, quickStart, _ := strings.Cut(string(readme), "\n## Quick start\n")
	quickStart, _, _ = strings.Cut(quickStart, "\n## ")
	_, link, _ := strings.Cut(quickStart, "[runnable example](")
	path, _, found := strings.Cut(link, ")")
	if !found {
		t.Fatal("the SDK README quick start must link to its runnable example")
	}
	// Go also exits successfully when the selected package has no examples.
	pkg := filepath.ToSlash(filepath.Join("internal", "k0rdent", filepath.Dir(path)))
	if !strings.Contains(string(readme), "go test ./"+pkg+" ") {
		t.Errorf("the SDK walkthrough must run the examples in ./%s", pkg)
	}
	source, err := root.ReadFile(path)
	if err != nil {
		t.Fatalf("read the SDK README's runnable example at %q: %v", path, err)
	}
	const declaration = "func Example_quickStart() {"
	_, body, found := strings.Cut(string(source), "\n"+declaration)
	if !found {
		t.Fatalf("%s has no Example_quickStart", path)
	}
	body, _, found = strings.Cut(body, "\n}\n")
	if !found {
		t.Fatalf("%s has an incomplete Example_quickStart", path)
	}
	_, snippet, _ := strings.Cut(quickStart, "\n```go\n")
	snippet, _, found = strings.Cut(snippet, "\n```")
	if !found || snippet != declaration+body+"\n}" {
		t.Fatalf("the SDK README quick-start snippet differs from %s", path)
	}
}

func requirePageText(t *testing.T, root, name string, wanted ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	for _, text := range wanted {
		if !strings.Contains(page, text) {
			t.Errorf("%s doesn't contain %q", name, text)
		}
	}
	return page
}

func repoHCL(t *testing.T, root, name string) *hclsyntax.Body {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	file, diags := hclsyntax.ParseConfig(raw, name, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		t.Fatalf("parsed configuration body has type %T", file.Body)
	}
	return body
}

func hclBlock(t *testing.T, body *hclsyntax.Body, kind, label string) *hclsyntax.Block {
	t.Helper()
	for _, block := range body.Blocks {
		if block.Type == kind && slices.Contains(block.Labels, label) {
			return block
		}
	}
	t.Fatalf("no %s block named %s", kind, label)
	return nil
}

func hclValue(t *testing.T, expression hcl.Expression, variables map[string]cty.Value, functions map[string]function.Function) cty.Value {
	t.Helper()
	value, diags := expression.Value(&hcl.EvalContext{Variables: variables, Functions: functions})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	return value
}

func TestDoctorGuideDoesNotAssignMakeExitStatuses(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/test-prerequisites.md", "`make doctor` fails")
	for _, stale := range []string{"command exits 1", "command exits 2", "`make doctor` exits"} {
		if strings.Contains(page, stale) {
			t.Errorf("prerequisites still assigns an exit status to make: %q", stale)
		}
	}
}

func TestPerformanceFiguresNameTheirHistoricalRevision(t *testing.T) {
	requirePageText(t, repoRoot(t), "docs/guides/performance.md", "restored target and nightly run", "an earlier run of `make bench`", "current regression check",
		"these historical measurements", "Local fake (3ms a request)", "same historical baseline", "not a measurement of the current build")
}

func TestReleaseGuidesDocumentDispatchAndCommandExitStatuses(t *testing.T) {
	root := repoRoot(t)
	page := requirePageText(t, root, "docs/release-signing.md", "proof_commit", "tag", "../RELEASE.md#cut-a-release",
		"full checkout", "no checkout token", "compiled utilities", "`go run` maps",
		"go run ./internal/tools/release/signingkey public docs/signing-key.asc", "secret mode",
		"Git's own failure status", "128", "unknown revision")
	for _, stale := range []string{"one exception", "needs the token to fetch"} {
		if strings.Contains(page, stale) {
			t.Errorf("release signing still says %q", stale)
		}
	}
	requirePageText(t, root, "docs/public-text-check.md", "compiled utility", "`go run` maps")
}

func TestDataSourceExamplesDescribeTheirValues(t *testing.T) {
	root := repoRoot(t)
	for _, name := range []string{
		"kubernetes_cluster", "networks", "share_types", "subnet", "project_quota",
		"cluster_type", "cluster_type_versions", "cluster_type_version", "instances",
	} {
		source := requirePageText(t, root, "examples/data-sources/k0rdent_"+name+"/data-source.tf")
		page := requirePageText(t, root, "docs/data-sources/"+name+".md")
		if !strings.Contains(page, "```terraform\n"+source+"```") {
			t.Errorf("docs/data-sources/%s.md doesn't render its current source example", name)
		}
	}
	t.Run("health means anything but healthy", func(t *testing.T) {
		const name = "examples/data-sources/k0rdent_kubernetes_cluster/data-source.tf"
		output := hclBlock(t, repoHCL(t, root, name), "output", "is_degraded")
		description := hclValue(t, output.Body.Attributes["description"].Expr, nil, nil).AsString()
		if !strings.Contains(description, "other than reported healthy") {
			t.Errorf("description = %q", description)
		}
		for state, want := range map[string]bool{"null": true, "unknown": true, "healthy": false, "degraded": true} {
			health := cty.NullVal(cty.String)
			if state != "null" {
				health = cty.StringVal(state)
			}
			variables := map[string]cty.Value{"data": cty.ObjectVal(map[string]cty.Value{
				"k0rdent_kubernetes_cluster": cty.ObjectVal(map[string]cty.Value{
					"training": cty.ObjectVal(map[string]cty.Value{"health_state": health}),
				}),
			})}
			if got := hclValue(t, output.Body.Attributes["value"].Expr, variables, nil).True(); got != want {
				t.Errorf("health %s evaluates %t, want %t", state, got, want)
			}
		}
	})
	t.Run("network selection uses tags state and prefix", func(t *testing.T) {
		const name = "examples/data-sources/k0rdent_networks/data-source.tf"
		body := repoHCL(t, root, name)
		data := hclBlock(t, body, "data", "prod")
		for _, attribute := range []string{"tags", "state", "display_name_regex"} {
			if data.Body.Attributes[attribute] == nil {
				t.Errorf("prod has no %s filter", attribute)
			}
		}
		if data.Body.Attributes["display_name"] != nil {
			t.Error("prod unexpectedly has an exact-name input")
		}
		prefix := hclValue(t, data.Body.Attributes["display_name_regex"].Expr, nil, nil).AsString()
		state := hclValue(t, data.Body.Attributes["state"].Expr, nil, nil).AsString()
		tags := hclValue(t, data.Body.Attributes["tags"].Expr, nil, nil).AsValueMap()
		fixture := map[string]string{"name": "prod-east", "state": "active", "env": "prod", "team": "ml"}
		matched, err := regexp.MatchString(prefix, fixture["name"])
		if err != nil || !matched || fixture["state"] != state || fixture["env"] != tags["env"].AsString() || fixture["team"] != tags["team"].AsString() {
			t.Errorf("the prod-east fixture doesn't match the filters: %t, %v", matched, err)
		}
		if matched, err := regexp.MatchString(prefix, "old-"+fixture["name"]); err != nil || matched {
			t.Errorf("the example's prefix filter matches old-prod-east: %t, %v", matched, err)
		}
		description := hclValue(t, hclBlock(t, body, "output", "prod_network").Body.Attributes["description"].Expr, nil, nil).AsString()
		for _, want := range []string{"active", "tags", "display-name prefix"} {
			if !strings.Contains(description, want) {
				t.Errorf("description %q doesn't name %q", description, want)
			}
		}
		if strings.Contains(description, "exact") {
			t.Errorf("description still claims an exact-name match: %q", description)
		}
	})
	t.Run("share types are keyed by ID", func(t *testing.T) {
		const name = "examples/data-sources/k0rdent_share_types/data-source.tf"
		output := hclBlock(t, repoHCL(t, root, name), "output", "classes_by_protocol")
		rows := []cty.Value{}
		for _, id := range []string{"fast", "standard"} {
			rows = append(rows, cty.ObjectVal(map[string]cty.Value{
				"id": cty.StringVal(id), "capabilities": cty.ObjectVal(map[string]cty.Value{"protocol": cty.StringVal("nfs")}),
			}))
		}
		variables := map[string]cty.Value{"data": cty.ObjectVal(map[string]cty.Value{
			"k0rdent_share_types": cty.ObjectVal(map[string]cty.Value{
				"available": cty.ObjectVal(map[string]cty.Value{"share_types": cty.TupleVal(rows)}),
			}),
		})}
		got := hclValue(t, output.Body.Attributes["value"].Expr, variables, map[string]function.Function{"lookup": stdlib.LookupFunc}).AsValueMap()
		if len(got) != 2 || got["fast"].AsString() != "nfs" || got["standard"].AsString() != "nfs" {
			t.Errorf("two NFS classes evaluate to %#v", got)
		}
		description := hclValue(t, output.Body.Attributes["description"].Expr, nil, nil).AsString()
		if !strings.Contains(description, "protocol by share-type ID") || strings.Contains(description, "grouped") {
			t.Errorf("description = %q", description)
		}
	})
	t.Run("subnet only reads a route target", func(t *testing.T) {
		const name = "examples/data-sources/k0rdent_subnet/data-source.tf"
		body := repoHCL(t, root, name)
		for _, block := range body.Blocks {
			if block.Type == "resource" {
				t.Errorf("the example applies resource %v", block.Labels)
			}
		}
		description := hclValue(t, hclBlock(t, body, "output", "route_target").Body.Attributes["description"].Expr, nil, nil).AsString()
		if !strings.Contains(description, "CIDR and gateway for a route configured elsewhere") || strings.Contains(description, "applied") {
			t.Errorf("description = %q", description)
		}
	})
	t.Run("quota names both enforced scopes", func(t *testing.T) {
		const name = "examples/data-sources/k0rdent_project_quota/data-source.tf"
		requirePageText(t, root, name, "binding_scope")
		output := hclBlock(t, repoHCL(t, root, name), "output", "node_headroom")
		description := hclValue(t, output.Body.Attributes["description"].Expr, nil, nil).AsString()
		for _, want := range []string{"organization", "project", "binding_on"} {
			if !strings.Contains(description, want) {
				t.Errorf("description %q doesn't name %q", description, want)
			}
		}
	})
}

func TestVLANDocsAllowTheReturnedAutoSetting(t *testing.T) {
	root := repoRoot(t)
	for _, name := range []string{"docs/guides/import.md", "docs/adr/0005-terraform-plan-and-state.md", "examples/data-sources/k0rdent_network/data-source.tf", "docs/data-sources/network.md"} {
		requirePageText(t, root, name, "VLAN", `"auto"`)
	}
	for name, stale := range map[string]string{
		"docs/guides/import.md":                                "allocated VLAN id",
		"docs/adr/0005-terraform-plan-and-state.md":            "numeric result",
		"examples/data-sources/k0rdent_network/data-source.tf": "Resolved VLAN ID",
		"docs/data-sources/network.md":                         "Resolved VLAN ID",
	} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), stale) {
			t.Errorf("%s still promises %q", name, stale)
		}
	}
}

func TestCatalogDocsCoverUnverifiableWalksAndOneRowBudgets(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/adr/0006-deterministic-catalogs-and-paging.md",
		"returns an error and no rows", "20,000-page cap", "project and organization")
	if strings.Contains(page, "Persistent churn returns the most recent walk") {
		t.Error("the catalog ADR still promises partial rows after persistent churn")
	}
}

func TestVersionHistoryDocsCoverOptionalPaging(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/adr/0006-deterministic-catalogs-and-paging.md", "optional offset paging", "unparameterized request returns the whole history")
	requirePageText(t, root, "docs/design/fake-api-behavior.md", "optional offset paging", "whole history on a bare request", "None of these routes issues a `nextPageToken`")
}

func TestLifecycleDocsCoverKeptCreatesAndPowerDeferrals(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/design/shared-lifecycle.md", "on_create_timeout = \"keep\"", "last observed lifecycle state, normally `creating`",
		"active-state postcondition", "one logical invocation", "429 deferral", "whole invocation, including transport deferrals")
	requirePageText(t, root, "docs/index.md", "on_create_timeout = \"keep\"")
	for _, name := range []string{"docs/index.md", "internal/provider/provider.go"} {
		requirePageText(t, root, name, "last observed lifecycle state, normally `creating`", "active-state postcondition")
	}
}

func TestOwnershipADRScopesUnresolvedCreateRecovery(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/adr/0004-create-ownership.md",
		"the plan only warns about a match", "sent again only if the list shows no match", "Refusing a create that has neither `id` nor `create_token`.",
		"For a resource that accepts an `id`, every create names it", "configured ID", "server-assigned UUID",
		"With neither, the provider makes up a random one for this create", "taken over only with proof", "its UID in `adopt_uid`", "saves its row last")
	if strings.Contains(page, "Every create names an id") {
		t.Error("the ADR still applies the configured-or-generated ID rule to webhooks")
	}
}

func TestDriftGuideDocumentsLandscapeAndPartialComparisons(t *testing.T) {
	requirePageText(t, repoRoot(t), "docs/fake-api-drift.md", `"landscape": "hardware"`,
		"Full comparisons fail stale", "partial comparisons only report")
}

func TestClusterDesignDocumentsRecoveryAndDeleteResends(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/design/cluster-resource.md", "confirmed failed create", "same UID, create execution and completion",
		"Outside an adopt-only plan", "known `on_failed`", "429 and 503", "502, 504 or a dropped", "maxDeleteAsks = 3")
	requirePageText(t, root, "docs/adr/0008-lifecycle-admission.md", "failed-create recovery")
	requirePageText(t, root, "docs/adr/0003-provider-owned-lifecycle.md", "maxDeleteAsks", "transport's own confirmation read")
}

func TestKnownLimitationsWarnAboutTwoTakeoverMarks(t *testing.T) {
	const page = "docs/guides/known-limitations.md"
	text := guideText(t, page)
	if !strings.Contains(text, "This plan can delete an object with two takeover marks") ||
		!strings.Contains(text, "applying it will delete the object for both addresses") {
		t.Errorf("%s must explain the warning and what happens if the plan deletes a different marked address", page)
	}
}

func TestKnownLimitationsWarnAboutAliasReplacement(t *testing.T) {
	const page = "docs/guides/known-limitations.md"
	text := guideText(t, page)
	if !strings.Contains(text, "A replacement can delete an object that two provider aliases hold") ||
		!strings.Contains(text, "A targeted destroy can omit the address under the other alias and delete the object without a warning.") {
		t.Errorf("%s must describe the replacement warning and the targeted destroy limit", page)
	}
}

func TestProjectDestroyDocsRequireRegionAndGraphEdges(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/public-compatibility.md", "resource references or `depends_on`", "graph dependencies",
		"checks every region that can hold projects", "instead of using the",
		"`delete_nonempty_projects = true`", "allows the provider to submit deletion")
	requirePageText(t, root, "docs/resources/project.md",
		"warns when it cannot list the project's holdings", "names any remaining objects it finds")
	requirePageText(t, root, "docs/index.md", "references or `depends_on`")
	for _, name := range []string{"internal/provider/provider.go", "internal/provider/project_holdings.go"} {
		requirePageText(t, root, name, "only when resource references or `depends_on`", "create that graph edge")
	}
	if page := requirePageText(t, root, "docs/public-compatibility.md"); strings.Contains(page, "skips the holdings check") {
		t.Error("the legacy-region guidance still says the override skips the holdings check")
	}
}

func TestProjectDestroyOrderNeedsAGraphEdge(t *testing.T) {
	cli, err := exec.LookPath("terraform")
	if err != nil {
		t.Skip("terraform isn't installed")
	}
	for _, tc := range []struct {
		name, groupInput string
		dependsOn        bool
		wantEdge         bool
	}{
		{"literal IDs", `"group"`, false, false},
		{"reference", "terraform_data.project.id", false, true},
		{"depends_on", `"group"`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config := "resource \"terraform_data\" \"group\" {\n  input = " + tc.groupInput + "\n"
			if tc.dependsOn {
				config += "  depends_on = [terraform_data.project]\n"
			}
			config += "}\n"
			config += `resource "terraform_data" "project" { input = "project" }` + "\n"
			if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) string {
				t.Helper()
				cmd := exec.Command(cli, args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "TF_IN_AUTOMATION=1")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("terraform %s: %v\n%s", strings.Join(args, " "), err, out)
				}
				return string(out)
			}
			run("init", "-input=false", "-no-color")
			run("apply", "-auto-approve", "-input=false", "-no-color")
			run("plan", "-destroy", "-out=destroy.plan", "-input=false", "-no-color")
			graph := run("graph", "-plan=destroy.plan")
			edge := `terraform_data.project (destroy)" -> "[root] terraform_data.group (destroy)`
			if got := strings.Contains(graph, edge); got != tc.wantEdge {
				t.Errorf("project-to-group edge present = %t, want %t:\n%s", got, tc.wantEdge, graph)
			}
		})
	}
}

func TestDemoGuideDocumentsDisposableDirectory(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/guides/local-demo.md", "disposable", "Before any cleanup")
	for _, name := range []string{".terraform", ".terraform.lock.hcl", "terraform.tfstate", "terraform.tfstate.backup"} {
		if !strings.Contains(page, "`"+name+"`") {
			t.Errorf("the cleanup list doesn't name %s", name)
		}
	}
}

func TestTheAdoptOnlyGuideUsesTheTestedModule(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	doc, err := os.ReadFile(filepath.Join(root, "docs", "guides", "import.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "```hcl\n"+testutil.AdoptOnlyModule()+"```") {
		t.Fatal("the guide's adopt-only HCL differs from the module the acceptance tests execute")
	}
	for page, promises := range map[string][]string{
		"guides/import.md": {
			"Each create token must belong to exactly one state",
			"both states can delete the cluster",
			"A create kept after a timeout or unconfirmed read can fail later.",
			"While evidence is pending, a normal `on_failed = \"wait\"` plan schedules an in-place update",
			"The next normal plan then replaces the cluster. A create that was cancelled is replaced the same way.",
			"The provider replaces a failed cluster only if something proves that its create is what failed.",
			"Without proof, the apply waits for the cluster to recover, then fails and says what to do.",
			"A readback that answers no UID warns and records no failure",
			"If the final read returns another UID, the create returns the identity error under any `on_create_timeout`",
		},
		"resources/kubernetes_cluster.md": {
			"operation completion time", "Missing execution ID or completion time",
			"Terraform's own `-replace` and taint-driven replacement are outside that guard",
			"A create kept after a timeout or unconfirmed read can fail later.",
			"While evidence is pending, a normal `on_failed = \"wait\"` plan schedules an in-place update",
			"Once recorded, the next normal plan can immediately propose replacement only if the original execution, UID, operation completion time and `failed` state still match.",
			"A final 404 clears the row with or without a durable token.",
			"With `adopt_only`, that apply records the cluster and sends nothing.",
			"Without a durable token, the rejected readback keeps the verified UID and Terraform marks the row tainted.",
		},
	} {
		raw, err := os.ReadFile(filepath.Join(root, "docs", filepath.FromSlash(page)))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(raw)), " ")
		for _, promise := range promises {
			if !strings.Contains(text, promise) {
				t.Errorf("%s doesn't say %q", page, promise)
			}
		}
	}
}

func TestAPIWalkthroughPaths(t *testing.T) {
	t.Parallel()
	page, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "guides", "walkthrough-api.md"))
	if err != nil {
		t.Fatal(err)
	}
	paths, err := walkthrough.APIPaths(string(page), "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if !strings.Contains(p, "=http://127.0.0.1:1\n") || !strings.Contains(p, `"$FAKE_CLIENT_SECRET"`) || strings.Contains(p, "read -rs") ||
			strings.Contains(p, "<") || strings.Contains(p, "sleep 30") {
			t.Errorf("a path still has what a reader fills in, or the page's wait:\n%s", p)
		}
	}
	if !strings.Contains(paths["cancel"], "cancelling") || strings.Contains(paths["lifecycle"], "cancelling") {
		t.Error("only the cancel path cancels")
	}
	for refusal, edit := range map[string]func(string) string{
		"9 of them": func(s string) string { return s },
		"8 of them": func(s string) string { return strings.Replace(s, "```sh\n", "```text\n", 1) },
		"step 1 no longer says \"export": func(s string) string {
			name := provider.EnvVar("ENDPOINT")
			return strings.Replace(s, "export "+name+`="https://<the gateway's host>"`, "unset "+name, 1)
		},
		"no longer says": func(s string) string { return strings.Replace(s, "<region id>", "<a region>", 1) },
		"no longer reads the": func(s string) string {
			return strings.Replace(s, "read -rs "+provider.EnvVar("CLIENT_SECRET"), "read -r "+provider.EnvVar("CLIENT_SECRET"), 1)
		},
	} {
		_, err := walkthrough.APIPaths(edit(string(page)), "u")
		if (refusal == "9 of them") != (err == nil) || (err != nil && !strings.Contains(err.Error(), refusal)) {
			t.Errorf("%s: %v", refusal, err)
		}
	}
}

func TestWalkthroughPageMatchesExamples(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	for guide, examples := range map[string][]string{
		"walkthrough-hardware":             {"look", "cluster", "cluster-own-project", "nodes"},
		"walkthrough-hardware-network":     {"network"},
		"walkthrough-hardware-full":        {"full"},
		"walkthrough-hardware-local-build": {"setup.sh", "walkthrough.sh"},
	} {
		checkWalkthroughExampleLinks(t, root, guide, examples)
	}
	// terraform.tfvars ships empty, so nobody applies someone else's ids, and the plan refuses until it's filled in.
	shipsValue := regexp.MustCompile(`(?m)^(prefix|region|project|organization|cluster_type|allowed_cidrs?|webhook_url) += +\[? *"[^"]`)
	for _, d := range []string{"cluster", "cluster-own-project", "nodes", "network", "full"} {
		if body, err := os.ReadFile(filepath.Join(root, "examples", "walkthrough", d, "terraform.tfvars")); err != nil || shipsValue.Match(body) {
			t.Errorf("examples/walkthrough/%s/terraform.tfvars ships a value, or can't be read: %v", d, err)
		}
	}
}

func checkWalkthroughExampleLinks(t *testing.T, root, guide string, examples []string) {
	t.Helper()
	page := requirePageText(t, root, "docs/guides/"+guide+".md")
	for _, example := range examples {
		path := "examples/walkthrough/" + example
		file := path
		if !strings.HasSuffix(example, ".sh") {
			path += "/"
			file = path + "main.tf"
		}
		if !strings.Contains(page, path) {
			t.Errorf("%s.md must name %s", guide, path)
		}
		if _, err := os.Stat(filepath.Join(root, file)); err != nil {
			t.Errorf("%s is missing: %v", file, err)
		}
	}
}

func TestFailedClusterRetryGuidance(t *testing.T) {
	t.Parallel()
	for path, promises := range map[string][]string{
		"docs/guides/apply-lifecycle.md": {
			"There is no row, and the object of an earlier run has failed. The apply sends it nothing and fails.",
			"If the platform shows that the create is what failed, state records the object, and the next plan replaces it.",
			"It records nothing and replaces nothing, and the error says what to do.",
			"A later change to an object in state failed. The object isn't replaced.",
			"To record a failed cluster only before teardown, use the [import guide's adopt-only flow](import.md#recover-a-cluster-after-a-lost-runner).",
			"Without one of these, the plan warns and the apply fails with \"already exists\".",
			"| The object's create token tag equals `create_token` | Clusters, networks, subnets, security groups and VPC peerings |",
		},
		"templates/guides/import.md.tmpl": {
			"If the object has failed, see [what the next apply does](apply-lifecycle.md#when-the-object-has-failed).",
			"To record a failed cluster only before teardown, set `adopt_only = true` and use the flow below.",
			"A cluster needs its original `id` and `create_token` on retry.",
			"Without a `create_token`, the apply fails with \"already exists\" and gives the `adopt_uid` line that takes the object over.",
		},
	} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			text := guideText(t, path)
			for _, want := range promises {
				if !strings.Contains(text, want) {
					t.Errorf("%s doesn't contain %q", path, want)
				}
			}
			for _, old := range []string{"needs `on_create_timeout = \"keep\"` on a normal retry", "without durable create proof needs import"} {
				if strings.Contains(text, old) {
					t.Errorf("%s still says %q", path, old)
				}
			}
		})
	}
}

func guideText(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), path))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(string(raw)), " ")
}

func TestClusterAdoptOnlyNeedsNoImport(t *testing.T) {
	cluster, ok := findSurface("resource", provider.ResourceName("kubernetes_cluster"))
	if !ok {
		t.Fatal("missing cluster schema")
	}
	for key, phrases := range map[string][]string{
		"adopt_only":   {"sends no create, update or delete", "saves a row whose `uid` is null", "It needs no import", "With a row in state, the row's `uid` decides"},
		"create_token": {"an apply with `adopt_only` records the cluster that has this token, even a `failed` one"},
	} {
		doc := cluster.Attributes[key].Doc
		for _, phrase := range phrases {
			if !strings.Contains(doc, phrase) {
				t.Errorf("%s lacks %q", key, phrase)
			}
		}
		requirePageText(t, repoRoot(t), "docs/resources/kubernetes_cluster.md", doc)
	}
}

func TestClusterSSHReplacementCommand(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/resources/kubernetes_cluster.md",
		"set `allow_replace = true`, run `terraform apply -replace='<address>'`, then remove `allow_replace`")
	if strings.Contains(page, "-replace='<address>'=<address>") {
		t.Error("the cluster replacement command repeats its address")
	}
}

func TestReplacementGuideQualifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path string
		want []string
	}{
		{
			path: "docs/guides/apply-lifecycle.md",
			want: []string{
				"By default, replacement deletes the old store and its data before creating an empty one.",
				"`create_before_destroy = true`",
				"distinct destination ID",
				"the provider blocks replacements it marks for a file store",
				"`replace_triggered_by`",
				"`-replace`",
				"bypass the `allow_replace` guard",
			},
		},
		{
			path: "templates/guides/import.md.tmpl",
			want: []string{
				"By default, apply deletes the existing resource before creating another.",
				"`create_before_destroy = true`",
				"either order deletes the old store's data",
			},
		},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(repoRoot(t), tc.path))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(raw), want) {
					t.Errorf("%s doesn't contain %q", tc.path, want)
				}
			}
		})
	}
}

func adoptOnlyModuleBody(t *testing.T) *hclsyntax.Body {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(testutil.AdoptOnlyModule()), "adopt-only.tf", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok || body == nil {
		t.Fatalf("adopt-only.tf: expected a non-nil *hclsyntax.Body, got %T", file.Body)
	}
	return body
}

func TestAdoptionUsesOnlyTheModuleVariable(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile(filepath.Join(repoRoot(t), "docs/guides/import.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(doc), "## Recover a cluster after a lost runner")
	section, _, _ = strings.Cut(section, "\n## ")
	if !ok || strings.Contains(section, "jq") || strings.Contains(section, "terraform show") {
		t.Fatal("adoption must work without a saved-plan filter")
	}
	required := map[string]bool{"resource": true}
	for _, block := range adoptOnlyModuleBody(t).Blocks {
		switch block.Type {
		case "data", "import", "moved":
			t.Errorf("the module has a block of type %q. One plain resource is all a teardown needs", block.Type)
		}
		if !required[block.Type] {
			continue
		}
		if block.Body.Attributes["for_each"] != nil {
			t.Error("the module's cluster has a key, so a cluster at the plain address would need a move")
		}
		attr := block.Body.Attributes["adopt_only"]
		if attr == nil {
			t.Fatalf("%s has no adopt_only setting", block.Type)
		}
		for _, adopt := range []bool{false, true} {
			ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
				"var": cty.ObjectVal(map[string]cty.Value{"adopt_only": cty.BoolVal(adopt)}),
			}}
			if got, d := attr.Expr.Value(ctx); d.HasErrors() || !got.RawEquals(cty.BoolVal(adopt)) {
				t.Errorf("%s adopt_only=%t: got %#v, diagnostics %v", block.Type, adopt, got, d)
			}
		}
		delete(required, block.Type)
	}
	if len(required) > 0 {
		t.Errorf("missing module blocks: %v", required)
	}
}

func TestRecoveryDisplayName(t *testing.T) {
	t.Parallel()
	for _, block := range adoptOnlyModuleBody(t).Blocks {
		if block.Type != "resource" {
			continue
		}
		attr := block.Body.Attributes["display_name"]
		if attr == nil {
			t.Fatal("normal creation lost its display name")
		}
		for _, adopt := range []bool{true, false} {
			ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
				"var": cty.ObjectVal(map[string]cty.Value{"adopt_only": cty.BoolVal(adopt)}),
			}}
			got, d := attr.Expr.Value(ctx)
			if d.HasErrors() || !got.RawEquals(cty.StringVal("acceptance")) {
				t.Errorf("adopt_only=%t: display_name = %#v, diagnostics %v", adopt, got, d)
			}
		}
		return
	}
	t.Fatal("no cluster resource in the guide module")
}

func TestPinnedExampleRequiresEachWorkerCount(t *testing.T) {
	body := repoHCL(t, repoRoot(t), "examples/data-sources/k0rdent_cluster_type_versions/data-source.tf")
	pool := func(id, role string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"id": cty.StringVal(id), "role": cty.StringVal(role)})
	}
	snapshot := cty.ObjectVal(map[string]cty.Value{"node_pools": cty.TupleVal([]cty.Value{
		pool("control-plane", "control-plane"), pool("system", "worker"), pool("gpu", "worker"),
	})})
	data := cty.ObjectVal(map[string]cty.Value{
		"k0rdent_cluster_type_version": cty.ObjectVal(map[string]cty.Value{"selected": snapshot}),
	})
	var workers cty.Value
	for _, block := range body.Blocks {
		if block.Type == "locals" && block.Body.Attributes["worker_pools"] != nil {
			workers = hclValue(t, block.Body.Attributes["worker_pools"].Expr, map[string]cty.Value{"data": data}, nil)
		}
	}
	if workers == cty.NilVal {
		t.Fatal("missing worker_pools")
	}
	nodePool := hclBlock(t, body, "resource", "pinned").Body.Attributes["node_pool"]
	if nodePool == nil {
		t.Fatal("missing node_pool")
	}
	expr := nodePool.Expr
	counts := map[string]cty.Value{"system": cty.NumberIntVal(2), "gpu": cty.NumberIntVal(0)}
	ctx := &hcl.EvalContext{
		Variables: map[string]cty.Value{
			"local": cty.ObjectVal(map[string]cty.Value{"worker_pools": workers}),
			"var":   cty.ObjectVal(map[string]cty.Value{"worker_counts": cty.MapVal(counts)}),
		},
		Functions: map[string]function.Function{"keys": stdlib.KeysFunc},
	}
	got, diags := expr.Value(ctx)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	want := cty.ObjectVal(map[string]cty.Value{
		"system": cty.ObjectVal(map[string]cty.Value{"node_count": cty.NumberIntVal(2)}),
		"gpu":    cty.ObjectVal(map[string]cty.Value{"node_count": cty.NumberIntVal(0)}),
	})
	if !got.RawEquals(want) {
		t.Fatalf("unexpected worker counts: %#v", got)
	}
	delete(counts, "gpu")
	ctx.Variables["var"] = cty.ObjectVal(map[string]cty.Value{"worker_counts": cty.MapVal(counts)})
	if _, diags := expr.Value(ctx); !diags.HasErrors() {
		t.Fatal("missing GPU count allowed a platform default")
	}
}

func TestDocumentedReadinessLimits(t *testing.T) {
	root := repoRoot(t)
	kinds := make(map[string]bool)
	for _, name := range matrixResources(t) {
		kinds[name] = true
	}
	checkReadinessKinds(t, root, "docs/guides/known-limitations.md", kinds)

	timeout := regexp.MustCompile("(?m)^- `([^\x60]+)` \\(default `([^\x60]+)`\\)\\.")
	defaults := map[string]map[string]string{}
	sectionsByPage, err := schemadocs.PageSections(t.Context(), provider.New("docs")(), os.DirFS(filepath.Join(root, "templates/_partials")), schemaprose.Timeouts{
		Default:              schemaprose.ShortDuration(provider.DefaultOperationTimeout),
		LongDefault:          schemaprose.ShortDuration(provider.DefaultLongOperationTimeout),
		ClusterUpdateDefault: schemaprose.ShortDuration(provider.DefaultClusterUpdateTimeout),
		Env:                  provider.EnvVar("OPERATION_TIMEOUT"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for page, sections := range sectionsByPage {
		_, timeouts, ok := strings.Cut(sections, "## Timeouts\n")
		if !ok {
			continue
		}
		timeouts, _, _ = strings.Cut(timeouts, "\n## ")
		for _, match := range timeout.FindAllStringSubmatch(timeouts, -1) {
			if defaults[page] == nil {
				defaults[page] = map[string]string{}
			}
			defaults[page][match[1]] = match[2]
		}
	}
	if len(defaults) == 0 {
		t.Fatal("no timeout defaults found in the schema reference")
	}
	checkTimeoutProvenance(t, root, "docs/guides/performance.md", defaults)
}

func checkReadinessKinds(t *testing.T, root, name string, kinds map[string]bool) {
	t.Helper()
	page := requirePageText(t, root, name, "## Outcomes first known at apply")
	_, outcomes, _ := strings.Cut(page, "## Outcomes first known at apply")
	outcomes, _, _ = strings.Cut(outcomes, "\n## ")
	require := fmt.Sprintf("**%d managed resource kinds**", len(kinds))
	if !strings.Contains(outcomes, require) {
		t.Errorf("%s: need %s", name, require)
	}
	row := regexp.MustCompile("(?m)^\\| `(k0rdent_[a-z_]+)` \\| ([^|]+) \\|$")
	seen := map[string]bool{}
	for _, match := range row.FindAllStringSubmatch(outcomes, -1) {
		kind := match[1]
		if seen[kind] || !kinds[kind] || strings.TrimSpace(match[2]) == "" {
			t.Errorf("%s: duplicate, untracked or unexplained kind %s", name, kind)
		}
		seen[kind] = true
	}
	for kind := range kinds {
		if !seen[kind] {
			t.Errorf("%s: missing outcome for %s", name, kind)
		}
	}
}

func checkTimeoutProvenance(t *testing.T, root, name string, defaults map[string]map[string]string) {
	t.Helper()
	page := requirePageText(t, root, name, "## Operation timeout defaults")
	row := regexp.MustCompile("(?m)^\\| \\[[^\\]]+\\]\\((?:\\.\\./)?([^#)]+)\\.md#timeouts\\) \\| `([^\x60]+)` \\| `([^\x60]+)` \\| ([^|]+) \\|$")
	published := regexp.MustCompile(`\b\d+(?:\.\d+)?\s+(?:seconds?|minutes?|hours?).*\]\(https://[^)]+\)`)
	seen := map[[2]string]bool{}
	for _, match := range row.FindAllStringSubmatch(page, -1) {
		surface, op, duration, source := match[1], match[2], match[3], match[4]
		key := [2]string{surface, op}
		if want := defaults[surface][op]; seen[key] || want != duration {
			t.Errorf("%s: %s %s has default %q, schema has %q or the row is duplicated", name, surface, op, duration, want)
		}
		seen[key] = true
		if source != "No published figure" && !published.MatchString(source) {
			t.Errorf("%s: %s %s needs a linked timing figure or explicit absence", name, surface, op)
		}
	}
	for surface, ops := range defaults {
		for op := range ops {
			if !seen[[2]string{surface, op}] {
				t.Errorf("%s: missing timeout for %s %s", name, surface, op)
			}
		}
	}
}
