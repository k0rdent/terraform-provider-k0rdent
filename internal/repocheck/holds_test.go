package repocheck

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// hold is a vendor whose releases this repository takes nothing of for now,
// why, and when someone has to look at it again. The rule is one: nothing the
// vendor released on or after since, until the hold's until is met.
// Dependabot can't filter by release date, so it holds every one of the
// vendor's updates. The CLI version policy and make cli-pin hold only the
// releases from since on.
type hold struct {
	vendor string
	since  time.Time
	// review is the day the nightly starts failing until the hold is lifted
	// or given a new date, so it can't stay on by being forgotten.
	review time.Time
	reason string
	// until is what has to happen before the hold is lifted.
	until  string
	source string
	// ignores are the dependency-name patterns .github/dependabot.yml
	// ignores for the hold, by package ecosystem.
	ignores map[string][]string
	// clis are the CLIs the vendor ships, whose releases from since on the
	// hold covers. make cli-pin and the CLI version policy in
	// cli_policy_test.go both pass over them.
	clis []string
}

// holds are every hold in force, and the one place each is defined.
// Lifting one means deleting it here and its ignore entries in
// .github/dependabot.yml, in one pull request. That also lets CI test, and
// make cli-pin pin, the vendor's releases from since on.
//
// A hold wins over a security exception: ci/security-exceptions.txt can't
// let in a version of a module a hold covers. When govulncheck reports a
// vulnerability this provider's code calls in a held module before the
// hold's review, its fix is taken up by hand, one version at a time:
//
//  1. Read the fix's source diff, from the version go.mod requires to the
//     fixed one, in the vendor's repository, and check it changes what the
//     advisory describes and nothing that looks out of place.
//  2. Check the release tag matches that source: the commit the tag points to
//     in the vendor's repository is the one the diff was read at, and is the
//     Origin hash in the module proxy's record of the version
//     (https://proxy.golang.org/MODULE/@v/VERSION.info).
//  3. Check the module's checksum: go mod download -json MODULE@VERSION gives
//     the same h1: sum as sum.golang.org's record
//     (https://sum.golang.org/lookup/MODULE@VERSION), and go.sum has it.
//  4. Lift the hold for that one version in a pull request of its own, which
//     takes up the version and lets only it past the hold, says what each
//     step found, and is reviewed like any change to a hold.
var holds = []hold{{
	vendor: "HashiCorp",
	since:  time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
	review: time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC),
	reason: "HashiCorp's CI credentials, its release-signing keys among them, were reported leaked. " +
		"A new module or action could carry a valid signature and not be HashiCorp's",
	until: "HashiCorp issues a new release-signing key, or it says automated upgrades are safe again " +
		"and new Terraform releases are coming out",
	source: "https://www.aikido.dev/blog/stolen-hashicorp-release-keys-users-at-risk",
	ignores: map[string][]string{
		"gomod":          {"github.com/hashicorp/*"},
		"github-actions": {"hashicorp/*"},
	},
	clis: []string{"terraform"},
}}

// dependabotIgnores is each ecosystem's whole-dependency ignore entries in
// a dependabot.yml, and a problem for an entry that only ignores some
// versions, which a hold can't be.
func dependabotIgnores(raw []byte) (map[string][]string, []string, error) {
	var config struct {
		Updates []struct {
			Ecosystem string `yaml:"package-ecosystem"`
			Ignore    []struct {
				Name        string   `yaml:"dependency-name"`
				Versions    []string `yaml:"versions"`
				UpdateTypes []string `yaml:"update-types"`
			} `yaml:"ignore"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil {
		return nil, nil, err
	}
	ignores := map[string][]string{}
	var partial []string
	for _, u := range config.Updates {
		for _, i := range u.Ignore {
			if len(i.Versions) > 0 || len(i.UpdateTypes) > 0 {
				partial = append(partial, fmt.Sprintf("%s ignores only some updates to %s", u.Ecosystem, i.Name))
			}
			ignores[u.Ecosystem] = append(ignores[u.Ecosystem], i.Name)
		}
	}
	return ignores, partial, nil
}

// holdIgnoreProblems holds dependabot.yml's ignore entries to the holds: each
// hold's patterns ignored in full, and nothing ignored that no hold explains.
func holdIgnoreProblems(raw []byte, holds []hold) []string {
	ignored, problems, err := dependabotIgnores(raw)
	if err != nil {
		return []string{fmt.Sprintf("dependabot.yml doesn't parse: %v", err)}
	}
	want := map[string][]string{}
	for _, h := range holds {
		if h.review.IsZero() || !h.review.After(h.since) {
			problems = append(problems, fmt.Sprintf("the %s hold has no review date after %s", h.vendor, h.since.Format(time.DateOnly)))
		}
		if h.until == "" {
			problems = append(problems, fmt.Sprintf("the %s hold doesn't say what ends it", h.vendor))
		}
		for eco, names := range h.ignores {
			want[eco] = append(want[eco], names...)
		}
	}
	ecosystems := slices.Concat(slices.Collect(maps.Keys(want)), slices.Collect(maps.Keys(ignored)))
	slices.Sort(ecosystems)
	for _, eco := range slices.Compact(ecosystems) {
		have, need := slices.Sorted(slices.Values(ignored[eco])), slices.Sorted(slices.Values(want[eco]))
		for _, n := range need {
			if !slices.Contains(have, n) {
				problems = append(problems, fmt.Sprintf("dependabot.yml's %s updates don't ignore %s, which a hold in internal/repocheck/holds_test.go names", eco, n))
			}
		}
		for _, n := range have {
			if !slices.Contains(need, n) {
				problems = append(problems, fmt.Sprintf("dependabot.yml's %s updates ignore %s, which no hold in internal/repocheck/holds_test.go explains", eco, n))
			}
		}
	}
	return problems
}

// holdReviewProblems is each hold whose review date has come by now.
func holdReviewProblems(now time.Time, holds []hold) []string {
	var problems []string
	for _, h := range holds {
		if !now.Before(h.review) {
			problems = append(problems, fmt.Sprintf("the %s hold on Dependabot updates, in force since %s, was due for review on %s. "+
				"Reason: %s. Source: %s. It ends when %s. If that has happened, lift it: delete it from internal/repocheck/holds_test.go "+
				"and its ignore entries from .github/dependabot.yml. If not, set a new review date there.",
				h.vendor, h.since.Format(time.DateOnly), h.review.Format(time.DateOnly), h.reason, h.source, h.until))
		}
	}
	return problems
}

func readDependabot(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "dependabot.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// dependabot.yml ignores exactly what the holds name. No date is read, so
// this can run on every pull request.
func TestHoldsMatchDependabot(t *testing.T) {
	t.Parallel()
	for _, p := range holdIgnoreProblems(readDependabot(t), holds) {
		t.Error(p)
	}
}

func TestHoldsMatchDependabotRefuse(t *testing.T) {
	t.Parallel()
	raw := string(readDependabot(t))
	for _, c := range []struct{ name, old, new, want string }{
		{"a hold's gomod ignore removed", `- dependency-name: "github.com/hashicorp/*"`, `- dependency-name: "github.com/other/*"`, "gomod updates don't ignore github.com/hashicorp/*"},
		{"an ignore no hold explains", `- dependency-name: "github.com/hashicorp/*"`, "- dependency-name: \"github.com/hashicorp/*\"\n      - dependency-name: \"golang.org/x/*\"", "ignore golang.org/x/*, which no hold"},
		{"an action ignore that skips only majors", `- dependency-name: "hashicorp/*"`, "- dependency-name: \"hashicorp/*\"\n        update-types: [\"version-update:semver-major\"]", "ignores only some updates to hashicorp/*"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			edited := strings.Replace(raw, c.old, c.new, 1)
			if edited == raw {
				t.Fatalf("%q isn't in dependabot.yml, so the case tests nothing", c.old)
			}
			problems := holdIgnoreProblems([]byte(edited), holds)
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("no problem says %q: %q", c.want, problems)
			}
		})
	}
	// A hold whose review date isn't after its start never comes up.
	undated := slices.Clone(holds)
	undated[0].review = time.Time{}
	if p := holdIgnoreProblems([]byte(raw), undated); !slices.ContainsFunc(p, func(s string) bool { return strings.Contains(s, "no review date") }) {
		t.Fatalf("a hold with no review date passed: %q", p)
	}
	endless := slices.Clone(holds)
	endless[0].until = ""
	if p := holdIgnoreProblems([]byte(raw), endless); !slices.ContainsFunc(p, func(s string) bool { return strings.Contains(s, "doesn't say what ends it") }) {
		t.Fatalf("a hold with no end condition passed: %q", p)
	}
}

// The review date check fires on the day and after, and not before. It uses
// a hold of its own, so setting a new review date doesn't change it.
func TestHoldReviewFiresOnItsDate(t *testing.T) {
	t.Parallel()
	fixture := []hold{{vendor: "HashiCorp", since: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), review: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}}
	for _, c := range []struct {
		now   time.Time
		fires bool
	}{
		{time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), false},
		{time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC), false},
		{time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), true},
		{time.Date(2027, 1, 15, 2, 30, 0, 0, time.UTC), true},
	} {
		problems := holdReviewProblems(c.now, fixture)
		if fired := len(problems) > 0; fired != c.fires {
			t.Errorf("at %s the review check fired %v, want %v: %q", c.now.Format(time.RFC3339), fired, c.fires, problems)
		}
		if c.fires && !strings.Contains(problems[0], "HashiCorp hold") {
			t.Errorf("at %s the problem doesn't name the hold: %q", c.now.Format(time.RFC3339), problems[0])
		}
	}
}

var holdsNow = flag.String("holds", "", `make holds-check: "now" checks each hold's review date against today`)

// The nightly's check. It reads the clock, so it never runs on a pull
// request: only make holds-check runs it.
func TestHoldsAreUnderReview(t *testing.T) {
	if *holdsNow != "now" {
		t.Skip(`not run: make holds-check runs it with -holds=now`)
	}
	problems := holdReviewProblems(time.Now(), holds)
	for _, h := range holds {
		if len(problems) == 0 {
			t.Logf("the %s hold is due for review on %s", h.vendor, h.review.Format(time.DateOnly))
		}
	}
	for _, p := range problems {
		t.Error(p)
	}
}
