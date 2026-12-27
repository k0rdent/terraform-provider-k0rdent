package repocheck

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// Every configuration in the repository that installs a provider from a
// registry, other than this provider itself, pins it to one version and
// commits the .terraform.lock.hcl that holds its checksums. init then
// installs only a package whose checksum is in the lock, whatever signature
// it carries, so a provider release made with a leaked signing key can't
// slip into CI. This provider comes from the build, through dev_overrides.

const selfSource = "k0rdent/k0rdent"

// registryProviders is each provider a .tf file requires from a registry,
// other than this one, as source to version constraint.
func registryProviders(name string, src []byte) (map[string]string, error) {
	file, diags := hclsyntax.ParseConfig(src, name, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, diags
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, fmt.Errorf("%s isn't native HCL syntax", name)
	}
	found := map[string]string{}
	for _, tf := range body.Blocks {
		if tf.Type != "terraform" {
			continue
		}
		for _, rp := range tf.Body.Blocks {
			if rp.Type != "required_providers" {
				continue
			}
			for _, attr := range rp.Body.Attributes {
				v, diags := attr.Expr.Value(nil)
				if diags.HasErrors() || !v.Type().IsObjectType() || !v.Type().HasAttribute("source") {
					return nil, fmt.Errorf("%s: required_providers.%s isn't { source = ..., version = ... }", name, attr.Name)
				}
				source := v.GetAttr("source").AsString()
				if strings.EqualFold(source, selfSource) {
					continue
				}
				constraint := ""
				if v.Type().HasAttribute("version") {
					constraint = v.GetAttr("version").AsString()
				}
				found[source] = constraint
			}
		}
	}
	return found, nil
}

var (
	exactVersionConstraint = regexp.MustCompile(`^=?\s*([0-9]+\.[0-9]+\.[0-9]+)$`)
	lockProvider           = regexp.MustCompile(`(?s)provider\s+"registry\.terraform\.io/([^"]+)" \{(.*?)\n\}`)
	lockVersion            = regexp.MustCompile(`\n\s*version\s*=\s*"([^"]+)"`)
	lockH1                 = regexp.MustCompile(`"h1:[A-Za-z0-9+/=]{44}"`)
	lockZH                 = regexp.MustCompile(`"zh:[0-9a-f]{64}"`)
	hclProviderSource      = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.])source\s*=\s*\\?"([A-Za-z0-9_-]+/[A-Za-z0-9_-]+)\\?"`)
)

// providerLockProblems holds the tracked files to the rule: each directory
// whose .tf files require a registry provider pins it to an exact version
// and has a tracked lock with that version and checksums for CI's platform
// and the ones the suite runs on locally. Go sources can't write a
// configuration that requires one, since nothing could lock it.
func providerLockProblems(files map[string]string) []string {
	var problems []string
	need := map[string]map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		switch {
		case strings.HasSuffix(name, ".tf"):
			providers, err := registryProviders(name, []byte(files[name]))
			if err != nil {
				problems = append(problems, err.Error())
				continue
			}
			for source, constraint := range providers {
				dir := path.Dir(name)
				if need[dir] == nil {
					need[dir] = map[string]string{}
				}
				need[dir][source] = constraint
			}
		case strings.HasSuffix(name, ".go") && strings.HasPrefix(name, "internal/"):
			for _, m := range hclProviderSource.FindAllStringSubmatch(files[name], -1) {
				if !strings.EqualFold(m[1], selfSource) {
					problems = append(problems, fmt.Sprintf("%s writes a configuration that requires %s from a registry, which no committed lock file can pin. Commit the configuration with its lock instead", name, m[1]))
				}
			}
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(need)) {
		lockName := dir + "/.terraform.lock.hcl"
		lock, tracked := files[lockName]
		if !tracked {
			problems = append(problems, fmt.Sprintf("%s requires a provider from a registry and has no tracked %s. Run terraform providers lock -platform=linux_amd64 -platform=linux_arm64 -platform=darwin_amd64 -platform=darwin_arm64 there and commit it", dir, lockName))
			continue
		}
		locked := map[string]string{}
		for _, m := range lockProvider.FindAllStringSubmatch(lock, -1) {
			body := m[2]
			version := ""
			if v := lockVersion.FindStringSubmatch(body); v != nil {
				version = v[1]
			}
			locked[strings.ToLower(m[1])] = version
			if len(lockH1.FindAllString(body, -1)) < 4 || len(lockZH.FindAllString(body, -1)) == 0 {
				problems = append(problems, fmt.Sprintf("%s locks %s without h1 checksums for four platforms and its zh checksums", lockName, m[1]))
			}
		}
		for _, source := range slices.Sorted(maps.Keys(need[dir])) {
			constraint := need[dir][source]
			exact := exactVersionConstraint.FindStringSubmatch(constraint)
			version, ok := locked[strings.ToLower(source)]
			switch {
			case exact == nil:
				problems = append(problems, fmt.Sprintf("%s requires %s at %q, not one exact version", dir, source, constraint))
			case !ok:
				problems = append(problems, fmt.Sprintf("%s doesn't lock %s", lockName, source))
			case version != exact[1]:
				problems = append(problems, fmt.Sprintf("%s locks %s at %s, and the configuration pins %s", lockName, source, version, exact[1]))
			}
		}
	}
	return problems
}

func trackedFileTexts(t *testing.T, root string) map[string]string {
	t.Helper()
	lsFiles := exec.Command("git", "-C", root, "ls-files", "-z")
	lsFiles.Env = testutil.GitEnv()
	out, err := lsFiles.Output()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for name := range strings.SplitSeq(strings.TrimRight(string(out), "\x00"), "\x00") {
		raw, err := os.ReadFile(filepath.Join(root, name)) //nolint:gosec // a tracked file
		if err != nil {
			continue
		}
		files[name] = string(raw)
	}
	return files
}

func TestRegistryProvidersAreLocked(t *testing.T) {
	t.Parallel()
	files := trackedFileTexts(t, repoRoot(t))
	locks := 0
	for name := range files {
		if strings.HasSuffix(name, "/.terraform.lock.hcl") {
			locks++
		}
	}
	if locks < 2 {
		t.Fatalf("found %d tracked lock files. The walkthrough's nodes/ and live storage both lock the kubernetes provider", locks)
	}
	for _, p := range providerLockProblems(files) {
		t.Error(p)
	}
}

func TestRegistryProvidersAreLockedRefuse(t *testing.T) {
	t.Parallel()
	files := trackedFileTexts(t, repoRoot(t))
	const nodes = "examples/walkthrough/nodes/"
	random := "hashicorp" + "/random"
	for _, c := range []struct{ name, file, old, new, want string }{
		{"no lock", nodes + ".terraform.lock.hcl", "", "", "has no tracked examples/walkthrough/nodes/.terraform.lock.hcl"},
		{"a range, not a version", nodes + "main.tf", `version = "2.38.0"`, `version = "~> 2.36"`, `requires hashicorp/kubernetes at "~> 2.36", not one exact version`},
		{"a lock on another version", nodes + ".terraform.lock.hcl", `version     = "2.38.0"`, `version     = "2.37.1"`, "locks hashicorp/kubernetes at 2.37.1, and the configuration pins 2.38.0"},
		{"a lock without its checksums", nodes + ".terraform.lock.hcl", `"h1:5CkveFo5ynsLdzKk+Kv+r7+U9rMrNjfZPT3a0N/fhgE=",`, "", "without h1 checksums for four platforms"},
		{"a second provider not locked", nodes + "main.tf", "    kubernetes = {", "    random = {\n      source  = \"" + random + "\"\n      version = \"3.7.2\"\n    }\n    kubernetes = {", "doesn't lock " + random},
		{"a Go test that writes one", "internal/acceptance/walkthrough_test.go", "package acceptance", "package acceptance\n\nconst extra = `source = \"" + random + "\"`", "requires " + random + " from a registry"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			edited := maps.Clone(files)
			if c.old == "" {
				delete(edited, c.file)
			} else {
				edited[c.file] = strings.Replace(files[c.file], c.old, c.new, 1)
				if edited[c.file] == files[c.file] {
					t.Fatalf("%q isn't in %s, so the case tests nothing", c.old, c.file)
				}
			}
			problems := providerLockProblems(edited)
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("no problem says %q: %q", c.want, problems)
			}
		})
	}
}
