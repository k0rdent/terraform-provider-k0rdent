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
	"github.com/zclconf/go-cty/cty"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// Every configuration in the repository that installs a provider from a
// registry, other than this provider itself, pins it to one version and
// commits the .terraform.lock.hcl that holds its checksums. init then
// installs only a package whose checksum is in the lock, whatever signature
// it carries, so a provider release made with a leaked signing key can't
// slip into CI. This provider comes from the build, through dev_overrides.

const selfSource = "k0rdent/k0rdent"

type registryProvider struct {
	constraint, inferredFrom string
}

// registryProviders is each provider a .tf file requires from a registry,
// other than this one. Explicit declarations carry their version constraint.
// Resource and data source types infer hashicorp/LOCAL_NAME, which still
// needs an explicit declaration before its lock can be checked.
func registryProviders(files map[string]string) (map[string]registryProvider, error) {
	names := slices.Sorted(maps.Keys(files))
	bodies := map[string]*hclsyntax.Body{}
	for _, name := range names {
		file, diags := hclsyntax.ParseConfig([]byte(files[name]), name, hcl.Pos{Line: 1, Column: 1})
		if diags.HasErrors() {
			return nil, diags
		}
		body, ok := file.Body.(*hclsyntax.Body)
		if !ok {
			return nil, fmt.Errorf("%s isn't native HCL syntax", name)
		}
		bodies[name] = body
	}
	found := map[string]registryProvider{}
	declared := map[string]string{}
	for _, name := range names {
		for _, tf := range bodies[name].Blocks {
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
					declared[attr.Name] = source
					if strings.EqualFold(source, selfSource) {
						continue
					}
					constraint := ""
					if v.Type().HasAttribute("version") {
						constraint = v.GetAttr("version").AsString()
					}
					found[source] = registryProvider{constraint: constraint}
				}
			}
		}
	}
	for _, name := range names {
		for _, block := range bodies[name].Blocks {
			if block.Type != "resource" && block.Type != "data" || len(block.Labels) == 0 {
				continue
			}
			local := strings.SplitN(block.Labels[0], "_", 2)[0]
			if attr, ok := block.Body.Attributes["provider"]; ok {
				if variables := attr.Expr.Variables(); len(variables) > 0 {
					local = variables[0].RootName()
				}
			}
			if local == "terraform" {
				continue
			}
			source, explicit := declared[local]
			if !explicit && strings.EqualFold(local, "k0rdent") {
				source = selfSource
			} else if !explicit {
				source = "hashicorp/" + local
			}
			if strings.EqualFold(source, selfSource) {
				continue
			}
			if _, ok := found[source]; !ok {
				found[source] = registryProvider{inferredFrom: block.Labels[0]}
			}
		}
	}
	return found, nil
}

var (
	exactVersionConstraint = regexp.MustCompile(`^=?\s*([0-9]+\.[0-9]+\.[0-9]+)$`)
	lockH1                 = regexp.MustCompile(`"h1:[A-Za-z0-9+/=]{44}"`)
	lockZH                 = regexp.MustCompile(`"zh:[0-9a-f]{64}"`)
	wholeLockH1            = regexp.MustCompile(`^h1:[A-Za-z0-9+/=]{44}$`)
	wholeLockZH            = regexp.MustCompile(`^zh:[0-9a-f]{64}$`)
	hclProviderSource      = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.])source\s*=\s*\\?"([A-Za-z0-9_-]+/[A-Za-z0-9_-]+)\\?"`)
)

type registryLock struct {
	version string
	hashes  []string
}

// registryLocks decodes the lock's provider blocks instead of finding
// checksum-shaped text elsewhere in the file.
func registryLocks(name, src string) (map[string]registryLock, error) {
	file, diags := hclsyntax.ParseConfig([]byte(src), name, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s isn't valid HCL: %s", name, diags.Error())
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, fmt.Errorf("%s isn't native HCL syntax", name)
	}
	out := map[string]registryLock{}
	for _, block := range body.Blocks {
		if block.Type != "provider" || len(block.Labels) != 1 {
			return nil, fmt.Errorf("%s has an invalid provider block", name)
		}
		source, found := strings.CutPrefix(block.Labels[0], "registry.terraform.io/")
		if !found {
			continue
		}
		source = strings.ToLower(source)
		if _, duplicate := out[source]; duplicate {
			return nil, fmt.Errorf("%s locks %s more than once", name, source)
		}
		versionAttr, hashesAttr := block.Body.Attributes["version"], block.Body.Attributes["hashes"]
		if versionAttr == nil || hashesAttr == nil {
			return nil, fmt.Errorf("%s locks %s without version and hashes attributes", name, source)
		}
		version, diags := versionAttr.Expr.Value(nil)
		if diags.HasErrors() || version.Type() != cty.String {
			return nil, fmt.Errorf("%s locks %s with a version that isn't a literal string", name, source)
		}
		hashes, diags := hashesAttr.Expr.Value(nil)
		if diags.HasErrors() || (!hashes.Type().IsListType() && !hashes.Type().IsTupleType()) {
			return nil, fmt.Errorf("%s locks %s with hashes that aren't a literal list", name, source)
		}
		entry := registryLock{version: version.AsString()}
		for _, hash := range hashes.AsValueSlice() {
			if hash.Type() != cty.String {
				return nil, fmt.Errorf("%s locks %s with a hash that isn't a string", name, source)
			}
			text := hash.AsString()
			if !wholeLockH1.MatchString(text) && !wholeLockZH.MatchString(text) {
				return nil, fmt.Errorf("%s locks %s with invalid hash %q", name, source, text)
			}
			entry.hashes = append(entry.hashes, text)
		}
		out[source] = entry
	}
	return out, nil
}

// pinnedRegistryHashes is the registry checksum set for each provider release
// the repository locks. Updating a provider updates these pins with its lock.
var pinnedRegistryHashes = map[string]string{
	"hashicorp/kubernetes@2.38.0": `
    "h1:5CkveFo5ynsLdzKk+Kv+r7+U9rMrNjfZPT3a0N/fhgE=",
    "h1:7nJdsd1RMPBtOjDXidB37+KSDN5VcOWkbkow69qJVGc=",
    "h1:XCkL/mxjWTawg6gg+jlpCQhF/+SNRoCEZxbbkDTj42s=",
    "h1:soK8Lt0SZ6dB+HsypFRDzuX/npqlMU6M0fvyaR1yW0k=",
    "zh:0af928d776eb269b192dc0ea0f8a3f0f5ec117224cd644bdacdc682300f84ba0",
    "zh:1be998e67206f7cfc4ffe77c01a09ac91ce725de0abaec9030b22c0a832af44f",
    "zh:326803fe5946023687d603f6f1bab24de7af3d426b01d20e51d4e6fbe4e7ec1b",
    "zh:4a99ec8d91193af961de1abb1f824be73df07489301d62e6141a656b3ebfff12",
    "zh:5136e51765d6a0b9e4dbcc3b38821e9736bd2136cf15e9aac11668f22db117d2",
    "zh:63fab47349852d7802fb032e4f2b6a101ee1ce34b62557a9ad0f0f0f5b6ecfdc",
    "zh:924fb0257e2d03e03e2bfe9c7b99aa73c195b1f19412ca09960001bee3c50d15",
    "zh:b63a0be5e233f8f6727c56bed3b61eb9456ca7a8bb29539fba0837f1badf1396",
    "zh:d39861aa21077f1bc899bc53e7233262e530ba8a3a2d737449b100daeb303e4d",
    "zh:de0805e10ebe4c83ce3b728a67f6b0f9d18be32b25146aa89116634df5145ad4",
    "zh:f569b65999264a9416862bca5cd2a6177d94ccb0424f3a4ef424428912b9cb3c",
    "zh:faf23e45f0090eef8ba28a8aac7ec5d4fdf11a36c40a8d286304567d71c1e7db",`,
}

func sameLockHashes(got, want []string) bool {
	got, want = slices.Clone(got), slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

// providerLockProblems holds the tracked files to the rule: each directory
// whose .tf files require a registry provider pins it to an exact version
// and has a tracked lock with that version and checksums for CI's platform
// and the ones the suite runs on locally. Go sources can't write a
// configuration that requires one, since nothing could lock it.
func providerLockProblems(files map[string]string) []string {
	var problems []string
	need := map[string]map[string]registryProvider{}
	modules := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		switch {
		case strings.HasSuffix(name, ".tf"):
			dir := path.Dir(name)
			modules[dir] = append(modules[dir], name)
		case strings.HasSuffix(name, ".go") && strings.HasPrefix(name, "internal/"):
			for _, m := range hclProviderSource.FindAllStringSubmatch(files[name], -1) {
				if !strings.EqualFold(m[1], selfSource) {
					problems = append(problems, fmt.Sprintf("%s writes a configuration that requires %s from a registry, which no committed lock file can pin. Commit the configuration with its lock instead", name, m[1]))
				}
			}
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(modules)) {
		module := map[string]string{}
		for _, name := range modules[dir] {
			module[name] = files[name]
		}
		providers, err := registryProviders(module)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if len(providers) > 0 {
			need[dir] = providers
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(need)) {
		lockName := dir + "/.terraform.lock.hcl"
		lock, tracked := files[lockName]
		if !tracked {
			problems = append(problems, fmt.Sprintf("%s requires a provider from a registry and has no tracked %s. Run terraform providers lock -platform=linux_amd64 -platform=linux_arm64 -platform=darwin_amd64 -platform=darwin_arm64 there and commit it", dir, lockName))
			continue
		}
		locks, err := registryLocks(lockName, lock)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		locked := map[string]string{}
		for source, entry := range locks {
			version := entry.version
			locked[source] = version
			h1, zh := []string{}, []string{}
			for _, hash := range entry.hashes {
				if strings.HasPrefix(hash, "h1:") {
					h1 = append(h1, `"`+hash+`"`)
				} else {
					zh = append(zh, `"`+hash+`"`)
				}
			}
			distinct := map[string]bool{}
			for _, hash := range h1 {
				distinct[hash] = true
			}
			if len(h1) < 4 || len(distinct) < 4 || len(zh) == 0 {
				problems = append(problems, fmt.Sprintf("%s locks %s without h1 checksums for four platforms (four distinct values) and its zh checksums", lockName, source))
			}
			pin, pinned := pinnedRegistryHashes[source+"@"+version]
			switch {
			case !pinned:
				problems = append(problems, fmt.Sprintf("%s locks %s at %s without a pinned checksum set", lockName, source, version))
			case !sameLockHashes(h1, lockH1.FindAllString(pin, -1)) || !sameLockHashes(zh, lockZH.FindAllString(pin, -1)):
				problems = append(problems, fmt.Sprintf("%s locks %s at %s with hashes that don't match the pinned release", lockName, source, version))
			}
		}
		for _, source := range slices.Sorted(maps.Keys(need[dir])) {
			required := need[dir][source]
			if required.inferredFrom != "" {
				problems = append(problems, fmt.Sprintf("%s uses %s without an explicit required_providers declaration for %s. Declare its source and one exact version", dir, required.inferredFrom, source))
				continue
			}
			exact := exactVersionConstraint.FindStringSubmatch(required.constraint)
			selection, ok := locked[strings.ToLower(source)]
			switch {
			case exact == nil:
				problems = append(problems, fmt.Sprintf("%s requires %s at %q, not one exact version", dir, source, required.constraint))
			case !ok:
				problems = append(problems, fmt.Sprintf("%s doesn't lock %s", lockName, source))
			case selection != exact[1]:
				problems = append(problems, fmt.Sprintf("%s locks %s at %s, and the configuration pins %s", lockName, source, selection, exact[1]))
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
		raw, err := os.ReadFile(filepath.Join(root, name))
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

func TestProviderDeclarationAcrossFiles(t *testing.T) {
	t.Parallel()
	files := trackedFileTexts(t, repoRoot(t))
	module := map[string]string{
		"module/00-providers.tf":     "terraform {\n  required_providers {\n    kubernetes = {\n      source  = \"" + "hashicorp" + "/kubernetes" + "\"\n      version = \"2.38.0\"\n    }\n  }\n}\n",
		"module/99-data.tf":          "data \"kubernetes_nodes\" \"all\" {}\n",
		"module/.terraform.lock.hcl": files["examples/walkthrough/nodes/.terraform.lock.hcl"],
	}
	if problems := providerLockProblems(module); len(problems) > 0 {
		t.Fatalf("a provider declared in another file of the module was refused: %q", problems)
	}
}

func TestProviderLockParseErrorNamesSourceFile(t *testing.T) {
	t.Parallel()
	problems := providerLockProblems(map[string]string{
		"module/00-providers.tf": "terraform {\n  ???\n}\n",
		"module/99-data.tf":      "data \"kubernetes_nodes\" \"all\" {}\n",
	})
	if len(problems) != 1 || !strings.Contains(problems[0], "module/00-providers.tf:2,") {
		t.Fatalf("parse problems = %q, want the real file and line", problems)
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
	for name, corrupt := range map[string]func(string) string{
		"malformed hash list": func(lock string) string {
			return strings.Replace(lock, "hashes = [", "hashes = \"malformed\"\n  expected_hashes = [", 1)
		},
		"repeated h1": func(lock string) string {
			return lockH1.ReplaceAllString(lock, `"h1:`+strings.Repeat("A", 43)+`="`)
		},
		"all-zero archive hashes": func(lock string) string {
			return lockZH.ReplaceAllString(lock, `"zh:`+strings.Repeat("0", 64)+`"`)
		},
		"wrong archive hash": func(lock string) string {
			return strings.Replace(lock, "zh:0af928d776eb269b192dc0ea0f8a3f0f5ec117224cd644bdacdc682300f84ba0",
				"zh:1af928d776eb269b192dc0ea0f8a3f0f5ec117224cd644bdacdc682300f84ba0", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			edited := maps.Clone(files)
			const lockName = nodes + ".terraform.lock.hcl"
			edited[lockName] = corrupt(files[lockName])
			if edited[lockName] == files[lockName] {
				t.Fatal("the corruption didn't change the lock")
			}
			problems := providerLockProblems(edited)
			if !slices.ContainsFunc(problems, func(p string) bool {
				return strings.Contains(p, lockName) && strings.Contains(p, "hashicorp/kubernetes")
			}) {
				t.Fatalf("corruption produced no named lock problem: %q", problems)
			}
		})
	}
}
