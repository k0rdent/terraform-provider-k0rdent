package acceptance

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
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

var upgradeStackCheck = realapi.StackCheck

// upgradeRun is what every case of one upgrade test shares.
type upgradeRun struct {
	previous, landscape, walkthrough string
	dirs                             []string
	omitted                          map[string]string
	vars                             func(dir string) tfvars
	prefix                           string // starts the name of everything the run makes
	// chosen is PREVIOUS naming the release, partial DIRS naming the
	// directories, and keep UPGRADE_KEEP=1 keeping the working directories.
	chosen, partial, keep bool
	// oneFull checks full/ on full-everything's cluster, before the parts that
	// full/ leaves off are switched on. A hardware run sets UPGRADE_ONE_FULL=1.
	oneFull bool
	// change is what this build does to cluster/'s cluster after its empty plan.
	change upgradeChange
}

type upgradeChange struct {
	name string
	run  func(*testing.T, upgradeRun, walkthroughDir)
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
	if os.Getenv("ACC_REAL_CONFIRM") != "" && os.Getenv("UPGRADE_REAL") != "1" {
		t.Fatal("ACC_REAL_CONFIRM is set, so the upgrade would inherit the real acceptance endpoint. " +
			"Use UPGRADE_REAL=1 and UPGRADE_REAL_CONFIRM with make upgrade-test-real, or clear ACC_REAL_CONFIRM for make upgrade-test")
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
	up.selectDirs(t)
	if os.Getenv("UPGRADE_ONE_FULL") == "1" {
		if slices.Contains(up.dirs, "full") || !slices.Contains(up.dirs, "full-everything") {
			t.Fatal("UPGRADE_ONE_FULL=1 checks full on full-everything's cluster, so leave full out and full-everything in")
		}
		up.oneFull = true
	}
	up.omitted = up.coverageExceptions(t)
	look := copyWalkthrough(t, up.walkthrough, "look", t.TempDir(), nil).paceUpgradeMints()
	look.run("init", "-input=false")
	pick := pickLook(look)
	sshKey, secret := walkthroughSecrets(t)
	k, v, _ := strings.Cut(secret, "=")
	t.Setenv(k, v)
	up.prefix = upgradePrefix(underOpenTofu(t))
	up.vars = func(dir string) tfvars {
		f := up.landscapeTfvars(readerTfvars(dir, up.prefix, sshKey, pick), dir)
		// 0.1.0-rc.1 and rc.2 read the project quota before own_project creates the project, which the API answers 404.
		if dir == "full-everything" && (os.Getenv(poolcapacity.SourceSetting) == poolcapacity.OrgMachines ||
			up.previous == "0.1.0-rc.1" || up.previous == "0.1.0-rc.2") {
			f.Settings["quota_checks"] = false
		}
		return f
	}
	return up, true
}

// upgradePrefix gives each run a fresh prefix. The previous release deletes by
// name, so test names must avoid collisions with existing objects.
func upgradePrefix(tofu bool) string {
	cli := "terraform"
	if tofu {
		cli = "tofu"
	}
	var random [4]byte
	_, _ = rand.Read(random[:])
	return fmt.Sprintf("up-%s-%x", cli, random)
}

// requireRunNames fails if the directory made something without the run's prefix
// in its name.
func requireRunNames(t *testing.T, state *tfjson.State, prefix string) {
	t.Helper()
	if state == nil || state.Values == nil || state.Values.RootModule == nil {
		return
	}
	ownVPCs := runVPCs(state.Values.RootModule.Resources, prefix)
	for _, r := range state.Values.RootModule.Resources {
		// The platform picks a webhook subscription's ID. A hardware run makes none.
		if r.Mode != tfjson.ManagedResourceMode || r.Type == webhookType || !strings.HasPrefix(r.Type, provider.ProviderTypeName+"_") {
			continue
		}
		id, ok := r.AttributeValues["id"]
		if !ok {
			id = r.AttributeValues["vpc"] // a VPC's security groups have no ID
			// The platform picks a VPC's ID too, so its owner has to be this run's.
			if vpc, named := id.(string); named && ownVPCs[vpc] {
				continue
			}
		}
		if !strings.Contains(fmt.Sprint(id), prefix+"-") {
			t.Errorf("%s has ID %q without this run's %q, so the previous release's destroy can reach somebody else's object", r.Address, id, prefix)
		}
	}
}

// runVPCs are the VPCs of the clusters and instance groups with the run's prefix.
func runVPCs(resources []*tfjson.StateResource, prefix string) map[string]bool {
	own := map[string]bool{}
	for _, r := range resources {
		if r.Mode != tfjson.ManagedResourceMode || r.Type != clusterType && r.Type != instanceGroupType {
			continue
		}
		id, named := r.AttributeValues["id"].(string)
		if vpc, owned := r.AttributeValues["vpc"].(string); named && owned && vpc != "" && strings.Contains(id, prefix+"-") {
			own[vpc] = true
		}
	}
	return own
}

func TestUpgradeVPCBelongsToTheRun(t *testing.T) {
	t.Parallel()
	owner := func(kind, id, vpc string) *tfjson.StateResource {
		return &tfjson.StateResource{Mode: tfjson.ManagedResourceMode, Type: kind, AttributeValues: map[string]any{"id": id, "vpc": vpc}}
	}
	data := owner(clusterType, "up-tofu-1-data", "vpc-data")
	data.Mode = tfjson.DataResourceMode
	own := runVPCs([]*tfjson.StateResource{
		owner(clusterType, "up-tofu-1-walkthrough", "vpc-a1"),
		owner(instanceGroupType, "up-tofu-1-hosts", "vpc-b2"),
		owner(clusterType, "somebody-else", "vpc-c3"),
		owner(clusterType, "up-tofu-12-walkthrough", "vpc-d4"),
		owner(clusterType, "up-tofu-1-empty", ""),
		owner(networkType, "up-tofu-1-net", "vpc-e5"),
		data,
	}, "up-tofu-1")
	if want := map[string]bool{"vpc-a1": true, "vpc-b2": true}; !maps.Equal(own, want) {
		t.Errorf("the run's VPCs = %v, want %v", own, want)
	}
}

func TestUpgradeNamesAreNewInEveryRun(t *testing.T) {
	t.Parallel()
	shape := regexp.MustCompile(`^[a-z]([-a-z0-9]{0,30}[a-z0-9])?$`) // what the examples accept
	for _, tofu := range []bool{false, true} {
		first, second := upgradePrefix(tofu), upgradePrefix(tofu)
		if first == second || !shape.MatchString(first) {
			t.Errorf("two runs have the prefixes %q and %q", first, second)
		}
	}
}

// selectDirs narrows the run to the directories DIRS names, or leaves out the
// one UPGRADE_EXCEPT names, which a hardware run's first step already applied.
func (up *upgradeRun) selectDirs(t *testing.T) {
	t.Helper()
	want, except := strings.Fields(os.Getenv("DIRS")), strings.Fields(os.Getenv("UPGRADE_EXCEPT"))
	if len(want) > 0 && len(except) > 0 {
		t.Fatal("DIRS and UPGRADE_EXCEPT both choose the directories. Set one of them")
	}
	for _, d := range slices.Concat(want, except) {
		if !slices.Contains(up.dirs, d) {
			t.Fatalf("DIRS or UPGRADE_EXCEPT names %s, which isn't a directory of v%s's examples/walkthrough this run applies. Those are: %s",
				d, up.previous, strings.Join(up.dirs, " "))
		}
	}
	if len(want) > 0 {
		up.dirs, up.partial = want, true
	}
	up.dirs = slices.DeleteFunc(slices.Clone(up.dirs), func(d string) bool { return slices.Contains(except, d) })
}

func TestUpgradeSelectsDirectories(t *testing.T) {
	for _, tc := range []struct {
		name, dirs, except string
		want               []string
		partial            bool
	}{
		{name: "all", want: []string{"cluster", "full", "network"}},
		{name: "named", dirs: "cluster", want: []string{"cluster"}, partial: true},
		{name: "all but one", except: "cluster", want: []string{"full", "network"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DIRS", tc.dirs)
			t.Setenv("UPGRADE_EXCEPT", tc.except)
			up := upgradeRun{dirs: []string{"cluster", "full", "network"}}
			up.selectDirs(t)
			if !slices.Equal(up.dirs, tc.want) || up.partial != tc.partial {
				t.Errorf("selected %v, partial %t, want %v, %t", up.dirs, up.partial, tc.want, tc.partial)
			}
		})
	}
}

func TestUpgradeRejectsInheritedRealMode(t *testing.T) {
	if os.Getenv("UPGRADE_INHERITED_REAL_CHILD") == "1" {
		t.Setenv("TF_ACC", "1")
		t.Setenv("UPGRADE_TEST", "1")
		t.Setenv("UPGRADE_REAL", "")
		t.Setenv("ACC_REAL_CONFIRM", "inherited-real-run")
		t.Setenv("PREVIOUS", "not-a-release")
		setUpUpgrade(t)
		return
	}

	t.Parallel()

	cmd := exec.Command(os.Args[0], "-test.run=^TestUpgradeRejectsInheritedRealMode$")
	cmd.Env = append(quietEnviron(), "UPGRADE_INHERITED_REAL_CHILD=1", "TF_ACC=1", "UPGRADE_TEST=1", "AGAINST_FAKE=", "ACC_REAL_CONFIRM=inherited-real-run")
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("inherited real mode setup exited without a refusal: %v\n%s", err, out)
	}
	for _, want := range []string{"ACC_REAL_CONFIRM", "UPGRADE_REAL=1"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("inherited real mode refusal doesn't contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "PREVIOUS is") {
		t.Errorf("release selection ran before the inherited real mode refusal:\n%s", out)
	}

	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(makefile), "testacc \\\n\t    ACC_REAL_CONFIRM=") {
		t.Error("the ordinary upgrade-test target doesn't pass ACC_REAL_CONFIRM= as a recursive Make command-line assignment")
	}
}

// coverageExceptions keeps a missing storage catalog local to this run.
// Only the hardware walkthrough turns on file_store against a real API.
func (up upgradeRun) coverageExceptions(t *testing.T) map[string]string {
	t.Helper()
	omitted := maps.Clone(notUpgraded[up.landscape])
	if up.landscape != landscapeHardware || !slices.Contains(up.dirs, "full-everything") {
		return omitted
	}
	region := os.Getenv(provider.EnvVar("REGION"))
	body := landscapeRead(t, "/v1/regions/"+url.PathEscape(region)+"/storage/share-types?offset=0&limit=1&includeTotal=true", http.StatusOK)
	var page k0rdent.ShareTypePage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("reading the share types in %s: %v", region, err)
	}
	if realapi.EmptyShareTypeCatalog(page) {
		omitted[fileStoreType] = realapi.UpgradeStorageSkip
		t.Log(realapi.UpgradeStorageSkip)
	}
	return omitted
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
		api, source, err := realapi.LandscapeAPIVersion(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		logUpgradeAPI(t, landscape, api, source)
	}
	if landscape == landscapeKind {
		var out bytes.Buffer
		api, err := upgradeStackCheck(context.Background(), &out, "../..")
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
	if err := os.WriteFile(paced, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", paced)
	t.Logf("landscape: %s, endpoint %s", landscape, os.Getenv(provider.EnvVar("ENDPOINT")))
	return landscape
}

// landscapeTfvars is f with what the landscape can't serve switched off.
func (up upgradeRun) landscapeTfvars(f tfvars, dir string) tfvars {
	landscape := up.landscape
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
	case dir == changedWalkthrough && landscape == landscapeFake:
		// Exercise the saved refusal even if look/ lists a type with a positive minimum first.
		f.Values["cluster_type"] = "gpu-training"
	case dir == "full-everything" && landscape == landscapeFake:
		// The previous release can't create an instance group on a type with a pool full/ doesn't name.
		f.Values["cluster_type"] = "gpu-single"
	case dir == "full-everything" && landscape == landscapeKind:
		// A kind stack has no host for an instance group, which vpc_peering peers with, and no storage service.
		f.Everything, f.Build = false, map[string]bool{"own_project": true}
	case strings.HasPrefix(dir, "full") && landscape == landscapeHardware:
		// No address serves the webhook, and a project needs organizations-admin, which the landscape's account doesn't carry.
		f.Build = map[string]bool{"webhook": false, "own_project": false}
		if up.omitted[fileStoreType] != "" {
			f.Build["file_store"] = false
		}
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

func (up upgradeRun) runWalkthroughs(t *testing.T, cover func(*tfjson.State)) int {
	t.Helper()
	ran := 0
	var stores []string
	// Walkthrough lists and outputs read resources across the landscape.
	for _, dir := range up.dirs {
		job := up.walkthroughWithOwnNetwork(dir)
		var fileStoreFailure bool
		passed := t.Run("walkthrough/"+dir, func(t *testing.T) {
			job.walkthroughCase(t, dir, cover, &fileStoreFailure)
			if !t.Skipped() {
				ran++
			}
		})
		// Run returns after cleanup. Only a confirmed file-store failure can
		// leave the parent failed while the next hardware directory runs.
		if passed || up.landscape == landscapeFake {
			continue
		}
		if !fileStoreFailure {
			if len(stores) > 0 {
				t.Logf("what the walkthroughs built may still be there after %s", strings.Join(stores, ", "))
			}
			return ran
		}
		store, err := job.checkWalkthroughFileStore(t, dir)
		if err != nil {
			t.Errorf("%s after %s failed: %v", realapi.WalkthroughCleanupUnconfirmed, store, err)
			return ran
		}
		stores = append(stores, store)
	}
	if len(stores) > 0 {
		up.reportWalkthroughFileStores(t, stores)
	}
	return ran
}

// walkthroughCase runs one walkthrough directory as the removed script did,
// one command at a time: the previous release applies it and plans it empty,
// then this build reads its state with show -json, plans it, and destroys it.
// Four of the commands sign in, as there. What it built is destroyed with
// whichever release last installed, whatever happened.
func (up upgradeRun) walkthroughCase(t *testing.T, dir string, cover func(*tfjson.State), fileStoreFailure *bool) {
	t.Helper()
	w := copyWalkthrough(t, up.walkthrough, dir, up.workDir(t), upgradeEnv(dir)).paceUpgradeMints()
	vars := up.vars(dir)
	merged := up.oneFull && dir == "full-everything"
	if merged {
		// The landscape account can't create a project. Using a separate project would
		// move the cluster.
		vars.Build = maps.Clone(vars.Build)
		if vars.Build == nil {
			vars.Build = map[string]bool{}
		}
		vars.Build["own_project"] = false
		if up.landscape == landscapeFake {
			// Like the hardware, it has a pool that full/ doesn't name.
			vars.Values["cluster_type"] = accClusterType
		}
		w.fill(up.partsOff(vars))
	} else {
		w.fill(vars)
	}
	if up.landscape == landscapeHardware {
		w.edit("main.tf", longerTimeouts)
		w.destroyReceipts = &walkthroughDestroyReceipts{byPath: map[string]realapi.SweepObject{}}
	}
	if dir == "full-everything" && (merged || up.landscape == landscapeHardware) {
		w.edit("main.tf", nameEveryGroupPool)
	}
	list := hardwareSweepList(os.Getenv(provider.EnvVar("ENDPOINT")))
	if err := realapi.RecordWalkthroughNames(list, dir, vars); err != nil {
		t.Fatal(err)
	}
	install := func(from, to string) {
		w.edit("main.tf", func(s string) (string, error) {
			return strings.Replace(s, fmt.Sprintf("version = %q", from), fmt.Sprintf("version = %q", to), 1), nil
		})
		w.run("init", "-upgrade", "-input=false")
	}
	leftover := true
	t.Cleanup(func() {
		if !leftover {
			return
		}
		applyStoreFailure := *fileStoreFailure
		*fileStoreFailure = false
		if err := up.settleLeftover(t, dir); err != nil {
			t.Errorf("what %s built may still be there, and nothing was destroyed: %v", dir, err)
			return
		}
		output, err := w.tryCleanupDestroy(up.landscape)
		if err != nil {
			t.Errorf("what %s built may still be there: %v", dir, err)
		}
		*fileStoreFailure = applyStoreFailure && (err == nil || onlyUpgradeFileStoreError(output, err))
	})
	w.run("init", "-input=false")
	if merged {
		up.checkPartsOff(t, w, vars, cover, install)
	}
	output, err := w.applyRecorded()
	if err != nil {
		if dir != changedWalkthrough || !failedClusterCreate(output, err) {
			*fileStoreFailure = up.landscape == landscapeHardware && dir == "full-everything" && !t.Failed() && onlyUpgradeFileStoreError(output, err)
			t.Fatalf("%s: %v", dir, err)
		}
		cleanupErr := up.confirmNothingLeft(t, w, err)
		leftover = false
		if cleanupErr != nil {
			t.Fatal(cleanupErr)
		}
		t.FailNow()
	}
	if _, err := w.try("plan", "-detailed-exitcode", "-input=false", "-out=baseline.plan"); err != nil {
		t.Fatalf("%s doesn't plan empty on its own state, so an upgrade diff can't be told apart: %v", up.previous, err)
	}
	baseline := w.plan("baseline.plan")
	cover(baseline.PriorState)
	requireRunNames(t, baseline.PriorState, up.prefix)
	install(up.previous, candidateVersion)
	if !up.cleanUpgrade(t, w, dir, baseline, install) {
		return
	}
	switch {
	case dir == "full-everything" && (merged || up.landscape == landscapeHardware):
		passedSoFar := !t.Failed()
		step(t, testmatrix.UpgradeDestroy, func(t *testing.T) {
			w := w
			w.t = t
			w.requireMade(upgradedCluster(t, w, w.fullClusterAddress()).path())
			if err := up.settleLeftover(t, dir); err != nil {
				leftover = false // A refused destroy must leave the cluster for the sweep.
				t.Fatalf("nothing was destroyed: %v", err)
			}
			output, err := w.destroyWithoutToken(&leftover)
			if err != nil {
				*fileStoreFailure = up.landscape == landscapeHardware && passedSoFar && onlyUpgradeFileStoreError(output, err)
				t.Fatalf("what %s built may still be there: %v", dir, err)
			}
		})
	case dir == changedWalkthrough:
		t.Run(up.change.name, func(t *testing.T) {
			w := w
			w.t = t
			w.requireMade(up.clusterPath())
			up.change.run(t, up, w)
		})
	}
}

func (up upgradeRun) cleanUpgrade(t *testing.T, w walkthroughDir, dir string, baseline *tfjson.Plan, install func(string, string)) bool {
	t.Helper()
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
	return planErr == nil && len(found) == 0 && !t.Failed()
}

func failedClusterCreate(output []byte, err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() <= 0 || exit.ExitCode() >= 128 {
		return false
	}
	for _, marker := range []string{"Creation complete", "Apply complete!", "signal:", "Interrupt received", "Execution halted"} {
		if bytes.Contains(output, []byte(marker)) {
			return false
		}
	}
	return bytes.Contains(output, []byte("k0rdent_kubernetes_cluster.")) && bytes.Contains(output, []byte("Creating..."))
}

// confirmNothingLeft deletes what the previous release's failed create of the
// cluster left, and logs PreviousReleaseCreateFailed only once the platform
// answers 404 for it. It fails the test at once when a leftover may remain.
func (up upgradeRun) confirmNothingLeft(t *testing.T, w walkthroughDir, createErr error) error {
	t.Helper()
	path := up.clusterPath()
	if up.landscape == landscapeHardware {
		if err := waitForHardwareCleanup(t, hardwareCleanupTarget{path: path, uid: *w.madeUID}); err != nil {
			return fmt.Errorf("the previous release's create failed: %v\nCleanup stopped: %w", createErr, err)
		}
	}
	if _, err := w.tryCleanupDestroy(up.landscape); err != nil {
		t.Fatalf("the previous release's create failed: %v\nIts destroy failed too, so a leftover may remain: %v", createErr, err)
	}
	if status, body := landscapeAnswer(t, path, http.StatusNotFound); !k0rdent.NewAPIError(&http.Response{StatusCode: status}, body).IsServiceNotFound() {
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			t.Fatalf("not allowed to check whether %s is still there after a destroy (HTTP %d)", path, status)
		}
		if status != http.StatusOK {
			t.Fatalf("could not verify deletion of %s (HTTP %d)", path, status)
		}
		t.Fatalf("the previous release's create failed: %v\nIts leftover %s is still there after a destroy, answering %d: %s",
			createErr, path, status, body)
	}
	t.Log(testmatrix.PreviousReleaseCreateFailed + strings.Join(strings.Fields(createErr.Error()), " "))
	return nil
}

// settleLeftover waits for a walkthrough's cluster and hosts that are still being
// created. After an error nothing may be destroyed.
func (up upgradeRun) settleLeftover(t *testing.T, dir string) error {
	t.Helper()
	if up.landscape != landscapeHardware {
		return nil
	}
	path := up.clusterPath()
	leftovers := []hardwareCleanupTarget{{path: path}}
	if strings.HasPrefix(dir, "full") {
		hosts := strings.Replace(path, "/compute/clusters/", "/compute/instance-groups/", 1) + "-hosts"
		leftovers = append(leftovers, hardwareCleanupTarget{path: hosts})
	}
	return waitForHardwareCleanup(t, leftovers...)
}

// waitForHardwareCleanup checks all the test's server holders each round.
// A cluster can start updating while the host group is still settling.
func waitForHardwareCleanup(t *testing.T, leftovers ...hardwareCleanupTarget) error {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), cleanupCreateDeadline(pipelineDeadline(t)))
	defer cancel()
	recorder := &pipelineRecorder{endpoint: os.Getenv(provider.EnvVar("ENDPOINT"))}
	for i := range leftovers {
		leftovers[i].run = landscapeCluster(t, leftovers[i].path, recorder)
	}
	for {
		var pending error
		for i := range leftovers {
			done, err := leftovers[i].check(ctx)
			pending = errors.Join(pending, err)
			if done && err != nil {
				return pending
			}
		}
		if pending == nil || waitCleanupPoll(ctx, landscapePause) != nil {
			return pending
		}
	}
}

type hardwareCleanupTarget struct {
	path, uid string
	run       *pipelineRun
	busy      bool
	refused   int
}

// check returns an error while destroy is unsafe. A final error ends the wait.
func (c *hardwareCleanupTarget) check(ctx context.Context) (final bool, problem error) {
	row, err := c.run.readUntilDeadline(ctx)
	if err != nil {
		c.refused++
		if c.busy {
			err = errors.Join(c.refusal(), err)
		} else {
			err = fmt.Errorf("could not read whether %s is still being created: %w", c.path, err)
		}
		return c.refused >= refusedReadLimit || ctx.Err() != nil, err
	}
	c.refused, c.busy = 0, false
	if row == nil {
		return true, nil
	}
	c.uid = cmp.Or(c.uid, row.UID)
	if row.UID != c.uid {
		return true, fmt.Errorf("the UID changed from %s to %s at %s", c.uid, row.UID, c.path)
	}
	c.busy = cleanupBlockedUID(row, c.uid)
	if c.busy {
		return false, c.refusal()
	}
	return true, nil
}

func (c *hardwareCleanupTarget) refusal() error {
	return fmt.Errorf("%s: %w", describeCluster(c.path, c.uid), errLeftCreating)
}

// clusterPath is where the platform serves the cluster of cluster/, known
// before any state names it.
func (up upgradeRun) clusterPath() string {
	values := up.vars(changedWalkthrough).Values
	return fmt.Sprintf("/v1/regions/%v/projects/%v/compute/clusters/%v-walkthrough", values["region"], values["project"], values["prefix"])
}

func TestUpgradeWalkthroughStopsAfterFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI stub uses /bin/sh")
	}
	const child = "UPGRADE_WALKTHROUGH_TEST_LANDSCAPE"
	if landscape := os.Getenv(child); landscape != "" {
		root := t.TempDir()
		stub := filepath.Join(root, "terraform")
		const script = `#!/bin/sh
set -eu
dir=${PWD##*/}
test -f main.tf
printf '%s %s\n' "$dir" "$1" >> "$UPGRADE_WALKTHROUGH_CALLS"
object="$UPGRADE_WALKTHROUGH_OBJECTS/up-$dir"
if [ "$1" = apply ]; then
  : > "$object"
fi
if [ "$dir" = first ] && [ "$1" = "$UPGRADE_WALKTHROUGH_FAIL" ]; then
  echo "fixture $dir $1 failed" >&2
  exit 23
fi
case "$1" in
  init|apply|plan) ;;
  show) printf '%s\n' '{"format_version":"1.0","prior_state":{"format_version":"1.0","values":{"root_module":{}}}}' ;;
  destroy) rm -f "$object" ;;
  *) exit 99 ;;
esac
`
		if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
		t.Setenv("UPGRADE_INIT_TIMEOUT", "")
		up := upgradeRun{
			previous: "0.1.0", landscape: landscape, walkthrough: root,
			dirs: []string{"first", "second"}, vars: func(string) tfvars {
				return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
			},
		}
		for _, dir := range up.dirs {
			path := filepath.Join(up.walkthrough, dir)
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(path, "main.tf"), `version = "0.1.0"`)
		}
		up.runWalkthroughs(t, func(*tfjson.State) {})
		return
	}

	t.Parallel()
	for _, tc := range []struct {
		landscape, fail string
		wantSecond      bool
	}{
		{landscapeHardware, "destroy", false},
		{landscapeKind, "destroy", false},
		{landscapeKind, "apply", false},
		{landscapeKind, "none", true},
		{landscapeFake, "destroy", true},
	} {
		t.Run(tc.landscape+"/"+tc.fail, func(t *testing.T) {
			t.Parallel()
			calls := filepath.Join(t.TempDir(), "calls")
			objects := t.TempDir()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeWalkthroughStopsAfterFailure$", "-test.v")
			cmd.Env = append(quietEnviron(), "TF_ACC=", child+"="+tc.landscape, "UPGRADE_WALKTHROUGH_FAIL="+tc.fail,
				"UPGRADE_WALKTHROUGH_CALLS="+calls, "UPGRADE_WALKTHROUGH_OBJECTS="+objects)
			if tc.landscape == landscapeHardware {
				cmd.Env = append(cmd.Env, provider.EnvVar("ENDPOINT")+"="+activeWalkthroughCluster(t))
			}
			out, err := cmd.CombinedOutput()
			if tc.fail == "none" {
				if err != nil {
					t.Fatalf("walkthroughs with successful cleanup failed: %v\n%s", err, out)
				}
			} else {
				var exited *exec.ExitError
				if !errors.As(err, &exited) || exited.ExitCode() != 1 {
					t.Fatalf("walkthrough test exit = %v, want exit 1\n%s", err, out)
				}
				want := "exit status 23: fixture first " + tc.fail + " failed"
				if !strings.Contains(string(out), want) {
					t.Errorf("missing CLI failure %q\n%s", want, out)
				}
			}
			trace, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			for _, call := range []string{"first apply\n", "first destroy\n"} {
				if !strings.Contains(string(trace), call) {
					t.Errorf("missing CLI call %q in %q", call, trace)
				}
			}
			if tc.wantSecond {
				if !strings.Contains(string(trace), "second apply\n") || !strings.Contains(string(trace), "second destroy\n") {
					t.Errorf("the second walkthrough did not apply and destroy on %s\n%s", tc.landscape, trace)
				}
			} else if strings.Contains(string(trace), "second ") {
				t.Errorf("the second walkthrough started on %s after the first failed\n%s", tc.landscape, trace)
			}
			entries, err := os.ReadDir(objects)
			if err != nil {
				t.Fatal(err)
			}
			var remaining, wantRemaining []string
			for _, entry := range entries {
				remaining = append(remaining, entry.Name())
			}
			if tc.fail == "destroy" {
				wantRemaining = []string{"up-first"}
			}
			if !slices.Equal(remaining, wantRemaining) {
				t.Errorf("remaining fixture objects = %v, want %v", remaining, wantRemaining)
			}
		})
	}
}

// activeWalkthroughCluster serves a walkthrough's cluster that's done creating. On
// hardware the cleanup destroys nothing until it has read that.
func activeWalkthroughCluster(t *testing.T) string {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/regions/global/auth/token":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)); err != nil {
				t.Error(err)
			}
		case "GET /v1/regions/east/projects/demo/compute/clusters/up-walkthrough":
			answerCluster(t, w, "held", "active")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(api.Close)
	return api.URL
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

func upgradeArchive(version string) string {
	return fmt.Sprintf("terraform-provider-%s_%s_%s_%s.zip", provider.ProviderTypeName, version, runtime.GOOS, runtime.GOARCH)
}

func upgradeCachePath(version string) string {
	dir := os.Getenv("UPGRADE_CACHE_DIR")
	if dir == "" {
		root, err := os.UserCacheDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(root, "k0rdent", "upgrades")
	}
	return filepath.Join(dir, upgradeArchive(version))
}

// Check the bytes that will be copied, even on a warm cache.
func lockedArchive(path, version string) []byte {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	_, hashes, err := readUpgradeLock(filepath.Join("testdata", "upgrade-locks", "v"+version+".lock.hcl"), "registry.terraform.io")
	if err != nil || !slices.Contains(hashes, fmt.Sprintf("zh:%x", sha256.Sum256(raw))) {
		return nil
	}
	return raw
}

func saveUpgradeArchive(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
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
	cache := upgradeCachePath(previous)
	archive := filepath.Join(mirror, host, previousSource, upgradeArchive(previous))
	cached := lockedArchive(cache, previous)
	if cached != nil {
		if err := saveUpgradeArchive(archive, cached); err != nil {
			t.Fatal(err)
		}
	} else {
		retry(t, "mirroring "+previous, func() error {
			_, err := tryCLI(dir, "providers", "mirror", "-platform="+runtime.GOOS+"_"+runtime.GOARCH, mirror)
			return err
		})
	}
	rc := filepath.Join(dir, "mirror.tfrc")
	writeFile(t, rc, fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", mirror))
	env := environWithout("TF_CLI_CONFIG_FILE", "TF_CLI_ARGS", "TF_CLI_ARGS_init", "TF_DATA_DIR",
		"TF_PLUGIN_CACHE_DIR", "TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE")
	env = append(env, "TF_CLI_CONFIG_FILE="+rc)
	verification := walkthroughDir{t: t, name: "verify " + previous, dir: dir, env: env}
	if _, err := verification.try("init", "-input=false", "-lockfile=readonly"); err != nil {
		t.Fatalf("verify the v%s upgrade archive against %s: %v", previous, lockPath, err)
	}
	t.Logf("verified the v%s upgrade archive against %s", previous, lockPath)
	if cache != "" && cached == nil {
		if raw := lockedArchive(archive, previous); raw != nil {
			if err := saveUpgradeArchive(cache, raw); err != nil {
				t.Logf("cache upgrade archive: %v", err)
			}
		}
	}
	bin := filepath.Join(mirror, host, previousSource, candidateVersion, runtime.GOOS+"_"+runtime.GOARCH,
		"terraform-provider-"+provider.ProviderTypeName+"_v"+candidateVersion)
	buildProvider(t, candidateVersion, bin)
	return rc
}

func TestMirrorVerificationRetriesReadOnlyInit(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	shim := filepath.Join(dir, "terraform")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %[1]q
if test "$1" = version; then
  echo 'Terraform v1.5.0'
  exit 0
fi
if test "$1" = providers; then
  for mirror do :; done
  mkdir -p "$mirror/registry.terraform.io/k0rdent/k0rdent/0.0.0-upgrade-candidate/$(go env GOOS)_$(go env GOARCH)"
  exit 0
fi
count=$(grep -c '^init ' %[1]q)
if test "$count" -eq 1; then
  echo transient-verification-failure >&2
  exit 1
fi
exit 0
`, calls)
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", shim)
	t.Setenv("UPGRADE_INIT_TIMEOUT", "1")
	t.Setenv("INIT_CALLS", calls)
	t.Setenv("UPGRADE_CACHE_DIR", t.TempDir())

	mirrorRelease(t, "0.1.0")
	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("CLI calls:\n%s", raw)
	if got := strings.Count(string(raw), "init -input=false -lockfile=readonly -no-color"); got != 2 {
		t.Fatalf("read-only verification init calls = %d, want 2:\n%s", got, raw)
	}
}

func upgradeLockForCLI(path, host string) (string, error) {
	lock, _, err := readUpgradeLock(path, host)
	return lock, err
}

func readUpgradeLock(path, host string) (string, []string, error) {
	lock, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	var config struct {
		Provider struct {
			Source string   `hcl:"source,label"`
			Hashes []string `hcl:"hashes"`
			Rest   hcl.Body `hcl:",remain"`
		} `hcl:"provider,block"`
	}
	if err := hclsimple.Decode(path, lock, nil, &config); err != nil {
		return "", nil, err
	}
	source := "registry.terraform.io/" + previousSource
	if config.Provider.Source != source || len(config.Provider.Hashes) == 0 {
		return "", nil, fmt.Errorf("%s must lock %s with archive hashes", path, source)
	}
	for _, hash := range config.Provider.Hashes {
		digest, archive := strings.CutPrefix(hash, "zh:")
		if _, err := hex.DecodeString(digest); !archive || len(digest) != sha256.Size*2 || err != nil {
			return "", nil, fmt.Errorf("%s: expected a zh: SHA-256 archive hash, got %q", path, hash)
		}
	}
	return strings.Replace(string(lock), strconv.Quote(source), strconv.Quote(host+"/"+previousSource), 1), config.Provider.Hashes, nil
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

func logUpgradeAPI(t *testing.T, landscape, api, source string) {
	t.Helper()
	t.Logf("upgrading against API %s, %s, on %s", api, source, landscape)
}

// previousRelease returns PREVIOUS when set, otherwise the newest dated
// release available in the cache or on both registries. Only the newest
// release may be missing because its heading is dated before publication.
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
	if lockedArchive(upgradeCachePath(version), version) != nil {
		return true
	}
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

func TestRealUpgradeRefusesDirtyKindStackBeforeBuilding(t *testing.T) {
	const child = "K0RDENT_TEST_UPGRADE_DIRTY_STACK"
	if os.Getenv(child) == "1" {
		upgradeStackCheck = func(_ context.Context, _ io.Writer, _ string) (string, error) {
			return "", errors.New("fixture: dirty stack")
		}
		realEnv = map[string]string{
			provider.EnvVar("ENDPOINT"):      "http://localhost:14000",
			provider.EnvVar("CLIENT_ID"):     "upgrade-client",
			provider.EnvVar("CLIENT_SECRET"): "upgrade-secret",
			provider.EnvVar("REGION"):        "region-one",
			provider.EnvVar("PROJECT"):       "project-one",
			provider.EnvVar("POLL_INTERVAL"): "1ms",
		}
		t.Setenv("REAL_API_ORG_CLIENT_ID", "org-client")
		t.Setenv("REAL_API_ORG_CLIENT_SECRET", "org-secret")
		t.Setenv("TF_ACC", "1")
		t.Setenv("UPGRADE_TEST", "1")
		t.Setenv("UPGRADE_REAL", "1")
		t.Setenv("PREVIOUS", "0.1")
		setUpUpgrade(t)
		return
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "calls")
	for _, name := range []string{"go", "terraform", "tofu"} {
		shim := "#!/bin/sh\nprintf '%s\\n' \"${0##*/}\" >> \"$UPGRADE_PREFLIGHT_CALLS\"\nexit 99\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(shim), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRealUpgradeRefusesDirtyKindStackBeforeBuilding$", "-test.v")
	cmd.Env = append(quietEnviron(), child+"=1", "TF_ACC=", "ACC_REAL_CONFIRM=", "PREVIOUS=", "UPGRADE_PREFLIGHT_CALLS="+calls,
		"TF_ACC_TERRAFORM_PATH="+filepath.Join(bin, "terraform"), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("dirty stack setup exited without the expected refusal: %v\n%s", err, out)
	}
	for _, want := range []string{"the kind stack isn't ready to upgrade from", "fixture: dirty stack"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("dirty stack refusal doesn't contain %q:\n%s", want, out)
		}
	}
	if raw, readErr := os.ReadFile(calls); !os.IsNotExist(readErr) {
		t.Errorf("provider mirror, build or Terraform started before the stack refusal: %s, read error %v", raw, readErr)
	}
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

func TestUpgradeSkipsOnlyFileStoreWithZeroShareTypes(t *testing.T) {
	t.Setenv(provider.EnvVar("REGION"), "east")
	t.Setenv(provider.EnvVar("ENDPOINT"), "http://upgrade.invalid")
	original := harnessHTTP
	t.Cleanup(func() { harnessHTTP = original })
	for _, tc := range []struct {
		name, catalog string
		skip          bool
	}{
		{"empty", `{"totalCount":0,"shareTypes":[]}`, true},
		{"omitted empty list", `{"totalCount":0}`, true},
		{"available", `{"totalCount":1,"shareTypes":[{"id":"fast"}]}`, false},
		{"missing count", `{"shareTypes":[]}`, false},
		{"incomplete", `{"totalCount":1,"shareTypes":[]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harnessHTTP = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/regions/global/auth/token":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"access_token":"test"}`))}, nil
				case "GET /v1/regions/east/storage/share-types":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.catalog))}, nil
				default:
					return nil, fmt.Errorf("unexpected upgrade request: %s", r.URL)
				}
			})}
			const dir = "full-everything"
			up := upgradeRun{landscape: landscapeHardware, dirs: []string{dir}}
			up.omitted = up.coverageExceptions(t)
			f := up.landscapeTfvars(readerTfvars(dir, "test", "key", lookPicks{}), dir)
			if skipped := up.omitted[fileStoreType] == realapi.UpgradeStorageSkip; skipped != tc.skip {
				t.Errorf("coverage exceptions: %v, want file store skipped = %t", up.omitted, tc.skip)
			}
			want := map[string]bool{"webhook": false, "own_project": false}
			if tc.skip {
				want["file_store"] = false
			}
			if !f.Everything || !maps.Equal(f.Build, want) {
				t.Errorf("full-everything switches = %v, want only %v off", f.Build, want)
			}
		})
	}
}

func TestUpgradeReusesOnlyLockedArchives(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("UPGRADE_CACHE_DIR", filepath.Join(dir, "cache"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TF_ACC_TERRAFORM_PATH", filepath.Join(dir, "terraform"))
	if err := os.MkdirAll("testdata/upgrade-locks", 0o700); err != nil {
		t.Fatal(err)
	}
	//lintignore:AT004 // This string is a dependency lock file, not a Terraform configuration.
	writeFile(t, "testdata/upgrade-locks/v0.1.0.lock.hcl", fmt.Sprintf(`provider "registry.terraform.io/k0rdent/k0rdent" {
 hashes = ["zh:%x"]
}`, sha256.Sum256([]byte("archive"))))
	zip := "terraform-provider-k0rdent_0.1.0_" + runtime.GOOS + "_" + runtime.GOARCH + ".zip"
	calls := filepath.Join(dir, "calls")
	for name, body := range map[string]string{
		"go": "exit 0",
		"terraform": fmt.Sprintf(`
echo "$1" >> %q
host=registry.terraform.io
if grep -q registry.opentofu.org .terraform.lock.hcl; then host=registry.opentofu.org; fi
case "$1" in
 version) echo 'Terraform v1.15.5' ;;
 providers)
   for mirror do :; done
   dest="$mirror/$host/k0rdent/k0rdent"
   mkdir -p "$dest"
   printf archive > "$dest/%s" ;;
 init) test "$(cat mirror/$host/k0rdent/k0rdent/%s)" = archive ;;
esac`, calls, zip, zip),
	} {
		if err := os.WriteFile(name, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []int{1, 1, 2} {
		if i == 2 {
			writeFile(t, filepath.Join(dir, "cache", zip), "corrupt")
		}
		mirrorRelease(t, "0.1.0")
		raw, err := os.ReadFile(calls)
		if err != nil || strings.Count(string(raw), "providers\n") != want || strings.Count(string(raw), "init\n") != i+1 {
			t.Fatalf("run %d: want %d downloads, got %s (%v)", i+1, want, raw, err)
		}
	}
}
