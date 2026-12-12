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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

// Checks that hold a serviceability page to the files it describes. A page
// that names the contract the client is generated from goes stale when the
// client is regenerated against a different release.

// contractRelease is a k0rdent API release tag as a page names one.
var contractRelease = regexp.MustCompile(`\bv\d+\.\d+\.\d+-[a-z]+\.\d+\b|\bv1\.\d+\.\d+\b`)

// clientVersion is a client version a page names in prose, from when the
// client was a separate module pinned by version.
var clientVersion = regexp.MustCompile(`client version\W+(v\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?)\b`)

// clientCommit is a client commit a page names, from when the client was
// pinned by commit.
var clientCommit = regexp.MustCompile(`client commit\W+([0-9a-f]{40})\b`)

// clientContractIsNamed asserts that the page at doc names release, the
// contract the client in internal/k0rdent is generated from, and no other
// contract. No page under docs/ may name a client version or a client commit:
// the client is generated in this repository, so either is stale. A
// regenerate from a newer contract that leaves the prose on the old one fails
// here.
func clientContractIsNamed(root, doc, release string) error {
	page, err := os.ReadFile(filepath.Join(root, doc)) //nolint:gosec // a path inside this repository
	if err != nil {
		return fmt.Errorf("read %s: %w", doc, err)
	}
	if problems := proseMatchesTheContract(root, doc, string(page), release); len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

// clientContract is the contract release internal/k0rdent/spec/SOURCE.json
// records the client's spec was cut from.
func clientContract(t *testing.T, root string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "internal", "k0rdent", "spec", "SOURCE.json")) //nolint:gosec // a path inside this repository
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
func proseMatchesTheContract(root, doc, page, release string) []string {
	var problems []string
	if !strings.Contains(page, release) {
		problems = append(problems, fmt.Sprintf("%s doesn't name %s, the contract the client is generated from", doc, release))
	}
	for _, named := range contractRelease.FindAllString(page, -1) {
		if named != release {
			problems = append(problems, fmt.Sprintf("%s names contract %s, and the client is generated from %s",
				doc, named, release))
		}
	}
	pages, err := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	if err != nil {
		return append(problems, err.Error())
	}
	for _, path := range pages {
		raw, err := os.ReadFile(path) //nolint:gosec // a path inside this repository
		if err != nil {
			return append(problems, err.Error())
		}
		for _, m := range clientVersion.FindAllStringSubmatch(string(raw), -1) {
			problems = append(problems, fmt.Sprintf("docs/%s names client version %s, and the client is generated "+
				"in internal/k0rdent", filepath.Base(path), m[1]))
		}
		for _, m := range clientCommit.FindAllStringSubmatch(string(raw), -1) {
			problems = append(problems, fmt.Sprintf("docs/%s names client commit %s, and the client is generated "+
				"in internal/k0rdent", filepath.Base(path), m[1]))
		}
	}
	return problems
}

func TestTheClientContractIsNamed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"named", map[string]string{
			"docs/support-matrix.md": "the client in internal/k0rdent, generated from v1.3.0-dev.4",
		}, ""},
		{"a page naming an older contract", map[string]string{
			"docs/support-matrix.md": "v1.3.0-dev.4, then **v1.3.0-dev.3**",
		}, "docs/support-matrix.md names contract v1.3.0-dev.3, and the client is generated from v1.3.0-dev.4"},
		{"a page naming no contract", map[string]string{
			"docs/support-matrix.md": "the client",
		}, "docs/support-matrix.md doesn't name v1.3.0-dev.4"},
		{"another page still naming a client version", map[string]string{
			"docs/support-matrix.md":  "generated from v1.3.0-dev.4",
			"docs/release-signing.md": "builds against the client version\n`v0.1.0`, from",
		}, "docs/release-signing.md names client version v0.1.0"},
		{"a page still naming a client commit", map[string]string{
			"docs/support-matrix.md":  "generated from v1.3.0-dev.4",
			"docs/release-signing.md": "the pinned client commit `8bca31ed9bba55263b3e57b654ec7aa3f940fd00`",
		}, "docs/release-signing.md names client commit 8bca31ed9bba55263b3e57b654ec7aa3f940fd00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := clientContractIsNamed(writeTree(t, tc.files), "docs/support-matrix.md", "v1.3.0-dev.4")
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
	if err := clientContractIsNamed(root, "docs/support-matrix.md", clientContract(t, root)); err != nil {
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
	raw, err := os.ReadFile(filepath.Join(root, name)) //nolint:gosec // a path inside this repository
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
	raw, err := os.ReadFile(filepath.Join(root, name)) //nolint:gosec // a path inside this repository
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
	requirePageText(t, repoRoot(t), "docs/performance.md", "restored target and nightly run", "da0afb34", "current regression check",
		"historical `da0afb34` measurements", "Local fake (3ms a request)", "same historical baseline", "not a measurement of the current build")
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
	for _, name := range []string{"kubernetes_cluster", "networks", "share_types", "subnet", "project_quota"} {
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
		raw, err := os.ReadFile(filepath.Join(root, name)) //nolint:gosec // a path inside this repository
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
	page := requirePageText(t, repoRoot(t), "docs/adr/0004-create-ownership.md", "generated IDs and confirmed ownership",
		"For a resource that accepts an `id`, every create names it", "configured ID", "server-assigned UUID", "list-and-import")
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

func TestProjectDestroyDocsRequireRegionAndGraphEdges(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/public-compatibility.md", "resource references or `depends_on`", "graph dependencies",
		"checks every region that can hold projects", "instead of using the",
		"`delete_nonempty_projects = true`", "allows deletion after the checks")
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
	page := requirePageText(t, repoRoot(t), "docs/local-demo.md", "disposable", "Before any cleanup")
	for _, name := range []string{".terraform", ".terraform.lock.hcl", "terraform.tfstate", "terraform.tfstate.backup"} {
		if !strings.Contains(page, "`"+name+"`") {
			t.Errorf("the cleanup list doesn't name %s", name)
		}
	}
}

func TestTheAdoptOnlyGuideUsesTheTestedModule(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	doc, err := os.ReadFile(filepath.Join(root, "templates", "guides", "import.md.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	config := testutil.AdoptOnlyConfig(provider.ResourceName("kubernetes_cluster"),
		"/v1/regions/us-texas-1/compute/cluster-types/gpu-training", "gpu-workers")
	if !strings.Contains(string(doc), strings.TrimSpace(config)) {
		t.Fatal("the guide's adopt-only HCL differs from the module the acceptance tests execute")
	}
	for page, promises := range map[string][]string{
		"guides/import.md": {
			"A create kept after a timeout or unconfirmed read can fail later.",
			"The next plan proposes an in-place update.",
			"The following plan calls for replacement.",
			"A readback that answers another UID or none warns the same way",
		},
		"resources/kubernetes_cluster.md": {
			"operation completion time", "missing execution ID or completion time",
			"Terraform's own `-replace` and taint-driven replacement are outside that guard",
			"A create kept after a timeout or unconfirmed read can fail later.",
			"The next plan proposes an in-place update.",
			"A subsequent plan calls for replacement.",
			"a read that answers another UID or none, which is never recorded as a failure",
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
	page, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "walkthrough-api.md"))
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
			return strings.Replace(s, "export "+name+"=https://<the gateway's host>", "unset "+name, 1)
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
	page, err := os.ReadFile(filepath.Join(root, "docs", "walkthrough-hardware.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"look", "cluster", "cluster-own-project", "nodes", "network", "full", "setup.sh", "walkthrough.sh"} {
		if !strings.Contains(string(page), "examples/walkthrough/"+d) {
			t.Errorf("the page never names examples/walkthrough/%s", d)
		}
		if _, err := os.Stat(filepath.Join(root, "examples", "walkthrough", d, "main.tf")); err != nil && !strings.HasSuffix(d, ".sh") {
			t.Errorf("examples/walkthrough/%s/main.tf is missing", d)
		}
	}
	// terraform.tfvars ships empty, so nobody applies someone else's ids, and the plan refuses until it's filled in.
	shipsValue := regexp.MustCompile(`(?m)^(prefix|region|project|organization|cluster_type|allowed_cidrs?|webhook_url) += +\[? *"[^"]`)
	for _, d := range []string{"cluster", "cluster-own-project", "nodes", "network", "full"} {
		if body, err := os.ReadFile(filepath.Join(root, "examples", "walkthrough", d, "terraform.tfvars")); err != nil || shipsValue.Match(body) { //nolint:gosec // the tree's own example
			t.Errorf("examples/walkthrough/%s/terraform.tfvars ships a value, or can't be read: %v", d, err)
		}
	}
}
