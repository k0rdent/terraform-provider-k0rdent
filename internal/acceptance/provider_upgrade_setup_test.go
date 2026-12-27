package acceptance

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsimple"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"golang.org/x/mod/semver"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/releasenotes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// Where the upgrade test applies: the suite's fake, a kind stack on this
// machine, or a landscape with hardware elsewhere.
const (
	landscapeFake     = "fake"
	landscapeKind     = "kind"
	landscapeHardware = "hardware"
)

var previousSource = provider.RegistryNamespace + "/" + provider.ProviderTypeName

// upgradeRun is what every case of one upgrade test shares.
type upgradeRun struct {
	previous, landscape, walkthrough string
	dirs                             []string
	vars                             func(dir string) tfvars
	// chosen is PREVIOUS naming the release, partial DIRS naming the
	// directories, and keep UPGRADE_KEEP=1 keeping the working directories.
	chosen, partial, keep bool
}

// setUpUpgrade readies the upgrade test, or says why it doesn't run. It
// downloads the previous release, so make testacc leaves it off and make
// upgrade-test sets UPGRADE_TEST=1. UPGRADE_REAL=1 runs it against the
// endpoint the environment names, as make upgrade-test-real does. PREVIOUS,
// DIRS and UPGRADE_KEEP are TESTING.md's.
func setUpUpgrade(t *testing.T) (upgradeRun, bool) {
	t.Helper()
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		// Not a skip, which would leave make testacc's matrix record unfinished.
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run it, as make upgrade-test does")
		return upgradeRun{}, false
	}
	up := upgradeRun{landscape: landscapeFake}
	if os.Getenv("UPGRADE_REAL") == "1" {
		up.landscape = useRealEndpoint(t)
	}
	up.previous, up.chosen = previousRelease(t)
	up.keep = os.Getenv("UPGRADE_KEEP") == "1"
	t.Setenv(resource.EnvTfAccProviderNamespace, provider.RegistryNamespace)
	t.Setenv("TF_PLUGIN_CACHE_DIR", "")
	t.Setenv("TF_CLI_CONFIG_FILE", mirrorRelease(t, up.previous))
	if up.keep {
		t.Setenv("TF_ACC_PERSIST_WORKING_DIR", "1")
	}
	up.walkthrough, up.dirs = releaseWalkthrough(t, up.previous, up.landscape)
	if want := strings.Fields(os.Getenv("DIRS")); len(want) > 0 {
		for _, d := range want {
			if !slices.Contains(up.dirs, d) {
				t.Fatalf("DIRS names %s, which isn't a directory of v%s's examples/walkthrough this run applies. Those are: %s",
					d, up.previous, strings.Join(up.dirs, " "))
			}
		}
		up.dirs, up.partial = want, true
	}
	look := copyWalkthrough(t, up.walkthrough, "look", t.TempDir(), nil)
	look.run("init", "-input=false")
	pick := pickLook(look)
	sshKey, secret := walkthroughSecrets(t)
	k, v, _ := strings.Cut(secret, "=")
	t.Setenv(k, v)
	prefix := "up-terraform"
	if underOpenTofu(t) {
		prefix = "up-tofu"
	}
	up.vars = func(dir string) tfvars {
		f := landscapeTfvars(readerTfvars(dir, prefix, sshKey, pick), dir, up.landscape)
		// 0.1.0-rc.1 and rc.2 read the project quota before own_project creates the project, which the API answers 404.
		if dir == "full-everything" && (up.previous == "0.1.0-rc.1" || up.previous == "0.1.0-rc.2") {
			f.Settings["quota_checks"] = false
		}
		return f
	}
	return up, true
}

// realLandscape is the landscape endpoint names. Off this machine it has to
// be https, and confirm has to name its host, since a run builds there for
// hours.
func realLandscape(endpoint, confirm string) (string, error) {
	u, err := url.Parse(endpoint)
	if endpoint == "" || err != nil || u.Host == "" {
		return "", fmt.Errorf("%s is %q. It's the endpoint to apply against, which the env file make real-api-stack writes sets, "+
			"and TESTING.md lists what a landscape sets", provider.EnvVar("ENDPOINT"), endpoint)
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		// A test stands the fake in for a landscape with hardware on
		// loopback, as hardware mode's own test does.
		if os.Getenv("REAL_API_HARDWARE_TEST_LOOPBACK") != "1" {
			return landscapeKind, nil
		}
		if confirm != u.Host {
			return "", fmt.Errorf("UPGRADE_REAL_CONFIRM is %q, and %s's host is %q. They have to match", confirm, provider.EnvVar("ENDPOINT"), u.Host)
		}
		return landscapeHardware, nil
	}
	switch {
	case confirm == "":
		return "", fmt.Errorf("UPGRADE_REAL=1 against %s applies the walkthroughs on that landscape and destroys them again, for hours. "+
			"Confirm the landscape by naming its host: UPGRADE_REAL_CONFIRM=%s make upgrade-test-real", u.Host, u.Host)
	case confirm != u.Host:
		return "", fmt.Errorf("UPGRADE_REAL_CONFIRM is %q, and %s's host is %q. They have to match", confirm, provider.EnvVar("ENDPOINT"), u.Host)
	case u.Scheme != "https":
		return "", fmt.Errorf("%s is %s. Use https, or the credential and every request go to it in the clear", provider.EnvVar("ENDPOINT"), endpoint)
	}
	return landscapeHardware, nil
}

// useRealEndpoint points the test at the endpoint the run started with, in
// place of the fake, and refuses what a run there couldn't undo.
func useRealEndpoint(t *testing.T) string {
	t.Helper()
	for _, k := range realEnvNames {
		v, ok := realEnv[k]
		t.Setenv(k, v)
		if !ok {
			_ = os.Unsetenv(k)
		}
	}
	landscape, err := realLandscape(os.Getenv(provider.EnvVar("ENDPOINT")), os.Getenv("UPGRADE_REAL_CONFIRM"))
	if err != nil {
		t.Fatal(err)
	}
	need := []string{provider.EnvVar("REGION"), provider.EnvVar("PROJECT"), "REAL_API_ORG_CLIENT_ID", "REAL_API_ORG_CLIENT_SECRET"}
	if landscape == landscapeHardware {
		need = []string{provider.EnvVar("REGION"), provider.EnvVar("PROJECT"), provider.EnvVar("CLIENT_ID"),
			provider.EnvVar("CLIENT_SECRET"), "REAL_API_CLUSTER_TYPE"}
	}
	for _, k := range need {
		if os.Getenv(k) == "" {
			t.Fatalf("%s is not set. The env file make real-api-stack writes sets it, and TESTING.md lists what a landscape sets", k)
		}
	}
	// Every run names the API it ran against, so no result reads as proof
	// for another: on hardware by hardware mode's rule, on kind from the
	// stack's images.
	if landscape == landscapeHardware {
		api, source, err := realapi.LandscapeAPIVersion()
		if err != nil {
			t.Fatal(err)
		}
		logUpgradeAPI(t, landscape, api, source)
	}
	if landscape == landscapeKind {
		var out bytes.Buffer
		api, err := realapi.StackCheck(context.Background(), &out, "../..")
		if err != nil {
			t.Fatalf("the kind stack isn't ready to upgrade from. REAL_API_FRESH=1 make real-api-stack rebuilds it clean, "+
				"and the env file it writes goes in this run's environment: %v\n%s", err, out.String())
		}
		logUpgradeAPI(t, landscape, api, "read from the API's images")
		// cluster-own-project's project needs organizations-admin, so the walkthroughs run as the organization's account.
		t.Setenv(provider.EnvVar("CLIENT_ID"), os.Getenv("REAL_API_ORG_CLIENT_ID"))
		t.Setenv(provider.EnvVar("CLIENT_SECRET"), os.Getenv("REAL_API_ORG_CLIENT_SECRET"))
		// The provider skips the 1s poll floor on a loopback endpoint.
		t.Setenv(provider.EnvVar("POLL_INTERVAL"), "200ms")
	}
	// A credential gets ten token mints a minute on the real API, and a command
	// that signs in mints one to three (measured on the fake), so each waits
	// UPGRADE_PACE seconds first, as the removed script's did. Counting the
	// wait from the last one's start instead put 15 mints in a minute.
	pace := cmp.Or(os.Getenv("UPGRADE_PACE"), "7")
	if _, err := strconv.Atoi(pace); err != nil {
		t.Fatalf("UPGRADE_PACE is %q, not a whole number of seconds", pace)
	}
	paced := filepath.Join(t.TempDir(), "paced")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in plan|apply|destroy|refresh|import) sleep %s ;; esac\nexec '%s' \"$@\"\n",
		pace, os.Getenv("TF_ACC_TERRAFORM_PATH"))
	if err := os.WriteFile(paced, []byte(script), 0o700); err != nil { //nolint:gosec // the CLI under test, paced
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", paced)
	t.Logf("landscape: %s, endpoint %s", landscape, os.Getenv(provider.EnvVar("ENDPOINT")))
	return landscape
}

// landscapeTfvars is f with what the landscape can't serve switched off.
func landscapeTfvars(f tfvars, dir, landscape string) tfvars {
	f.Settings = map[string]any{}
	if landscape == landscapeHardware {
		// What the runner named, not what look/ listed first: on a shared landscape that's someone else's.
		f.Values["region"], f.Values["project"] = os.Getenv(provider.EnvVar("REGION")), os.Getenv(provider.EnvVar("PROJECT"))
		f.Values["cluster_type"] = os.Getenv("REAL_API_CLUSTER_TYPE")
		if pool := os.Getenv("REAL_API_ADDRESS_POOL"); pool != "" && strings.HasPrefix(dir, "full") {
			f.Settings["address_pool"] = pool
		}
	}
	switch {
	case dir == "full-everything" && landscape == landscapeFake:
		// The previous release can't create an instance group on a type with a pool full/ doesn't name.
		f.Values["cluster_type"] = "gpu-single"
	case dir == "full-everything" && landscape == landscapeKind:
		// A kind stack has no host for an instance group, which vpc_peering peers with, and no storage service.
		f.Everything, f.Build = false, map[string]bool{"own_project": true}
	case strings.HasPrefix(dir, "full") && landscape == landscapeHardware:
		// No address serves the webhook, and a project needs organizations-admin, which the landscape's account doesn't carry.
		f.Build = map[string]bool{"webhook": false, "own_project": false}
	}
	return f
}

// candidateVersion is this build, as the mirror serves it to the walkthrough.
const candidateVersion = "0.0.0-upgrade-candidate"

// workDir is where a case works: a test temporary directory, or with
// UPGRADE_KEEP=1 one that outlives the run, which it names.
func (up upgradeRun) workDir(t *testing.T) string {
	t.Helper()
	if !up.keep {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp("", "k0rdent-upgrade-") //nolint:usetesting // it has to outlive the test
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("UPGRADE_KEEP=1: the working directory is %s", dir)
	return dir
}

// walkthroughCase runs one walkthrough directory as the removed script did,
// one command at a time: the previous release applies it and plans it empty,
// then this build reads its state with show -json, plans it, and destroys it.
// Four of the commands sign in, as there. What it built is destroyed with
// whichever release last installed, whatever happened.
func (up upgradeRun) walkthroughCase(t *testing.T, dir string, cover func(*tfjson.State)) {
	t.Helper()
	w := copyWalkthrough(t, up.walkthrough, dir, up.workDir(t), upgradeEnv(dir))
	w.fill(up.vars(dir))
	install := func(from, to string) {
		w.edit("main.tf", func(s string) (string, error) {
			return strings.Replace(s, fmt.Sprintf("version = %q", from), fmt.Sprintf("version = %q", to), 1), nil
		})
		w.run("init", "-upgrade", "-input=false")
	}
	t.Cleanup(func() {
		if _, err := w.try("destroy", "-auto-approve", "-input=false"); err != nil {
			t.Errorf("what %s built may still be there: %v", dir, err)
		}
	})
	w.run("init", "-input=false")
	w.run("apply", "-auto-approve", "-input=false")
	if _, err := w.try("plan", "-detailed-exitcode", "-input=false", "-out=baseline.plan"); err != nil {
		t.Fatalf("%s doesn't plan empty on its own state, so an upgrade diff can't be told apart: %v", up.previous, err)
	}
	baseline := w.plan("baseline.plan")
	cover(baseline.PriorState)
	install(up.previous, candidateVersion)
	var found []string
	// What tooling reads, before this build's plan writes anything back.
	if _, err := w.try("show", "-json"); err != nil {
		found = append(found, findingShow)
		t.Log(err)
	}
	_, planErr := w.try("plan", "-detailed-exitcode", "-input=false", "-out=upgrade.plan")
	var exit *exec.ExitError
	if planErr == nil || (errors.As(planErr, &exit) && exit.ExitCode() == 2) {
		p := w.plan("upgrade.plan")
		found = append(found, plannedFindings(p)...)
		priorDrift := driftOf(baseline, nil, "")
		if err := sameDrift(driftOf(p, priorDrift, up.previous), walkthroughDrift(dir, up.landscape)); err != nil {
			t.Error(err)
		}
	} else {
		found = append(found, findingPlan)
		t.Log(planErr)
		install(candidateVersion, up.previous) // this build can't plan it, so the release that made it destroys it
	}
	accept, acceptErr := acceptedFor(walkthroughAccept[dir], up.previous, up.chosen)
	if acceptErr == nil {
		acceptErr = sameFindings(dir, found, accept)
	}
	if acceptErr != nil {
		t.Error(acceptErr)
	}
	if dir == changedWalkthrough && planErr == nil && len(found) == 0 && !t.Failed() {
		t.Run("then this build scales it, sets a create token and adopts it from fresh state", func(t *testing.T) {
			changeAfterUpgrade(t, w)
		})
	}
}

// previousReleaseTypes is every resource type the previous release registers,
// from `providers schema -json` under the CLI under test.
func previousReleaseTypes(t *testing.T, previous string) []string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.tf"), requirePrevious(previous))
	runCLI(t, dir, "init", "-input=false", "-no-color")
	var schema struct {
		ProviderSchemas map[string]struct {
			ResourceSchemas map[string]json.RawMessage `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(runCLI(t, dir, "providers", "schema", "-json"), &schema); err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, p := range schema.ProviderSchemas {
		types = slices.AppendSeq(types, maps.Keys(p.ResourceSchemas))
	}
	if len(types) == 0 {
		t.Fatalf("%s registers no resource types, or its schema couldn't be read", previous)
	}
	return types
}

func requirePrevious(previous string) string {
	return fmt.Sprintf("terraform {\n  required_providers {\n    %s = { source = %q, version = %q }\n  }\n}\n",
		provider.ProviderTypeName, previousSource, previous)
}

// retry is three tries, since a registry or the release's download host can have a bad minute.
func retry(t *testing.T, what string, try func() error) {
	t.Helper()
	var err error
	if !testwait.Retry(t.Context(), 3, 0, func(attempt int) (bool, time.Duration) {
		if err = try(); err == nil {
			return true, 0
		}
		t.Logf("%s, try %d of 3: %v", what, attempt, err)
		return false, time.Duration(attempt*5) * time.Second
	}) {
		t.Fatalf("%s: %v", what, err)
	}
}

// mirrorRelease verifies the previous release against its checked-in lock,
// builds the candidate beside it, and returns the filesystem mirror config.
func mirrorRelease(t *testing.T, previous string) string {
	t.Helper()
	dir := t.TempDir()
	mirror := filepath.Join(dir, "mirror")
	host := "registry.terraform.io"
	if underOpenTofu(t) {
		host = openTofuRegistry
	}
	lockPath := filepath.Join("testdata", "upgrade-locks", "v"+previous+".lock.hcl")
	lock, err := upgradeLockForCLI(lockPath, host)
	if err != nil {
		t.Fatalf("read the upgrade lock for v%s: %v. See TESTING.md for how to pin a release", previous, err)
	}
	writeFile(t, filepath.Join(dir, ".terraform.lock.hcl"), lock)
	writeFile(t, filepath.Join(dir, "main.tf"), requirePrevious(previous))
	retry(t, "mirroring "+previous, func() error {
		_, err := tryCLI(dir, "providers", "mirror", "-platform="+runtime.GOOS+"_"+runtime.GOARCH, mirror)
		return err
	})
	rc := filepath.Join(dir, "mirror.tfrc")
	writeFile(t, rc, fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", mirror))
	env := environWithout("TF_CLI_CONFIG_FILE", "TF_CLI_ARGS", "TF_CLI_ARGS_init", "TF_DATA_DIR",
		"TF_PLUGIN_CACHE_DIR", "TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE")
	env = append(env, "TF_CLI_CONFIG_FILE="+rc)
	if _, _, err := execIn(env, dir, "", os.Getenv("TF_ACC_TERRAFORM_PATH"), "init", "-input=false", "-lockfile=readonly", "-no-color"); err != nil {
		t.Fatalf("verify the v%s upgrade archive against %s: %v", previous, lockPath, err)
	}
	t.Logf("verified the v%s upgrade archive against %s", previous, lockPath)
	bin := filepath.Join(mirror, host, previousSource, candidateVersion, runtime.GOOS+"_"+runtime.GOARCH,
		"terraform-provider-"+provider.ProviderTypeName+"_v"+candidateVersion)
	buildProvider(t, candidateVersion, bin)
	return rc
}

func upgradeLockForCLI(path, host string) (string, error) {
	lock, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var config struct {
		Provider struct {
			Source string   `hcl:"source,label"`
			Hashes []string `hcl:"hashes"`
			Rest   hcl.Body `hcl:",remain"`
		} `hcl:"provider,block"`
	}
	if err := hclsimple.Decode(path, lock, nil, &config); err != nil {
		return "", err
	}
	source := "registry.terraform.io/" + previousSource
	if config.Provider.Source != source || len(config.Provider.Hashes) == 0 {
		return "", fmt.Errorf("%s must lock %s with archive hashes", path, source)
	}
	for _, hash := range config.Provider.Hashes {
		digest, archive := strings.CutPrefix(hash, "zh:")
		if _, err := hex.DecodeString(digest); !archive || len(digest) != sha256.Size*2 || err != nil {
			return "", fmt.Errorf("%s: expected a zh: SHA-256 archive hash, got %q", path, hash)
		}
	}
	return strings.Replace(string(lock), strconv.Quote(source), strconv.Quote(host+"/"+previousSource), 1), nil
}

func TestUpgradeLockRequiresArchiveHashes(t *testing.T) {
	t.Parallel()
	const source = "registry.terraform.io/k0rdent/k0rdent"
	path := filepath.Join(t.TempDir(), ".terraform.lock.hcl")
	writeFile(t, path, fmt.Sprintf("provider %q {\n  version = \"0.1.0\"\n}\n", source))
	if _, err := upgradeLockForCLI(path, openTofuRegistry); err == nil || !strings.Contains(err.Error(), "hashes") {
		t.Fatalf("version-only lock: want an error naming the missing hashes, got %v", err)
	}
	lock, err := upgradeLockForCLI(filepath.Join("testdata", "upgrade-locks", "v0.1.0.lock.hcl"), openTofuRegistry)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lock, strconv.Quote(openTofuRegistry+"/k0rdent/k0rdent")) {
		t.Fatalf("OpenTofu lock names the wrong provider: %s", lock)
	}
}

// logUpgradeAPI says which API this run upgrades against.
func logUpgradeAPI(t *testing.T, landscape, api, source string) {
	t.Helper()
	t.Logf("upgrading against API %s, %s, on %s", api, source, landscape)
}

// previousRelease is the release PREVIOUS names, which a registry has to
// serve, and chosen is true. Without it, it's the newest release CHANGELOG.md
// dates that both registries serve. Only the newest may be missing from them,
// since the release pull request dates its heading before it's published.
func previousRelease(t *testing.T) (v string, chosen bool) {
	t.Helper()
	if named := os.Getenv("PREVIOUS"); named != "" {
		v, err := parsePrevious(named)
		if err != nil {
			t.Fatal(err)
		}
		if missing := unserved(t, v); len(missing) > 0 {
			t.Fatalf("PREVIOUS is %s, and %s", v, notServedBy(missing))
		}
		t.Logf("upgrading from %s, as PREVIOUS says. Accepted findings from other releases aren't read", v)
		return v, true
	}
	return previousReleaseIn(t, "../..", func(host, version string) bool { return served(t, host, version) })
}

func previousReleaseIn(t *testing.T, root string, serves func(host, version string) bool) (string, bool) {
	t.Helper()
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	releases := releasenotes.Releases(changelog)
	headTags := strings.Fields(upgradeGit(t, root, "tag", "--points-at", "HEAD", "-l", "v*"))
	branch := strings.TrimSpace(upgradeGit(t, root, "branch", "--show-current"))
	line := ""
	if match := regexp.MustCompile(`^release-v([0-9]+\.[0-9]+)\.x$`).FindStringSubmatch(branch); match != nil {
		line = match[1]
	}
	var candidates []string
	for _, v := range releases {
		switch {
		case slices.Contains(headTags, "v"+v):
			t.Logf("%s is tagged at this checkout, so it isn't a predecessor", v)
		case line != "" && !releaseAtOrBefore(v, line):
			t.Logf("%s is newer than release line %s", v, line)
		default:
			candidates = append(candidates, v)
		}
	}
	var why []string
	limit := min(2, len(candidates))
	if limit == 0 {
		candidates = firstReleaseCandidates(t, root, releases, headTags)
		limit = len(candidates)
	}
	for _, v := range candidates[:limit] {
		var missing []string
		for _, host := range []string{"registry.terraform.io", openTofuRegistry} {
			if !serves(host, v) {
				missing = append(missing, host)
			}
		}
		if len(missing) == 0 {
			for _, w := range why {
				t.Log(w)
			}
			return v, false
		}
		why = append(why, fmt.Sprintf("%s is in CHANGELOG.md, and %s", v, notServedBy(missing)))
	}
	t.Fatalf("no release to upgrade from: %s", strings.Join(append(why, "only the newest may be unpublished"), ", "))
	return "", false
}

func firstReleaseCandidates(t *testing.T, root string, releases, headTags []string) []string {
	t.Helper()
	if len(releases) != 1 {
		return nil
	}
	finalTag := "v" + releases[0]
	if !slices.Contains(headTags, finalTag) {
		return nil
	}
	tags := strings.Fields(upgradeGit(t, root, "tag", "--merged", "HEAD", "--list", finalTag+"-rc.*"))
	semver.Sort(tags)
	slices.Reverse(tags)
	var versions []string
	for _, tag := range tags {
		if !semver.IsValid(tag) || slices.Contains(headTags, tag) {
			continue
		}
		path := filepath.Join(root, "internal", "acceptance", "testdata", "upgrade-locks", tag+".lock.hcl")
		if entry, err := os.Stat(path); err == nil && entry.Mode().IsRegular() {
			versions = append(versions, strings.TrimPrefix(tag, "v"))
		}
	}
	return versions
}

var releaseVersion = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// parsePrevious reads PREVIOUS: a release or a candidate, with or without a v.
func parsePrevious(s string) (string, error) {
	if v := strings.TrimPrefix(s, "v"); releaseVersion.MatchString(v) {
		return v, nil
	}
	return "", fmt.Errorf("PREVIOUS is %q, not a release such as 0.1.0 or 0.1.0-rc.2", s)
}

func releaseAtOrBefore(v, line string) bool {
	var major, minor, patch int
	if _, err := fmt.Sscanf(strings.SplitN(v, "-", 2)[0], "%d.%d.%d", &major, &minor, &patch); err != nil {
		return false
	}
	var lineMajor, lineMinor int
	if _, err := fmt.Sscanf(line, "%d.%d", &lineMajor, &lineMinor); err != nil {
		return false
	}
	return major < lineMajor || major == lineMajor && minor <= lineMinor
}

func notServedBy(hosts []string) string {
	if len(hosts) == 1 {
		return hosts[0] + " doesn't serve it"
	}
	return strings.Join(hosts, " and ") + " don't serve it"
}

func unserved(t *testing.T, v string) []string {
	t.Helper()
	var missing []string
	for _, host := range []string{"registry.terraform.io", openTofuRegistry} {
		if !served(t, host, v) {
			missing = append(missing, host)
		}
	}
	return missing
}

func upgradeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(environWithout("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func TestPreviousReleaseSkipsCheckoutAndHonoursReleaseBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, branch, headTag, want string
		releases                    []string
	}{
		{"published HEAD", "", "v0.2.0", "0.1.0", []string{"0.2.0", "0.1.0"}},
		{"maintenance branch", "release-v0.1.x", "", "0.1.0", []string{"0.3.0", "0.2.0", "0.1.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			upgradeGit(t, root, "init", "-q")
			var changelog strings.Builder
			for _, release := range tc.releases {
				fmt.Fprintf(&changelog, "## [%s] - 2026-11-06\n", release)
			}
			writeFile(t, filepath.Join(root, "CHANGELOG.md"), changelog.String())
			upgradeGit(t, root, "add", "CHANGELOG.md")
			upgradeGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "fixture")
			if tc.headTag != "" {
				upgradeGit(t, root, "tag", tc.headTag)
			}
			if tc.branch != "" {
				upgradeGit(t, root, "checkout", "-q", "-b", tc.branch)
			}
			got, chosen := previousReleaseIn(t, root, func(_, _ string) bool { return true })
			if chosen || got != tc.want {
				t.Fatalf("previousReleaseIn() = %q, chosen %t, want %q, chosen false", got, chosen, tc.want)
			}
		})
	}
}

func TestFirstReleaseUsesCandidate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	upgradeGit(t, root, "init", "-q")
	writeFile(t, filepath.Join(root, "CHANGELOG.md"), "## [0.1.0] - 2026-11-06\n")
	locks := filepath.Join(root, "internal", "acceptance", "testdata", "upgrade-locks")
	if err := os.MkdirAll(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(locks, "v0.1.0-rc.2.lock.hcl"), "fixture lock")
	upgradeGit(t, root, "add", ".")
	upgradeGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "fixture")
	for _, tag := range []string{"v0.1.0-rc.2", "v0.1.0-rc.3"} {
		upgradeGit(t, root, "tag", tag)
	}
	upgradeGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "--allow-empty", "-m", "first final release")
	upgradeGit(t, root, "tag", "v0.1.0")
	upgradeGit(t, root, "checkout", "--detach", "v0.1.0")
	got, chosen := previousReleaseIn(t, root, func(_, _ string) bool { return true })
	if got != "0.1.0-rc.2" || chosen {
		t.Fatalf("predecessor = %q, explicitly chosen=%t, want the locked release candidate", got, chosen)
	}
}

func TestPreviousTakesAReleaseOrACandidate(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"0.1.0": "0.1.0", "v0.1.0-rc.2": "0.1.0-rc.2", "0.1": "", "latest": "", "0.1.0+build": ""} {
		if got, err := parsePrevious(in); got != want || (want == "") != (err != nil) {
			t.Errorf("parsePrevious(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
}

func served(t *testing.T, host, version string) bool {
	t.Helper()
	var list struct{ Versions []struct{ Version string } }
	retry(t, "listing what "+host+" serves", func() error {
		resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: provider.NewPlatformTransport()}).Get("https://" + host + "/v1/providers/" + previousSource + "/versions")
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("answered %s", resp.Status)
		}
		return json.NewDecoder(resp.Body).Decode(&list)
	})
	return slices.ContainsFunc(list.Versions, func(v struct{ Version string }) bool { return v.Version == version })
}

// releaseWalkthrough writes the previous release's examples/walkthrough from
// its tag, with each main.tf pinned to it, and lists the directories the
// landscape can apply, and full-everything, full/ with its build switches on.
func releaseWalkthrough(t *testing.T, previous, landscape string) (string, []string) {
	t.Helper()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", "../.."}, args...)...)
		cmd.Env = testutil.GitEnv()
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %s: %v. git fetch --tags", strings.Join(args, " "), err)
		}
		return string(out)
	}
	root, tag := t.TempDir(), "v"+previous
	const src = `source = "k0rdent/k0rdent"`
	var dirs []string
	for _, path := range strings.Fields(git("ls-tree", "-r", "--name-only", tag, "--", "examples/walkthrough")) {
		dir, file, _ := strings.Cut(strings.TrimPrefix(path, "examples/walkthrough/"), "/")
		// nodes/ needs a real cluster's API server, which the fake doesn't run.
		// cluster-own-project's project needs organizations-admin, which a
		// landscape's service account doesn't carry.
		if dir == "nodes" || (dir == "cluster-own-project" && landscape == landscapeHardware) ||
			!strings.HasSuffix(file, ".tf") && file != "terraform.tfvars" || strings.Contains(file, "/") {
			continue
		}
		body := git("show", tag+":"+path)
		if file == "main.tf" {
			if strings.Count(body, src) != 1 {
				t.Fatalf("%s names %s other than once", path, src)
			}
			body = strings.Replace(body, src, fmt.Sprintf("%s, version = %q", src, previous), 1)
			dirs = append(dirs, dir)
			if dir == "full" && landscape == landscapeKind {
				body = dropSubnetPoolCheck(t, body)
			}
		}
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, dir, file), body)
	}
	if slices.Contains(dirs, "full") {
		dirs = append(dirs, "full-everything")
	}
	return root, dirs
}

// dropSubnetPoolCheck removes full/'s postcondition that a subnet's CIDR is
// inside its pool. A kind stack answers a CIDR without allocating it from the
// pool, and the subnet is still in state, so only the check goes.
func dropSubnetPoolCheck(t *testing.T, body string) string {
	t.Helper()
	i := strings.Index(body, "    postcondition {\n      condition = self.cidr != \"\"")
	if i < 0 {
		t.Fatal(errors.New("full/main.tf has no subnet postcondition on self.cidr any more"))
	}
	j := i + strings.Index(body[i:], "error_message")
	j += strings.Index(body[j:], "    }\n") + len("    }\n")
	return body[:i] + body[j:]
}

// Off this machine, a run needs https and the host named, so it can't build
// on a landscape by accident.
func TestTheRealUpgradeRefusesALandscapeItWasntToldOf(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ endpoint, confirm, want, refusal string }{
		{"http://localhost:14000", "", landscapeKind, ""},
		{"http://127.0.0.1:8080", "", landscapeKind, ""},
		{"https://api.example.com", "", "", "UPGRADE_REAL_CONFIRM=api.example.com make upgrade-test-real"},
		{"https://api.example.com", "other.example.com", "", "They have to match"},
		{"http://api.example.com", "api.example.com", "", "Use https"},
		{"https://api.example.com", "api.example.com", landscapeHardware, ""},
		{"", "", "", "the endpoint to apply against"},
	} {
		got, err := realLandscape(c.endpoint, c.confirm)
		if got != c.want || (c.refusal == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.refusal)) {
			t.Errorf("realLandscape(%q, %q) = %q, %v, want %q refusing with %q", c.endpoint, c.confirm, got, err, c.want, c.refusal)
		}
	}
}
