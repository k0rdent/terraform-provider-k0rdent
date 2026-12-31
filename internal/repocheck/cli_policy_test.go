package repocheck

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// The Terraform and OpenTofu versions CI tests follow one policy, and the
// nightly's make cli-releases-check works out what it says today from each
// project's release records. A hold's rule applies here as everywhere:
// nothing HashiCorp released on or after 2026-12-05 until the end condition
// in holds_test.go is met. Dependabot holds every
// HashiCorp update because it can't filter by date. This policy can, so it
// holds Terraform releases from then on and still moves to an older one.
// For each CLI, the versions are:
//
//   - its oldest supported release, if it has one. Terraform's is
//     oldestTerraform, which a large deployment pins. OpenTofu has none.
//   - the newest patch of each of the two newest minors, counting only
//     stable releases at least minReleaseAge old, none that a hold in
//     holds_test.go covers, and none the provider refuses.
//
// What the policy expects moves with the date, so a pull request never runs
// that check. TESTING.md says how to move the pins when it reports drift.

// oldestTerraform is the oldest Terraform release the provider supports. The
// testacc job's attribute record runs on it, and moving it means moving
// those conditions in ci.yml too, which TestTerraformAcceptanceKeepsTheAttributeAndHCLChecks
// holds.
const oldestTerraform = "1.15.5"

// refusedTerraform are Terraform releases the provider refuses: 1.16.0 to
// 1.16.4 can empty the state file when a run is interrupted
// (hashicorp/terraform#39287), and hardware mode refuses them.
var refusedTerraform = regexp.MustCompile(`^1\.16\.[0-4]$`)

// cliRelease is one release of a CLI, as its project's release record has it.
type cliRelease struct {
	version   string
	published time.Time
}

// cliPolicy is how one CLI's releases are read and chosen.
type cliPolicy struct {
	name, key string
	oldest    string
	refused   *regexp.Regexp
	pages     func(page int, after string) string
	parse     func([]byte) ([]cliRelease, error)
}

var cliPolicies = []cliPolicy{
	{
		name: "Terraform", key: "terraform", oldest: oldestTerraform, refused: refusedTerraform,
		// HashiCorp's releases API, newest first, 20 a page, paged by the
		// last release's creation time.
		pages: func(_ int, after string) string {
			u := "https://api.releases.hashicorp.com/v1/releases/terraform?limit=20"
			if after != "" {
				u += "&after=" + url.QueryEscape(after)
			}
			return u
		},
		parse: func(raw []byte) ([]cliRelease, error) {
			var page []struct {
				Version string    `json:"version"`
				Created time.Time `json:"timestamp_created"`
			}
			err := json.Unmarshal(raw, &page)
			var out []cliRelease
			for _, r := range page {
				out = append(out, cliRelease{r.Version, r.Created})
			}
			return out, err
		},
	},
	{
		name: "OpenTofu", key: "tofu",
		// OpenTofu's GitHub releases, newest first.
		pages: func(page int, _ string) string {
			return fmt.Sprintf("https://api.github.com/repos/opentofu/opentofu/releases?per_page=40&page=%d", page)
		},
		parse: func(raw []byte) ([]cliRelease, error) {
			var page []struct {
				Tag       string    `json:"tag_name"`
				Published time.Time `json:"published_at"`
				Draft     bool      `json:"draft"`
			}
			err := json.Unmarshal(raw, &page)
			var out []cliRelease
			for _, r := range page {
				if !r.Draft {
					out = append(out, cliRelease{strings.TrimPrefix(r.Tag, "v"), r.Published})
				}
			}
			return out, err
		},
	},
}

// heldBy is the hold that covers a release of cli, if one does: the hold
// names the CLI, and the release came out on or after the hold began.
func heldBy(cli string, r cliRelease, holds []hold) (hold, bool) {
	h, ok := cliHold(cli, holds)
	return h, ok && !r.published.Before(h.since)
}

// expectedVersions is what the policy says p's matrix holds at now, in
// version order, and a note for each newer stable release it passed over
// and why.
func (p cliPolicy) expectedVersions(releases []cliRelease, now time.Time, holds []hold) (want, notes []string) {
	newest := map[string]cliRelease{}
	for _, r := range releases {
		if !exactVersion.MatchString(r.version) {
			continue
		}
		h, held := heldBy(p.key, r, holds)
		switch {
		case p.refused != nil && p.refused.MatchString(r.version):
			continue
		case held:
			notes = append(notes, fmt.Sprintf("%s %s is held by the %s hold until it's lifted. Its review date is %s", p.name, r.version, h.vendor, h.review.Format(time.DateOnly)))
			continue
		case now.Sub(r.published) < minReleaseAge:
			notes = append(notes, fmt.Sprintf("%s %s can be tested from %s, a week after its release", p.name, r.version, r.published.Add(minReleaseAge).UTC().Format(time.RFC3339)))
			continue
		}
		minor := strings.Join(strings.Split(r.version, ".")[:2], ".")
		if cur, ok := newest[minor]; !ok || compareVersions(r.version, cur.version) > 0 {
			newest[minor] = r
		}
	}
	minors := make([]string, 0, len(newest))
	for m := range newest {
		minors = append(minors, m+".0")
	}
	slices.SortFunc(minors, compareVersions)
	for _, m := range minors[max(0, len(minors)-2):] {
		want = append(want, newest[strings.TrimSuffix(m, ".0")].version)
	}
	if p.oldest != "" && !slices.Contains(want, p.oldest) {
		want = append(want, p.oldest)
	}
	slices.SortFunc(want, compareVersions)
	if len(want) > 0 {
		notes = slices.DeleteFunc(notes, func(n string) bool { return compareVersions(strings.Fields(n)[1], want[len(want)-1]) <= 0 })
	}
	return want, notes
}

// matrixOf is the explicit version list in the acceptance job for key. A
// matrix with include or exclude has no single explicit set of legs.
func matrixOf(workflow []byte, key string) ([]string, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(workflow, &doc); err != nil || len(doc.Content) == 0 {
		return nil, false
	}
	jobName := map[string]string{"terraform": "testacc", "tofu": "testacc-opentofu"}[key]
	job := mappingValue(mappingValue(doc.Content[0], "jobs"), jobName)
	matrix := mappingValue(mappingValue(job, "strategy"), "matrix")
	versions := mappingValue(matrix, key)
	exclude := mappingValue(matrix, "exclude")
	pathExclusion := "${{ fromJSON(needs.changes.outputs.exclude)['" + jobName + "'] }}"
	if matrix == nil || versions == nil || versions.Kind != yaml.SequenceNode ||
		mappingValue(matrix, "include") != nil || exclude != nil && exclude.Value != pathExclusion {
		return nil, false
	}
	var listed []string
	for _, version := range versions.Content {
		if version.Kind != yaml.ScalarNode {
			return nil, false
		}
		listed = append(listed, version.Value)
	}
	slices.SortFunc(listed, compareVersions)
	return listed, true
}

// cliPolicyProblems holds ci.yml's matrices to what the policy expects at
// now from each CLI's releases, and returns a line for each that matches
// and a note for each release passed over.
func cliPolicyProblems(workflow []byte, releases map[string][]cliRelease, now time.Time, holds []hold) (problems, passes []string) {
	for _, p := range cliPolicies {
		want, notes := p.expectedVersions(releases[p.key], now, holds)
		passes = append(passes, notes...)
		if len(want) == 0 || (p.oldest == "" && len(want) < 2) || (p.oldest != "" && len(want) < 3) {
			problems = append(problems, fmt.Sprintf("%s's release record has too few releases the policy can use: %q", p.name, want))
			continue
		}
		have, ok := matrixOf(workflow, p.key)
		if !ok {
			problems = append(problems, fmt.Sprintf("no %s: [...] matrix in ci.yml", p.key))
			continue
		}
		if !slices.Equal(have, want) {
			problems = append(problems, fmt.Sprintf("the policy has %s at %s today, and ci.yml's acceptance matrix tests %s. "+
				"Move the pins as TESTING.md says: the matrix to those versions, every other %s_version to the newest, and pin each with make cli-pin",
				p.name, strings.Join(want, " "), strings.Join(have, " "), p.key))
			continue
		}
		passes = append(passes, fmt.Sprintf("ci.yml tests %s at %s, what the policy has today", p.name, strings.Join(have, " ")))
	}
	return problems, passes
}

var cliReleaseSources = flag.String("cli-releases", "",
	`make cli-releases-check: "fetch" reads both projects' release records, or "TERRAFORM_JSON,TOFU_JSON" names them as files`)

// fetchReleases reads up to six pages of p's releases, newest first, which
// reaches back well past the two newest minors.
func (p cliPolicy) fetchReleases() ([]cliRelease, error) {
	var all []cliRelease
	after := ""
	for page := 1; page <= 6; page++ {
		raw, err := getURL(p.pages(page, after))
		if err != nil {
			return nil, err
		}
		releases, err := p.parse(raw)
		if err != nil {
			return nil, fmt.Errorf("%s's release record doesn't parse: %w", p.name, err)
		}
		if len(releases) == 0 {
			break
		}
		all = append(all, releases...)
		after = releases[len(releases)-1].published.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return all, nil
}

// The nightly's check. It reads both projects' release records and the
// clock, so only make cli-releases-check runs it. CI_WORKFLOW names another
// workflow than ci.yml.
func TestCLIVersionsFollowThePolicy(t *testing.T) {
	if *cliReleaseSources == "" {
		t.Skip("not run: make cli-releases-check runs it with -cli-releases")
	}
	releases := map[string][]cliRelease{}
	files := strings.Split(*cliReleaseSources, ",")
	for i, p := range cliPolicies {
		var err error
		switch {
		case *cliReleaseSources == "fetch":
			releases[p.key], err = p.fetchReleases()
		case len(files) == len(cliPolicies):
			var raw []byte
			if raw, err = os.ReadFile(files[i]); err == nil {
				releases[p.key], err = p.parse(raw)
			}
		default:
			t.Fatalf("-cli-releases is %q, not fetch or %d release files", *cliReleaseSources, len(cliPolicies))
		}
		if err != nil {
			t.Fatalf("couldn't read %s's releases: %v", p.name, err)
		}
	}
	workflow, err := os.ReadFile(cmp.Or(os.Getenv("CI_WORKFLOW"), filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml")))
	if err != nil {
		t.Fatal(err)
	}
	problems, passes := cliPolicyProblems(workflow, releases, time.Now(), holds)
	for _, p := range passes {
		t.Log(p)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// The policy offline, from release records written here: the week's edge to
// the second, a hold, the refused Terraform releases, pre-releases, version
// order, and the oldest supported release.
func TestCLIPolicyRefuses(t *testing.T) {
	t.Parallel()
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	terraform := []cliRelease{
		{"1.15.5", at("2026-05-27T14:53:40.804Z")}, {"1.15.9", at("2026-08-19T14:30:22Z")},
		{"1.16.4", at("2026-09-23T12:45:12Z")}, {"1.16.6", at("2026-10-14T09:32:40Z")}, {"1.16.7", at("2026-10-22T09:31:21Z")},
		{"1.17.0", at("2026-10-21T17:33:56Z")}, {"1.17.2", at("2026-11-11T11:57:56Z")},
		{"1.17.3", at("2026-12-02T13:43:53.934Z")},
		{"1.18.0-rc1", at("2026-11-20T10:00:00Z")},
	}
	tofu := []cliRelease{
		{"1.12.12", at("2026-11-05T19:09:15Z")}, {"1.12.13", at("2026-11-30T14:57:26Z")},
		{"1.13.9", at("2026-11-05T19:09:38Z")}, {"1.13.10", at("2026-11-23T19:10:12Z")}, {"1.13.11", at("2026-11-30T15:11:05Z")},
		{"1.14.0-beta1", at("2026-11-25T10:00:00Z")},
	}
	hashicorp := []hold{{vendor: "HashiCorp", since: at("2026-12-05T00:00:00Z"), review: at("2026-12-21T00:00:00Z"), clis: []string{"terraform"}}}
	workflow := func(tf, tofu string) []byte {
		return fmt.Appendf(nil, `jobs:
  testacc:
    strategy:
      matrix:
        terraform: [%s]
  testacc-opentofu:
    strategy:
      matrix:
        tofu: [%s]
`, tf, tofu)
	}
	check := func(what string, wf []byte, tf, tofuReleases []cliRelease, now time.Time, holds []hold, wants ...string) {
		t.Helper()
		problems, _ := cliPolicyProblems(wf, map[string][]cliRelease{"terraform": tf, "tofu": tofuReleases}, now, holds)
		if (len(wants) == 0) != (len(problems) == 0) {
			t.Fatalf("%s: problems %q", what, problems)
		}
		for _, want := range wants {
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
				t.Fatalf("%s: no problem says %q: %q", what, want, problems)
			}
		}
	}
	today := workflow(`"1.16.7", "1.17.2", "1.15.5"`, `"1.12.13", "1.13.11"`)

	// Today's matrix, on the day this was written.
	check("today", today, terraform, tofu, at("2026-12-07T16:00:00Z"), hashicorp)
	// Terraform 1.17.3 came out 2026-12-02T13:43:53.934Z, so it's a week old
	// at 2026-12-09T13:43:53.934Z and not a moment before.
	check("1.17.3 a millisecond short of a week", today, terraform, tofu, at("2026-12-09T13:43:53.933Z"), hashicorp)
	check("1.17.3 a week old", today, terraform, tofu, at("2026-12-09T13:43:53.934Z"), hashicorp,
		"the policy has Terraform at 1.15.5 1.16.7 1.17.3 today, and ci.yml's acceptance matrix tests 1.15.5 1.16.7 1.17.2")
	// A matrix that moved early is drift too.
	check("1.17.3 pinned early", workflow(`"1.16.7", "1.17.3", "1.15.5"`, `"1.12.13", "1.13.11"`), terraform, tofu, at("2026-12-08T00:00:00Z"), hashicorp,
		"the policy has Terraform at 1.15.5 1.16.7 1.17.2 today")
	// OpenTofu's week, to the second: 1.13.11 came out 2026-11-30T15:11:05Z,
	// and 1.12.13 at 14:57:26 the same day, so by then it's a week old.
	check("tofu a second short of a week", today, terraform, tofu, at("2026-12-07T15:11:04Z"), hashicorp,
		"the policy has OpenTofu at 1.12.13 1.13.10 today, and ci.yml's acceptance matrix tests 1.12.13 1.13.11")
	check("tofu a week old", today, terraform, tofu, at("2026-12-07T15:11:05Z"), hashicorp)

	// A Terraform release after the hold began stays out however old it is,
	// and comes in once the hold is gone.
	later := append(slices.Clone(terraform), cliRelease{"1.17.4", at("2026-12-06T10:00:00Z")}, cliRelease{"1.18.0", at("2026-12-10T10:00:00Z")})
	moved := workflow(`"1.16.7", "1.17.3", "1.15.5"`, `"1.12.13", "1.13.11"`)
	check("held releases", moved, later, tofu, at("2027-01-30T00:00:00Z"), hashicorp)
	check("the hold lifted", moved, later, tofu, at("2027-01-30T00:00:00Z"), nil,
		"the policy has Terraform at 1.15.5 1.17.4 1.18.0 today")
	// A hold on Terraform doesn't touch OpenTofu.
	check("the hold and OpenTofu", moved, later, append(slices.Clone(tofu), cliRelease{"1.13.12", at("2026-12-10T10:00:00Z")}), at("2027-01-30T00:00:00Z"), hashicorp,
		"the policy has OpenTofu at 1.12.13 1.13.12 today")

	// The refused releases are never chosen, even when nothing newer is out.
	refusedOnly := []cliRelease{{"1.15.5", at("2026-05-27T14:53:40Z")}, {"1.15.9", at("2026-08-19T14:30:22Z")}, {"1.16.3", at("2026-09-16T14:34:29Z")}, {"1.16.4", at("2026-09-23T12:45:12Z")}, {"1.17.0", at("2026-10-21T17:33:56Z")}}
	check("1.16.0 to 1.16.4", workflow(`"1.16.4", "1.17.0", "1.15.5"`, `"1.12.13", "1.13.11"`), refusedOnly, tofu, at("2026-12-07T00:00:00Z"), hashicorp,
		"the policy has Terraform at 1.15.5 1.15.9 1.17.0 today")
	// Version order, not text order.
	tens := append(slices.Clone(terraform), cliRelease{"1.16.10", at("2026-11-01T00:00:00Z")})
	check("1.16.10 after 1.16.9", today, tens, tofu, at("2026-12-07T16:00:00Z"), hashicorp,
		"the policy has Terraform at 1.15.5 1.16.10 1.17.2 today")
	// No records, or no matrix.
	check("no releases", today, nil, tofu, at("2026-12-07T16:00:00Z"), hashicorp, "Terraform's release record has too few releases")
	check("no matrices", []byte("jobs: {}\n"), terraform, tofu, at("2026-12-07T16:00:00Z"), hashicorp, "no terraform: [...] matrix", "no tofu: [...] matrix")

	// The notes say when a passed-over release can be tested, or that it's held.
	_, notes := cliPolicies[0].expectedVersions(later, at("2026-12-07T16:00:00Z"), hashicorp)
	for _, want := range []string{"Terraform 1.17.3 can be tested from 2026-12-09T13:43:53Z", "Terraform 1.17.4 is held by the HashiCorp hold", "Terraform 1.18.0 is held"} {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, want) }) {
			t.Errorf("no note says %q: %q", want, notes)
		}
	}
}

func TestAcceptance_MatrixJob(t *testing.T) {
	t.Parallel()
	workflow := []byte(`jobs:
  other:
    strategy:
      matrix:
        terraform: ["1.15.5", "1.16.7", "1.17.2"]
  testacc:
    strategy:
      matrix:
        terraform: ["1.16.7", "1.17.2"]
`)
	versions, ok := matrixOf(workflow, "terraform")
	if !ok {
		t.Fatal("the testacc matrix was rejected")
	}
	if slices.Contains(versions, oldestTerraform) {
		t.Fatalf("oldest Terraform counted from another job: %q", versions)
	}
}

func TestCLIRefusesMatrixModifiers(t *testing.T) {
	t.Parallel()
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	workflow := []byte(`jobs:
  testacc:
    strategy:
      matrix:
        terraform: ["1.15.5", "1.16.7", "1.17.2"]
        exclude:
          - terraform: "1.15.5"
  testacc-opentofu:
    strategy:
      matrix:
        tofu: ["1.12.13", "1.13.11"]
`)
	releases := map[string][]cliRelease{
		"terraform": {{version: "1.15.5", published: at("2026-05-27T14:53:40Z")}, {version: "1.16.7", published: at("2026-10-22T09:31:21Z")}, {version: "1.17.2", published: at("2026-11-11T11:57:56Z")}},
		"tofu":      {{version: "1.12.13", published: at("2026-11-30T14:57:26Z")}, {version: "1.13.11", published: at("2026-11-30T15:11:05Z")}},
	}
	problems, _ := cliPolicyProblems(workflow, releases, at("2026-12-07T16:00:00Z"), nil)
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "no terraform: [...] matrix") }) {
		t.Errorf("the policy accepted a matrix that excludes the oldest Terraform leg: %q", problems)
	}
	if versions, ok := matrixOf(workflow, "terraform"); ok && slices.Contains(versions, oldestTerraform) {
		t.Errorf("the oldest Terraform check still sees %s in the effective matrix %q", oldestTerraform, versions)
	}
}

// The release records parse as each project writes them.
func TestCLIReleaseRecordsParse(t *testing.T) {
	t.Parallel()
	tf, err := cliPolicies[0].parse([]byte(`[{"version": "1.17.3", "timestamp_created": "2026-12-02T13:43:53.934Z"}]`))
	if err != nil || len(tf) != 1 || tf[0].version != "1.17.3" || !tf[0].published.Equal(time.Date(2026, 12, 2, 13, 43, 53, 934e6, time.UTC)) {
		t.Fatalf("Terraform record read as %v, %v", tf, err)
	}
	tofu, err := cliPolicies[1].parse([]byte(`[{"tag_name": "v1.13.11", "published_at": "2026-11-30T15:11:05Z"}, {"tag_name": "v1.14.0", "published_at": "2026-12-01T00:00:00Z", "draft": true}]`))
	if err != nil || len(tofu) != 1 || tofu[0].version != "1.13.11" {
		t.Fatalf("OpenTofu record read as %v, %v", tofu, err)
	}
	if !strings.Contains(cliPolicies[0].pages(2, "2026-10-14T09:32:40.591Z"), "after=2026-10-14T09%3A32%3A40.591Z") {
		t.Fatal("the Terraform record isn't paged by the last release's time")
	}
}

func TestTerraformAcceptanceKeepsTheAttributeAndHCLChecks(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	have, ok := matrixOf(raw, "terraform")
	if !ok || !slices.Contains(have, oldestTerraform) {
		t.Fatalf("ci.yml's Terraform matrix %q does not hold %s", have, oldestTerraform)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string
				If  string
				Env map[string]string
			}
		}
	}
	if err = yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	steps := workflow.Jobs["testacc"].Steps
	newestVersion := slices.MaxFunc(have, compareVersions)
	newest := "matrix.terraform == '" + newestVersion + "'"
	oldest := "matrix.terraform == '" + oldestTerraform + "'"
	for _, check := range []struct {
		name  string
		match func(int) bool
	}{
		{"rendered HCL on the newest Terraform", func(i int) bool {
			return steps[i].Env["TESTACC_HCL"] == "${{ "+newest+" && '1' || '0' }}"
		}},
		{"attribute capture on the oldest and newest Terraform", func(i int) bool {
			return steps[i].Env["TESTACC_ATTRIBUTE_RECORD"] == "${{ ("+oldest+" || "+newest+") && '1' || '0' }}"
		}},
	} {
		found := false
		for i := range steps {
			found = found || check.match(i)
		}
		if !found {
			t.Errorf("ci.yml is missing %s", check.name)
		}
	}
	checked := false
	for _, step := range workflow.Jobs["testacc-records"].Steps {
		if step.Env["NEWEST_TERRAFORM"] != newestVersion || step.Env["OLDEST_TERRAFORM"] != oldestTerraform ||
			step.Env["RELEASE_MATRIX_VERIFY"] != releaseMatrixVerify {
			continue
		}
		checked = true
		for _, want := range []string{
			"verify=0\n    attributes=0",
			"if [[ \"$version\" == \"$NEWEST_TERRAFORM\" ]]; then\n      verify=$RELEASE_MATRIX_VERIFY\n      attributes=1",
			"elif [[ \"$version\" == \"$OLDEST_TERRAFORM\" ]]; then\n      attributes=1",
			`make testacc-shards-check TF_BIN=terraform TESTACC_VERSION="$version" MATRIX_VERIFY="$verify" TESTACC_ATTRIBUTE_RECORD="$attributes"`,
		} {
			if !strings.Contains(step.Run, want) {
				t.Errorf("merged Terraform record check is missing %q", want)
			}
		}
	}
	if !checked {
		t.Error("merged Terraform records must compare the newest release matrix and check attributes on the oldest and newest versions")
	}
	makefile, err := os.ReadFile(filepath.Join(repoRoot(t), "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	_, recipes, _ := strings.Cut(string(makefile), "\ntestacc-shards-check:\n")
	recipe, _, _ := strings.Cut(recipes, "\n\n")
	for _, want := range []string{
		"\n\t$(if $(filter terraform,$(TF_BIN)),$(MATRIX_VERIFY_CHECK))",
		"\n\t$(if $(filter 1,$(TESTACC_ATTRIBUTE_RECORD)),go run ./internal/tools/attributeproof)",
	} {
		if !strings.Contains(recipe, want) {
			t.Errorf("testacc-shards-check is missing %q", want)
		}
	}
}
