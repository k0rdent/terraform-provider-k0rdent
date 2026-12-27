package repocheck

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// minReleaseAge is how old a third-party release has to be before anything
// in this repository moves to it: a pinned download in
// ci/pinned-downloads.txt, a Go module, action or version-pinned tool in
// dependency_age_test.go, a Dependabot update, or a Terraform or OpenTofu
// version in CI. A compromised release is usually found and pulled within
// days, so a week-old release has had that week. A signature doesn't help
// here: HashiCorp's release-signing keys were reported leaked on 2026-12-05,
// and a release signed with a stolen key verifies like any other. This is
// the one place the age is set. dependabot.yml's cooldown has to match it.
const minReleaseAge = 7 * 24 * time.Hour

// clockSkew is how far past this run's clock a commit's date may be, for a
// committer whose clock runs a little fast. A commit dated later than that
// is refused: a future date would make a too-new pin look old enough.
const clockSkew = 10 * time.Minute

// pinnedRelease is one release in the pin file: its checksums, the line
// that says when the vendor released it, and the file lines it's on.
type pinnedChecksum struct {
	platform, sha string
}

type pinnedRelease struct {
	tool, version string
	released      time.Time
	shas          []pinnedChecksum
	lines         []int
}

// readPinnedReleases reads the pin file's releases in file order, and a
// problem for each line it can't read and each release without a date or a
// checksum.
func readPinnedReleases(raw []byte) ([]*pinnedRelease, []string) {
	var order []*pinnedRelease
	byKey := map[string]*pinnedRelease{}
	var problems []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for n := 1; scanner.Scan(); n++ {
		f := strings.Fields(scanner.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) != 4 {
			problems = append(problems, fmt.Sprintf("%s:%d isn't 'tool version platform sha256' or 'tool version released TIME'", pinFile, n))
			continue
		}
		key := f[0] + " " + f[1]
		r := byKey[key]
		if r == nil {
			r = &pinnedRelease{tool: f[0], version: f[1]}
			byKey[key] = r
			order = append(order, r)
		}
		r.lines = append(r.lines, n)
		if f[2] != "released" {
			if slices.ContainsFunc(r.shas, func(sum pinnedChecksum) bool { return sum.platform == f[2] }) {
				problems = append(problems, fmt.Sprintf("%s:%d: %s %s has a duplicate checksum for %s", pinFile, n, r.tool, r.version, f[2]))
				continue
			}
			if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(f[3]) {
				problems = append(problems, fmt.Sprintf("%s:%d isn't 'tool version platform sha256' or 'tool version released TIME'", pinFile, n))
			}
			r.shas = append(r.shas, pinnedChecksum{platform: f[2], sha: f[3]})
			continue
		}
		t, err := time.Parse(time.RFC3339, f[3])
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s:%d: %s %s's release time %q isn't RFC 3339", pinFile, n, f[0], f[1], f[3]))
		case !r.released.IsZero():
			problems = append(problems, fmt.Sprintf("%s:%d gives %s %s a second release time", pinFile, n, f[0], f[1]))
		default:
			r.released = t
		}
	}
	for _, r := range order {
		if r.released.IsZero() {
			problems = append(problems, fmt.Sprintf("%s pins %s %s with no '%s %s released TIME' line. Add the vendor's release time", pinFile, r.tool, r.version, r.tool, r.version))
		}
		if len(r.shas) == 0 {
			problems = append(problems, fmt.Sprintf("%s dates %s %s but pins no checksum for it", pinFile, r.tool, r.version))
		}
	}
	return order, problems
}

func repositoryGitCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = testutil.GitEnv()
	return cmd
}

// lineCommitTimes is when each line of file was last committed in the
// repository at dir, from git blame. A line not committed yet counts as
// committed at now. A shallow clone can't say, so it's a problem.
func lineCommitTimes(dir, file string, now time.Time) (map[int]time.Time, error) {
	lines, err := lineCommits(dir, "", file, now)
	if err != nil {
		return nil, err
	}
	times := make(map[int]time.Time, len(lines))
	for n, c := range lines {
		times[n] = c.at
	}
	return times, nil
}

// lineCommits is lineCommitTimes with the commit of each line, in the work
// tree or, when rev is set, in that commit. A line not committed yet has none.
func lineCommits(dir, rev, file string, now time.Time) (map[int]lineCommit, error) {
	shallow, err := repositoryGitCommand(dir, "rev-parse", "--is-shallow-repository").Output()
	if err != nil {
		return nil, fmt.Errorf("git rev-parse: %w", err)
	}
	if strings.TrimSpace(string(shallow)) == "true" {
		return nil, fmt.Errorf("the clone at %s is shallow, so git blame can't say when each pin was committed. Fetch the whole history", dir)
	}
	args := []string{"blame", "--porcelain"}
	if rev != "" {
		args = append(args, rev)
	}
	out, err := repositoryGitCommand(dir, append(args, "--", file)...).Output()
	if err != nil {
		return nil, fmt.Errorf("git blame %s: %w", file, err)
	}
	times := map[int]lineCommit{}
	commitTime := map[string]time.Time{}
	var commit string
	var line int
	header := regexp.MustCompile(`^([0-9a-f]{40}) \d+ (\d+)`)
	for _, l := range strings.Split(string(out), "\n") {
		if m := header.FindStringSubmatch(l); m != nil {
			commit = m[1]
			if line, err = strconv.Atoi(m[2]); err != nil {
				return nil, fmt.Errorf("git blame line number %q: %w", m[2], err)
			}
			continue
		}
		if s, ok := strings.CutPrefix(l, "committer-time "); ok {
			secs, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("git blame committer-time %q: %w", s, err)
			}
			commitTime[commit] = time.Unix(secs, 0).UTC()
		}
		if strings.HasPrefix(l, "\t") {
			switch {
			case strings.Trim(commit, "0") == "":
				times[line] = lineCommit{at: now}
			default:
				times[line] = lineCommit{at: commitTime[commit], commit: commit}
			}
		}
	}
	return times, nil
}

// pinAgeProblems is each release in the pin file that was pinned less than
// minReleaseAge after the vendor released it, and each line dated after now.
// A release counts as pinned when the last of its lines was committed, so
// moving a checksum or a date counts as pinning it again, or when a
// workflow first used it, if that was earlier: CI tested Terraform and
// OpenTofu releases before the pin file existed. earlyAdoptions lists the
// ones it adopted too early, before this check.
func pinAgeProblems(releases []*pinnedRelease, committed map[int]time.Time, now time.Time, adopted map[string]time.Time) []string {
	var problems []string
	for _, r := range releases {
		var pinned time.Time
		for _, n := range r.lines {
			if committed[n].After(now.Add(clockSkew)) {
				problems = append(problems, fmt.Sprintf("%s:%d, %s %s, was committed %s, after this run's time, %s. A commit dated in the future can't show how old a release was when it was pinned. Commit it again with the real date",
					pinFile, n, r.tool, r.version, committed[n].Format(time.RFC3339), now.UTC().Format(time.RFC3339)))
			}
			if committed[n].After(pinned) {
				pinned = committed[n]
			}
		}
		key := r.tool + " " + r.version
		if first, ok := adopted[key]; ok && first.Before(pinned) {
			if _, known := earlyAdoptions[key]; known && first.Sub(r.released) < minReleaseAge {
				continue
			}
			pinned = first
		}
		if r.released.IsZero() || pinned.IsZero() {
			continue
		}
		if age := pinned.Sub(r.released); age < minReleaseAge {
			problems = append(problems, fmt.Sprintf("%s %s was released %s and pinned %s, %s later. A release has to be %d days old before a pin moves to it. Wait until %s, or keep the older version",
				r.tool, r.version, r.released.Format(time.RFC3339), pinned.Format(time.RFC3339), age.Round(time.Minute), int(minReleaseAge.Hours()/24), r.released.Add(minReleaseAge).Format(time.RFC3339)))
		}
	}
	return problems
}

// earlyAdoptions are the releases CI's workflows took up less than
// minReleaseAge after they came out, before this check existed. Each is
// well over a week old now. A new entry here needs a reason as good.
var earlyAdoptions = map[string]string{
	"terraform 1.17.2": "first tested 2026-11-17, six days after its release, before this check",
	"tofu 1.12.13":     "first tested 2026-12-02, two days after its release, before this check",
	"tofu 1.13.11":     "first tested 2026-12-02, two days after its release, before this check",
}

// workflowAdoptions is when a workflow first named each Terraform and
// OpenTofu release in the pin file, from the history of .github/workflows.
func workflowAdoptions(dir string, releases []*pinnedRelease) (map[string]time.Time, error) {
	adopted := map[string]time.Time{}
	for _, r := range releases {
		if r.tool != "terraform" && r.tool != "tofu" {
			continue
		}
		pattern := r.tool + `_version:[[:space:]]*["']?` + regexp.QuoteMeta(r.version) + `["']?([[:space:]]*#.*)?$`
		out, err := repositoryGitCommand(dir, "log", "--reverse", "--format=%H %ct", "-G", pattern, "--", ".github/workflows").Output()
		if err != nil {
			return nil, fmt.Errorf("git log -G %s: %w", pattern, err)
		}
		for _, candidate := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			fields := strings.Fields(candidate)
			if len(fields) != 2 {
				continue
			}
			commit := fields[0]
			files, err := repositoryGitCommand(dir, "ls-tree", "-r", "--name-only", commit, "--", ".github/workflows").Output()
			if err != nil {
				return nil, fmt.Errorf("git ls-tree %s: %w", commit, err)
			}
			found := false
			for _, name := range strings.Split(strings.TrimSpace(string(files)), "\n") {
				if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
					continue
				}
				raw, showErr := repositoryGitCommand(dir, "show", commit+":"+name).Output()
				if showErr != nil {
					return nil, fmt.Errorf("git show %s:%s: %w", commit, name, showErr)
				}
				found, err = workflowNamesVersion(raw, r.tool, r.version)
				if err != nil {
					return nil, fmt.Errorf("%s at %s: %w", name, commit, err)
				}
				if found {
					break
				}
			}
			if !found {
				continue
			}
			secs, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("git log time %q: %w", fields[1], err)
			}
			adopted[r.tool+" "+r.version] = time.Unix(secs, 0).UTC()
			break
		}
	}
	return adopted, nil
}

func workflowNamesVersion(raw []byte, tool, version string) (bool, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false, err
	}
	var valueNames func(*yaml.Node) bool
	valueNames = func(node *yaml.Node) bool {
		node = resolveYAMLAlias(node)
		if node == nil {
			return false
		}
		if node.Kind == yaml.ScalarNode {
			return node.Value == version
		}
		return slices.ContainsFunc(node.Content, valueNames)
	}
	var walk func(*yaml.Node) bool
	walk = func(node *yaml.Node) bool {
		node = resolveYAMLAlias(node)
		if node == nil {
			return false
		}
		if node.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(node.Content); i += 2 {
				key, value := node.Content[i], node.Content[i+1]
				if (key.Value == tool || key.Value == tool+"_version") && valueNames(value) {
					return true
				}
			}
		}
		return slices.ContainsFunc(node.Content, walk)
	}
	return walk(&doc), nil
}

// pinUses are the files that use each tool's pins, and how each names the
// version. A use has to hold the same version and checksums, so a pin can't
// move in one place and not the other. Terraform and OpenTofu are installed
// straight from the pin file, and go test ./internal/tools/repoaudit holds
// the workflows to it.
var pinUses = map[string]struct {
	files   []string
	version string
}{
	"syft":      {[]string{"scripts/install-syft.sh"}, "\nSYFT_VERSION=%s\n"},
	"zizmor":    {[]string{"internal/tools/repoaudit/install.go"}, `"zizmor-%s.crate"`},
	"sonarqube": {[]string{".github/workflows/ci.yml"}, "sonarqube:%s@sha256:"},
	"terraform-provider-kubernetes": {[]string{"examples/walkthrough/nodes/.terraform.lock.hcl", "examples/live/storage/.terraform.lock.hcl"},
		`version     = "%s"`},
	"tla2tools": {[]string{"formal/models_test.go"}, "TLA+ tools v%s jar"},
	"scorecard": {[]string{".github/workflows/ci.yml"}, "ossf/scorecard/releases/download/v%s/"},
}

// notDownloadPins are the tracked files that hold SHA-256 values that aren't
// a third-party download's, and why. Any other file holding one has to be
// a use in pinUses of a pin in the pin file.
var notDownloadPins = map[string]string{
	pinFile:                                  "the pins themselves",
	".github/public-text/hashed.txt":         "hashes of words the public-text gate refuses",
	"ci/lifecycle-golden-refresh.tsv":        "hashes of the checked-in lifecycle fixtures, verified by TestLifecycleGoldenRefreshReasons",
	"ci/zizmor/Cargo.lock":                   "zizmor's dependencies, which Cargo checks against the lock. zizmor's own crate is a pin",
	"internal/apiaudit/data/visibility.json": "the k0rdent API contract's own digest",
	"internal/k0rdent/client.gen.go":         "the k0rdent API contract's own digests, generated into the client",
	"internal/k0rdent/contract.gen.go":       "the k0rdent API contract's own digests, generated into the client",
	"internal/k0rdent/spec/SOURCE.json":      "the k0rdent API contract's own digests",
	"internal/k0rdent/spec/openapi.yaml":     "the k0rdent API contract's own digests",
}

var (
	sha256Value      = regexp.MustCompile(`(?:^|[^0-9a-f])([0-9a-f]{64})(?:[^0-9a-f]|$)`)
	syftChecksumCase = regexp.MustCompile(`(?ms)^syft_sha256\(\) \{\n(.*?)^\}`)
	syftChecksumArm  = regexp.MustCompile(`(?m)^\s*([a-z0-9_]+)\) echo ([0-9a-f]{64}) ;;`)
)

// pinUseProblems holds the pin file to the files that use it: each use holds
// its tool's version and every checksum, and every SHA-256 in a tracked file
// outside notDownloadPins and test data is a pinned release's, so a new
// checksum-pinned download can't skip the pin file and its release date.
func pinUseProblems(files map[string]string, releases []*pinnedRelease) []string {
	var problems []string
	pinned := map[string]string{}
	for _, r := range releases {
		for _, sum := range r.shas {
			pinned[sum.sha] = r.tool
		}
		use, ok := pinUses[r.tool]
		if !ok {
			continue
		}
		for _, file := range use.files {
			text := files[file]
			if r.tool == "syft" && file == "scripts/install-syft.sh" {
				problems = append(problems, syftPlatformProblems(text, file, r)...)
			}
			if !strings.Contains(text, fmt.Sprintf(use.version, r.version)) {
				problems = append(problems, fmt.Sprintf("%s pins %s %s, and %s doesn't name that version", pinFile, r.tool, r.version, file))
			}
			for _, sum := range r.shas {
				if !strings.Contains(text, sum.sha) {
					problems = append(problems, fmt.Sprintf("%s pins %s %s at %s, and %s doesn't hold that checksum", pinFile, r.tool, r.version, sum.sha, file))
				}
			}
			if r.tool == "syft" && file == "scripts/install-syft.sh" {
				arms := map[string]string{}
				checksumCase := syftChecksumCase.FindStringSubmatch(text)
				var body string
				if len(checksumCase) > 1 {
					body = checksumCase[1]
				}
				for _, match := range syftChecksumArm.FindAllStringSubmatch(body, -1) {
					if _, repeated := arms[match[1]]; repeated {
						problems = append(problems, fmt.Sprintf("%s repeats %s in %s %s's checksum case", file, match[1], r.tool, r.version))
					}
					arms[match[1]] = match[2]
				}
				for _, sum := range r.shas {
					if got := arms[sum.platform]; got != sum.sha {
						problems = append(problems, fmt.Sprintf("%s maps %s %s %s to %s, and %s pins %s for that platform", file, r.tool, r.version, sum.platform, got, pinFile, sum.sha))
					}
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if _, ok := notDownloadPins[name]; ok || strings.HasSuffix(name, "_test.go") || strings.Contains(name, "/testdata/") {
			continue
		}
		for _, m := range sha256Value.FindAllStringSubmatch(files[name], -1) {
			tool, ok := pinned[m[1]]
			switch {
			case !ok:
				problems = append(problems, fmt.Sprintf("%s holds the SHA-256 %s, which isn't in %s. Pin the download there with its release time, or list the file in notDownloadPins with why", name, m[1], pinFile))
			case !slices.Contains(pinUses[tool].files, name) && tool != "terraform" && tool != "tofu":
				problems = append(problems, fmt.Sprintf("%s holds %s's pinned SHA-256 %s, but pinUses names %q for %s", name, tool, m[1], pinUses[tool].files, tool))
			}
		}
	}
	return problems
}

var syftPlatformSHA = regexp.MustCompile(`(?m)^[\t ]*([a-z0-9_]+)\)[\t ]*(?:echo ([0-9a-f]{64}) ;;)?`)

func syftChecksumBody(text string) string {
	start := strings.Index(text, "syft_sha256() {")
	if start < 0 {
		return text
	}
	end := strings.Index(text[start:], "\n  esac")
	if end < 0 {
		return text
	}
	end += start + len("\n  esac")
	return text[start:end]
}

func syftPlatformProblems(text, file string, release *pinnedRelease) []string {
	assigned := map[string]string{}
	var problems []string
	for _, match := range syftPlatformSHA.FindAllStringSubmatch(syftChecksumBody(text), -1) {
		platform := match[1]
		if _, exists := assigned[platform]; exists {
			problems = append(problems, fmt.Sprintf("%s: duplicate platform arm %s (repeats %s)", file, platform, platform))
			continue
		}
		assigned[platform] = match[2]
	}
	for _, sum := range release.shas {
		if got := assigned[sum.platform]; got != sum.sha {
			problems = append(problems, fmt.Sprintf("%s: %s has SHA-256 %s, want %s", file, sum.platform, got, sum.sha))
		}
	}
	return problems
}

// cooldownProblems holds every Dependabot update's cooldown to minReleaseAge.
func cooldownProblems(raw []byte) []string {
	var config struct {
		Updates []struct {
			Ecosystem string `yaml:"package-ecosystem"`
			Cooldown  struct {
				DefaultDays int `yaml:"default-days"`
			} `yaml:"cooldown"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil {
		return []string{fmt.Sprintf("dependabot.yml doesn't parse: %v", err)}
	}
	want := int(minReleaseAge.Hours() / 24)
	var problems []string
	for _, u := range config.Updates {
		if u.Cooldown.DefaultDays != want {
			problems = append(problems, fmt.Sprintf("dependabot.yml's %s updates have a %d-day cooldown, and a release has to be %d days old", u.Ecosystem, u.Cooldown.DefaultDays, want))
		}
	}
	return problems
}

// Every pin has a release time, matches the files that use it, and the
// cooldown is the same age. None of this reads the clock or the history, so
// it runs on every pull request.
func TestPinnedDownloadsAreDated(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	files := trackedFileTexts(t, root)
	releases, problems := readPinnedReleases([]byte(files[pinFile]))
	if len(releases) < 6 {
		t.Fatalf("read only %d releases from %s", len(releases), pinFile)
	}
	problems = append(problems, pinUseProblems(files, releases)...)
	problems = append(problems, cooldownProblems([]byte(files[".github/dependabot.yml"]))...)
	for _, p := range problems {
		t.Error(p)
	}
}

func TestPinnedDownloadsAreDatedRefuse(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	files := trackedFileTexts(t, root)
	for _, c := range []struct{ name, file, old, new, want string }{
		{"a misspelt date line", pinFile, "syft 1.42.3 released", "syft 1.42.3 releasedx", "isn't 'tool version platform sha256'"},
		{"a date that isn't RFC 3339", pinFile, "syft 1.42.3 released 2026-03-19T17:08:34Z", "syft 1.42.3 released 2026-03-19", "isn't RFC 3339"},
		{"an undated pin", pinFile, "zizmor 1.33.1 released 2026-11-22T22:18:39.033769Z\n", "", "pins zizmor 1.33.1 with no 'zizmor 1.33.1 released TIME' line"},
		{"a new checksum outside the pin file", "scripts/place-manifest.sh", "set -", "# " + strings.Repeat("ab", 32) + "\nset -", "isn't in " + pinFile},
		{"syft moved in its script only", "scripts/install-syft.sh", "0d6be741479eddd2c8644a288990c04f3df0d609bbc1599a005532a9dff63509", strings.Repeat("1", 64), "doesn't hold that checksum"},
		{"syft Linux checksums swapped", "scripts/install-syft.sh",
			"linux_amd64) echo 0d6be741479eddd2c8644a288990c04f3df0d609bbc1599a005532a9dff63509 ;;\n    linux_arm64) echo dc630590c953347789d08f8ebf57c7d8094db89100785fcd94b1cddeac791804 ;;",
			"linux_amd64) echo dc630590c953347789d08f8ebf57c7d8094db89100785fcd94b1cddeac791804 ;;\n    linux_arm64) echo 0d6be741479eddd2c8644a288990c04f3df0d609bbc1599a005532a9dff63509 ;;",
			"linux_amd64 has SHA-256"},
		{"syft's version moved in its script only", "scripts/install-syft.sh", "SYFT_VERSION=1.42.3", "SYFT_VERSION=1.43.0", "doesn't name that version"},
		{"swapped Darwin checksums", "scripts/install-syft.sh",
			"darwin_amd64) echo c00d01b7c43504708c8922d643d1cbaefa62ca8876baa4d2c2cf4c3be43707a9 ;;\n    darwin_arm64) echo d71ee7db2be0fe2e96f679fd9d69ef04274cc86c8604707797080a21070b3f32 ;;",
			"darwin_amd64) echo d71ee7db2be0fe2e96f679fd9d69ef04274cc86c8604707797080a21070b3f32 ;;\n    darwin_arm64) echo c00d01b7c43504708c8922d643d1cbaefa62ca8876baa4d2c2cf4c3be43707a9 ;;",
			"darwin_amd64"},
		{"a pinned checksum used in another file", "Makefile", "\nPROVIDER_NAME", "\n# f95aaa9016dd4e92c7d70691167a6d96dbb5d8acffd61eba1cb4335d364a7840\nPROVIDER_NAME", "but pinUses names [\".github/workflows/ci.yml\"]"},
		{"a shorter cooldown", ".github/dependabot.yml", "default-days: 7", "default-days: 3", "3-day cooldown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			edited := map[string]string{}
			for k, v := range files {
				edited[k] = v
			}
			edited[c.file] = strings.Replace(files[c.file], c.old, c.new, 1)
			if edited[c.file] == files[c.file] {
				t.Fatalf("%q isn't in %s, so the case tests nothing", c.old, c.file)
			}
			releases, problems := readPinnedReleases([]byte(edited[pinFile]))
			problems = append(problems, pinUseProblems(edited, releases)...)
			problems = append(problems, cooldownProblems([]byte(edited[".github/dependabot.yml"]))...)
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("no problem says %q: %q", c.want, problems)
			}
		})
	}
}

func TestPinnedDownloadsRejectDuplicatePlatforms(t *testing.T) {
	t.Parallel()
	first, second := strings.Repeat("1", 64), strings.Repeat("2", 64)
	pins := "syft 1.0.0 released 2026-01-01T00:00:00Z\n" +
		"syft 1.0.0 linux_amd64 " + second + "\n"
	releases, problems := readPinnedReleases([]byte(pins))
	if len(problems) != 0 || len(releases) != 1 {
		t.Fatalf("single platform pin should be valid: %v", problems)
	}
	t.Run("installer", func(t *testing.T) {
		installer := "    linux_amd64) echo " + first + " ;;\n" +
			"    linux_amd64) echo " + second + " ;;\n"
		problems := syftPlatformProblems(installer, "scripts/install-syft.sh", releases[0])
		if !anyContains(problems, "duplicate platform arm linux_amd64") {
			t.Fatalf("checker did not report the duplicate installer platform: %v", problems)
		}
	})
	t.Run("pins", func(t *testing.T) {
		_, problems := readPinnedReleases([]byte(pins + "syft 1.0.0 linux_amd64 " + second + "\n"))
		if !anyContains(problems, "duplicate checksum for linux_amd64") {
			t.Fatalf("checker did not report the duplicate pin platform: %v", problems)
		}
	})
}

func TestSyftChecksumArmsAreUniqueAndScoped(t *testing.T) {
	t.Parallel()
	files := trackedFileTexts(t, repoRoot(t))
	releases, problems := readPinnedReleases([]byte(files[pinFile]))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	darwin := "darwin_amd64) echo c00d01b7c43504708c8922d643d1cbaefa62ca8876baa4d2c2cf4c3be43707a9 ;;"
	t.Run("repeated platform", func(t *testing.T) {
		edited := maps.Clone(files)
		edited["scripts/install-syft.sh"] = strings.Replace(files["scripts/install-syft.sh"], darwin, darwin+"\n    "+darwin, 1)
		problems := pinUseProblems(edited, releases)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "repeats darwin_amd64") }) {
			t.Fatalf("a repeated platform arm passed: %q", problems)
		}
	})
	t.Run("unrelated case", func(t *testing.T) {
		edited := maps.Clone(files)
		other := "other_sha256() {\n  case \"$1\" in\n    darwin_amd64) echo 0d6be741479eddd2c8644a288990c04f3df0d609bbc1599a005532a9dff63509 ;;\n  esac\n}\n\n"
		edited["scripts/install-syft.sh"] = strings.Replace(files["scripts/install-syft.sh"], "die() {", other+"die() {", 1)
		if problems := pinUseProblems(edited, releases); len(problems) > 0 {
			t.Fatalf("an unrelated case changed the installer comparison: %q", problems)
		}
	})
}

// The age rule against a scratch repository: a pin committed six days and
// 23 hours after its release is refused, one committed seven days after
// passes, a later commit that moves a checksum counts as pinning again, and
// a line not committed yet counts as pinned now.
func TestPinAgeRefusesAReleaseUnderAWeekOld(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var adopted map[string]time.Time
	git := func(env []string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = testutil.GitEnv(env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	released := time.Date(2026, 12, 2, 13, 43, 53, 0, time.UTC)
	write := func(text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "ci"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pinFile), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commitAt := func(at time.Time) {
		t.Helper()
		stamp := at.Format(time.RFC3339)
		git(nil, "add", "-A")
		git([]string{"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp}, "commit", "-q", "-m", "pin")
	}
	check := func(what string, now time.Time, want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, pinFile))
		if err != nil {
			t.Fatal(err)
		}
		releases, problems := readPinnedReleases(raw)
		committed, err := lineCommitTimes(dir, pinFile, now)
		if err != nil {
			t.Fatal(err)
		}
		problems = append(problems, pinAgeProblems(releases, committed, now, adopted)...)
		switch {
		case want == "" && len(problems) > 0:
			t.Fatalf("%s: refused: %q", what, problems)
		case want != "" && !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }):
			t.Fatalf("%s: no problem says %q: %q", what, want, problems)
		}
	}
	git(nil, "init", "-q")
	pin := func(sha string) string {
		return "# a source\nterraform 1.17.3 linux_amd64 " + strings.Repeat(sha, 64) + "\nterraform 1.17.3 released " + released.Format(time.RFC3339) + "\n"
	}
	write(pin("a"))
	commitAt(released.Add(minReleaseAge - time.Hour))
	check("six days and 23 hours", released.Add(30*24*time.Hour), "terraform 1.17.3 was released 2026-12-02T13:43:53Z and pinned 2026-12-09T12:43:53Z, 167h0m0s later")

	dir = t.TempDir()
	git(nil, "init", "-q")
	write(pin("a"))
	commitAt(released.Add(minReleaseAge))
	check("exactly seven days", released.Add(30*24*time.Hour), "")
	write(pin("b"))
	check("a checksum moved and not committed yet", released.Add(minReleaseAge+time.Hour), "")
	commitAt(released.Add(minReleaseAge + 2*time.Hour))
	check("a checksum moved a week after", released.Add(30*24*time.Hour), "")
	now := released.Add(9 * 24 * time.Hour)
	write(pin("b") + "terraform 1.18.0 linux_amd64 " + strings.Repeat("c", 64) + "\nterraform 1.18.0 released " + now.Add(-48*time.Hour).Format(time.RFC3339) + "\n")
	check("a two-day-old release not committed yet", now, "terraform 1.18.0 was released 2026-12-09T13:43:53Z and pinned 2026-12-11T13:43:53Z, 48h0m0s later")

	// A commit dated three days ahead of the run, which would otherwise make
	// a five-day-old release look old enough.
	dir = t.TempDir()
	git(nil, "init", "-q")
	write(pin("a"))
	commitAt(released.Add(8 * 24 * time.Hour))
	check("a commit dated in the future", released.Add(5*24*time.Hour), "was committed 2026-12-10T13:43:53Z, after this run's time, 2026-12-07T13:43:53Z")
	check("the same commit once its date has passed", released.Add(9*24*time.Hour), "")

	// A workflow that took the release up a day after it came out, before
	// the pin file had it.
	adopted = map[string]time.Time{"terraform 1.17.3": released.Add(24 * time.Hour)}
	check("adopted by a workflow a day after release", released.Add(30*24*time.Hour), "terraform 1.17.3 was released 2026-12-02T13:43:53Z and pinned 2026-12-03T13:43:53Z, 24h0m0s later")
	// tofu 1.13.11 is one of the adoptions earlyAdoptions lists.
	write("tofu 1.13.11 linux_amd64 " + strings.Repeat("b", 64) + "\ntofu 1.13.11 released " + released.Format(time.RFC3339) + "\n")
	commitAt(released.Add(8 * 24 * time.Hour))
	adopted = map[string]time.Time{"tofu 1.13.11": released.Add(24 * time.Hour)}
	check("a listed early adoption", released.Add(30*24*time.Hour), "")

	shallow := t.TempDir()
	clone := exec.Command("git", "clone", "-q", "--depth=1", "file://"+dir, shallow)
	clone.Env = testutil.GitEnv()
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	if _, err := lineCommitTimes(shallow, pinFile, time.Now()); err == nil || !strings.Contains(err.Error(), "shallow") {
		t.Fatalf("a shallow clone was read: %v", err)
	}
}

func TestWorkflowAdoptionMatchesTheCLI(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git := func(env []string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(slices.DeleteFunc(slices.Clone(os.Environ()), func(value string) bool {
			return strings.HasPrefix(value, "GIT_DIR=") || strings.HasPrefix(value, "GIT_WORK_TREE=") || strings.HasPrefix(value, "GIT_INDEX_FILE=")
		}), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commitAt := func(at time.Time) {
		t.Helper()
		stamp := at.Format(time.RFC3339)
		git(nil, "add", "-A")
		git([]string{"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp}, "commit", "-q", "-m", "workflow")
	}
	january := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	february := time.Date(2026, 2, 9, 0, 0, 0, 0, time.UTC)
	released := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	pinned := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	git(nil, "init", "-q")
	write(".github/workflows/ci.yml", "jobs:\n  test:\n    steps:\n      - uses: hashicorp/setup-terraform@v3\n        with:\n          terraform_version: \"1.11.4\"\n")
	commitAt(january)
	write(".github/workflows/ci.yml", "jobs:\n  test:\n    steps:\n      - uses: hashicorp/setup-terraform@v3\n        with:\n          terraform_version: \"1.12.0\"\n      - uses: opentofu/setup-opentofu@v1\n        with:\n          tofu_version: 1.11.4\n")
	commitAt(february)
	write(pinFile, "tofu 1.11.4 linux_amd64 "+strings.Repeat("a", 64)+"\ntofu 1.11.4 released "+released.Format(time.RFC3339)+"\n")
	commitAt(pinned)

	releases, problems := readPinnedReleases([]byte("tofu 1.11.4 linux_amd64 " + strings.Repeat("a", 64) + "\ntofu 1.11.4 released " + released.Format(time.RFC3339) + "\n"))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	adopted, err := workflowAdoptions(dir, releases)
	if err != nil {
		t.Fatal(err)
	}
	if !adopted["tofu 1.11.4"].Equal(february) {
		t.Errorf("OpenTofu adoption is %s, want %s", adopted["tofu 1.11.4"], february)
	}
	committed, err := lineCommitTimes(dir, pinFile, pinned)
	if err != nil {
		t.Fatal(err)
	}
	if problems := pinAgeProblems(releases, committed, pinned, adopted); len(problems) > 0 {
		t.Errorf("the eight-day-old OpenTofu pin was refused: %q", problems)
	}
}

var pinAge = flag.String("pin-age", "", `make pin-age-check: "check" reads git blame for when each pin was committed`)

// make pin-age-check. It needs the history, so it runs where CI fetches all
// of it, and fails in a shallow clone rather than pass on a guess.
func TestPinsWereAWeekOldWhenPinned(t *testing.T) {
	if *pinAge != "check" {
		t.Skip("not run: make pin-age-check runs it with -pin-age=check")
	}
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, pinFile))
	if err != nil {
		t.Fatal(err)
	}
	releases, problems := readPinnedReleases(raw)
	now := time.Now().UTC()
	committed, err := lineCommitTimes(root, pinFile, now)
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := workflowAdoptions(root, releases)
	if err != nil {
		t.Fatal(err)
	}
	problems = append(problems, pinAgeProblems(releases, committed, now, adopted)...)
	for _, p := range problems {
		t.Error(p)
	}
	if len(problems) == 0 {
		t.Logf("%d pinned releases, each at least %d days old when pinned", len(releases), int(minReleaseAge.Hours()/24))
	}
}

// vendorReleaseTime is when the vendor released tool at version, from its
// own release record. For an image, digest is the one pinned, and the
// record has to be for it.
func vendorReleaseTime(tool, version, digest string, get fetcher) (time.Time, error) {
	var u, field string
	switch tool {
	case "terraform", "terraform-provider-kubernetes":
		u, field = "https://api.releases.hashicorp.com/v1/releases/"+tool+"/"+version, "timestamp_created"
	case "tofu":
		u, field = "https://api.github.com/repos/opentofu/opentofu/releases/tags/v"+version, "published_at"
	case "syft":
		u, field = "https://api.github.com/repos/anchore/syft/releases/tags/v"+version, "published_at"
	case "scorecard":
		u, field = "https://api.github.com/repos/ossf/scorecard/releases/tags/v"+version, "published_at"
	case "tla2tools":
		u, field = "https://api.github.com/repos/tlaplus/tlaplus/releases/tags/v"+version, "published_at"
	case "zizmor":
		u, field = "https://crates.io/api/v1/crates/zizmor/"+version, "created_at"
	case "sonarqube":
		u, field = "https://hub.docker.com/v2/repositories/library/sonarqube/tags/"+version, "tag_last_pushed"
	default:
		return time.Time{}, fmt.Errorf("no release record is known for %s. Add one to vendorReleaseTime", tool)
	}
	raw, err := get(u)
	if err != nil {
		return time.Time{}, err
	}
	var record map[string]any
	if err = json.Unmarshal(raw, &record); err != nil {
		return time.Time{}, fmt.Errorf("%s: %w", u, err)
	}
	if v, ok := record["version"].(map[string]any); ok && tool == "zizmor" {
		record = v
	}
	if tool == "sonarqube" && record["digest"] != "sha256:"+digest {
		return time.Time{}, fmt.Errorf("sonarqube:%s now points at %v, not the pinned sha256:%s, so its push time isn't the pin's. Pin the tag's current digest", version, record["digest"], digest)
	}
	stamp, ok := record[field].(string)
	if !ok {
		return time.Time{}, fmt.Errorf("%s has no %s", u, field)
	}
	released, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s has no %s: %w", u, field, err)
	}
	return released, nil
}

// pinDateProblems is each release whose recorded release time isn't the
// vendor's, which would let a too-new pin pass as old enough.
func pinDateProblems(releases []*pinnedRelease, get fetcher) []string {
	var problems []string
	for _, r := range releases {
		digest := ""
		if len(r.shas) > 0 {
			digest = r.shas[0].sha
		}
		vendor, err := vendorReleaseTime(r.tool, r.version, digest, get)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("couldn't confirm %s %s's release time: %v", r.tool, r.version, err))
		case !vendor.Equal(r.released):
			problems = append(problems, fmt.Sprintf("%s says %s %s was released %s, and the vendor's record says %s. Write the vendor's time",
				pinFile, r.tool, r.version, r.released.Format(time.RFC3339Nano), vendor.UTC().Format(time.RFC3339Nano)))
		}
	}
	return problems
}

var pinDates = flag.String("pin-dates", "", `make pin-dates-check: "check" reads each vendor's release record`)

// make pin-dates-check, from the nightly. It reads the network.
func TestPinnedReleaseDatesAreTheVendors(t *testing.T) {
	if *pinDates != "check" {
		t.Skip("not run: make pin-dates-check runs it with -pin-dates=check")
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), pinFile))
	if err != nil {
		t.Fatal(err)
	}
	releases, problems := readPinnedReleases(raw)
	problems = append(problems, pinDateProblems(releases, getURL)...)
	for _, p := range problems {
		t.Error(p)
	}
	if len(problems) == 0 {
		t.Logf("%d pinned releases, each dated as its vendor dates it", len(releases))
	}
}

// The date check against records written here: a release time moved two
// days back is refused, a matching one passes, an unknown tool and a moved
// image tag are refused, and a record that can't be read fails rather than
// passes.
func TestPinnedReleaseDatesRefuse(t *testing.T) {
	t.Parallel()
	records := map[string]string{
		"api.releases.hashicorp.com/v1/releases/terraform/1.17.3":                        `{"timestamp_created": "2026-12-02T13:43:53.934Z"}`,
		"api.github.com/repos/opentofu/opentofu/releases/tags/v1.13.11":                  `{"published_at": "2026-11-30T15:11:05Z"}`,
		"crates.io/api/v1/crates/zizmor/1.33.1":                                          `{"version": {"created_at": "2026-11-22T22:18:39.033769Z"}}`,
		"hub.docker.com/v2/repositories/library/sonarqube/tags/26.10.0.133078-community": `{"digest": "sha256:` + strings.Repeat("d", 64) + `", "tag_last_pushed": "2026-10-29T22:53:29.449966Z"}`,
	}
	get := func(u string) ([]byte, error) {
		if r, ok := records[strings.TrimPrefix(u, "https://")]; ok {
			return []byte(r), nil
		}
		return nil, fmt.Errorf("%s: 503 Service Unavailable", u)
	}
	file := func(lines ...string) []*pinnedRelease {
		t.Helper()
		releases, problems := readPinnedReleases([]byte(strings.Join(lines, "\n") + "\n"))
		if len(problems) > 0 {
			t.Fatal(problems)
		}
		return releases
	}
	sha := func(c string) string { return strings.Repeat(c, 64) }
	for _, c := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"the vendors' times", []string{"terraform 1.17.3 linux_amd64 " + sha("a"), "terraform 1.17.3 released 2026-12-02T13:43:53.934Z",
			"tofu 1.13.11 linux_amd64 " + sha("b"), "tofu 1.13.11 released 2026-11-30T15:11:05Z",
			"zizmor 1.33.1 crate " + sha("c"), "zizmor 1.33.1 released 2026-11-22T22:18:39.033769Z",
			"sonarqube 26.10.0.133078-community image " + sha("d"), "sonarqube 26.10.0.133078-community released 2026-10-29T22:53:29.449966Z"}, ""},
		{"a release time moved back", []string{"terraform 1.17.3 linux_amd64 " + sha("a"), "terraform 1.17.3 released 2026-11-25T00:00:00Z"},
			"says terraform 1.17.3 was released 2026-11-25T00:00:00Z, and the vendor's record says 2026-12-02T13:43:53.934Z"},
		{"a tag that moved", []string{"sonarqube 26.10.0.133078-community image " + sha("e"), "sonarqube 26.10.0.133078-community released 2026-10-29T22:53:29.449966Z"},
			"not the pinned sha256:" + sha("e")},
		{"a tool with no known record", []string{"gitleaks 8.30.0 linux_amd64 " + sha("f"), "gitleaks 8.30.0 released 2026-10-01T00:00:00Z"}, "no release record is known for gitleaks"},
		{"a record that can't be read", []string{"syft 1.42.3 linux_amd64 " + sha("a"), "syft 1.42.3 released 2026-03-19T17:08:34Z"}, "couldn't confirm syft 1.42.3's release time: https://api.github.com/repos/anchore/syft/releases/tags/v1.42.3: 503"},
	} {
		problems := pinDateProblems(file(c.lines...), get)
		switch {
		case c.want == "" && len(problems) > 0:
			t.Errorf("%s: refused: %q", c.name, problems)
		case c.want != "" && !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }):
			t.Errorf("%s: no problem says %q: %q", c.name, c.want, problems)
		}
	}
}
