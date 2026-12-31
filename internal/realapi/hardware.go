package realapi

import (
	"bytes"
	"cmp"
	"context"

	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

var hwBuildOn = []string{"cluster", "network", "security_group", "vpc_security_groups", "instance_group", "file_store", "vpc_peering"}

var hwKindCovers = []string{"webhook", "own_project"}

var hwSwitchResources = map[string][]string{
	"cluster": {"kubernetes_cluster"}, "network": {"network", "subnet"}, "security_group": {"security_group"},
	"vpc_security_groups": {"vpc_security_groups"}, "instance_group": {"instance_group"},
	"file_store": {"file_store"}, "vpc_peering": {"vpc_peering"},
}

type hwRun struct {
	o                                          *output
	id, dir, results                           string
	lock                                       *os.File
	endpoint, host, clientID, secret           string
	region, project, clusterType               string
	clusterVersion                             string
	upgradeSelected                            bool
	preflightRetry                             retryWindow
	label, api, apiSource, want, fake, code    string
	off, onSwitches                            []string
	noShareTypes, claim                        bool
	pools                                      []k0rdent.ClusterTypeNodePool
	land                                       *lateReads
	made                                       []madeObject
	reads                                      *k0rdent.ClientWithResponses
	start                                      time.Time
	recordSays                                 string
	poolUpdateFailure                          string
	layout                                     PoolWalkthroughLayout
	budget                                     int64 // the most servers the run may hold
	hostPool                                   string
	baselineFallback, groupGrows, noWorkerPool bool
	r                                          *tfRun
	checkFileStoreFailure                      bool
}

const (
	realAPIDir       = ".real-api"
	comparedMarker   = "operations compared"
	stepFakeDrift    = "fake drift"
	stepWalkthroughs = "walkthroughs"
	filterActive     = "state=active"
)

func (hw *hwRun) on(s string) bool { return slices.Contains(hw.onSwitches, s) }

func (hw *hwRun) switches(f *walkthrough.Tfvars, sd side) {
	f.OnlyBuild, f.Build = true, map[string]bool{}
	for _, s := range hw.onSwitches {
		f.Build[s] = true
	}
	if pool := os.Getenv("REAL_API_ADDRESS_POOL"); sd == hwReal && pool != "" {
		f.Settings["address_pool"] = pool
	}
	if hw.claim {
		// Terraform would take TF_VAR_worker_counts from the caller otherwise.
		f.Settings["worker_counts"] = map[string]int{}
	}
	if !readsOrganization() {
		f.Settings["quota_checks"] = false
	}
	f.Settings["test_purpose"] = "Terraform provider automated test"
}

// readsOrganization is whether the credential may read more of the organization
// than its name. Reserved servers come with a role on one project.
func readsOrganization() bool {
	return os.Getenv(poolcapacity.SourceSetting) != poolcapacity.OrgMachines
}

func (hw *hwRun) grow(r *tfRun, dir string) error {
	s, err := showState(r, dir)
	if err != nil {
		return err
	}
	for _, res := range s.Values.RootModule.Resources {
		pools, ok := res.Values["node_pool"].(map[string]any)
		if !ok || res.Mode != "managed" || res.Type != resourceName("instance_group") || len(pools) == 0 {
			continue
		}
		pool := slices.Sorted(maps.Keys(pools))[0]
		if len(pool) > k0rdent.InstanceGroupScaleRequestNodePoolsItemNodePoolMaxLength || !poolNameShape.MatchString(pool) {
			return fail("instance group pool %q has an invalid name: use up to %d lowercase letters, digits and hyphens, starting with a letter and ending with a letter or digit",
				pool, k0rdent.InstanceGroupScaleRequestNodePoolsItemNodePoolMaxLength)
		}
		p, ok := pools[pool].(map[string]any)
		if !ok {
			continue
		}
		size, ok := p["size"].(float64)
		if !ok {
			return fail("instance group pool %s has no size in state", pool)
		}
		appendLine(filepath.Join(dir, "terraform.tfvars"), fmt.Sprintf("worker_counts = { %q = %d }", pool, int(size)+1))
		return nil
	}
	return errors.New("no instance group with a pool in state")
}

// EmptyShareTypeCatalog checks the first offset page. The API can omit the
// collection, so require an explicit zero total and no contradictory rows.
func EmptyShareTypeCatalog(page k0rdent.ShareTypePage) bool {
	return page.TotalCount != nil && *page.TotalCount == 0 &&
		(page.ShareTypes == nil || len(*page.ShareTypes) == 0) &&
		(page.Offset == nil || *page.Offset == 0) && (page.NextPageToken == nil || *page.NextPageToken == "")
}

const UpgradeStorageSkip = "full-everything skipped file_store because the region reports zero share types"

func LandscapeAPIVersion(ctx context.Context) (version, source string, err error) {
	stated, kube := os.Getenv("REAL_API_VERSION"), os.Getenv("REAL_API_KUBE_CONTEXT")
	if kube != "" {
		read, err := stackAPIVersion(ctx, kube)
		if err != nil {
			return "", "", err
		}
		if stated != "" && stated != read {
			return "", "", fail("REAL_API_VERSION says %s, and the API images in kube context %s carry %s", stated, kube, read)
		}
		return read, "read from the API's images", nil
	}
	if stated != "" {
		return stated, "stated by the runner", nil
	}
	return "", "", errors.New("no API version. Set REAL_API_VERSION to the landscape's API version, such as v1.3.0-rc.5, or REAL_API_KUBE_CONTEXT to a kube context that reads the API's deployments. The record says which")
}

var (
	labelShape    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	poolNameShape = regexp.MustCompile(k0rdent.InstanceGroupScaleRequestNodePoolsItemNodePoolPattern)
	crashingTF    = regexp.MustCompile(`^Terraform v1\.16\.[0-4]$`)
	createdLine   = regexp.MustCompile(`(?m)^([a-z0-9]+_[a-z_]*)\.[^:]*: Creation complete`)
	loopbackHosts = regexp.MustCompile(`^(localhost(:.*)?|127\..*|\[::1\].*)$`)
	resultLine    = regexp.MustCompile(`^(PASS|FAIL|STOP|SKIP) `)
)

func newHardwareRun(ctx context.Context, o *output, repo string, bin execpath.TerraformCLI) (*hwRun, error) {
	hw := &hwRun{o: o, endpoint: getenv("ENDPOINT")}
	if err := hw.readTarget(); err != nil {
		return nil, err
	}
	if err := hw.readSwitches(); err != nil {
		return nil, err
	}
	// hashicorp/terraform#39287: 1.16.0 to 1.16.4 can empty the state on one interrupt.
	if v := cliVersion(bin); crashingTF.MatchString(v) {
		return nil, fail("%s can lose the whole state when a run is interrupted, and this run's cleanup interrupts it. Use Terraform 1.16.5 or later, or OpenTofu, with TF_BIN=<path>", v)
	}
	if hw.label = cmp.Or(os.Getenv("REAL_API_LANDSCAPE"), "hardware"); !labelShape.MatchString(hw.label) {
		return nil, fail("REAL_API_LANDSCAPE is %q. It goes in a public record, so it's a short label such as lab-a, never a host name: lower-case letters, digits and hyphens", hw.label)
	}
	var err error
	if hw.api, hw.apiSource, err = LandscapeAPIVersion(ctx); err != nil {
		return nil, err
	}
	if hw.want, err = WantAPIVersion(repo); err != nil {
		return nil, err
	}
	if hw.fake, err = TreeHash("fake", repo); err != nil {
		return nil, err
	}
	hw.code, err = TreeHash("code", repo)
	return hw, err
}

func (hw *hwRun) readTarget() error {
	if hw.endpoint == "" {
		return fail("%s is not set. It is the landscape's gateway, such as https://api.example.com", envVar("ENDPOINT"))
	}
	hw.host = host(hw.endpoint)
	if loopbackHosts.MatchString(hw.host) && os.Getenv("REAL_API_HARDWARE_TEST_LOOPBACK") != "1" {
		return fail("%s is %s, on this machine. Hardware mode runs against a landscape with hardware. For a kind stack, run make real-api-check", envVar("ENDPOINT"), hw.endpoint)
	}
	if !encrypted(hw.endpoint) {
		return fail("%s is %s. Use https: the credential goes in the body of the token request", envVar("ENDPOINT"), hw.endpoint)
	}
	switch confirm := os.Getenv("REAL_API_CONFIRM"); {
	case confirm == "":
		return fail("make real-api-check-hardware creates real clusters and hosts on %s, for hours.\n\n   Confirm the landscape by naming its host:\n\n       REAL_API_CONFIRM=%s make real-api-check-hardware", hw.host, hw.host)
	case confirm != hw.host:
		return fail("REAL_API_CONFIRM is %q, and %s's host is %q. They have to match", confirm, envVar("ENDPOINT"), hw.host)
	}
	for _, s := range []string{"REGION", "PROJECT", "CLIENT_ID", "CLIENT_SECRET"} {
		if getenv(s) == "" {
			return fail("%s is not set. TESTING.md lists what make real-api-check-hardware needs", envVar(s))
		}
	}
	hw.region, hw.project, hw.clientID, hw.secret = getenv("REGION"), getenv("PROJECT"), getenv("CLIENT_ID"), getenv("CLIENT_SECRET")
	if hw.clusterType = os.Getenv("REAL_API_CLUSTER_TYPE"); hw.clusterType == "" {
		return fail("REAL_API_CLUSTER_TYPE is not set. It is a cluster type id in %s with hardware free for the walkthrough", hw.region)
	}
	return nil
}

func (hw *hwRun) readSwitches() error {
	hw.off = strings.Fields(os.Getenv("REAL_API_BUILD_OFF"))
	for _, s := range hw.off {
		if !slices.Contains(hwBuildOn, s) {
			return fail("REAL_API_BUILD_OFF names %s. The switches this run turns on are: %s", s, strings.Join(hwBuildOn, " "))
		}
	}
	for _, s := range hwBuildOn {
		if !slices.Contains(hw.off, s) {
			hw.onSwitches = append(hw.onSwitches, s)
		}
	}
	switch claim := os.Getenv(StorageClaimVariable); {
	case claim != "" && claim != "0" && claim != "1":
		return fail("%s is %q, want 0 or 1", StorageClaimVariable, claim)
	case claim == "1" && (len(hw.off) > 0 || os.Getenv("REAL_API_KEEP") == "1"):
		return fail("%s=1 runs every check, so REAL_API_BUILD_OFF has to be empty and REAL_API_KEEP can't be 1", StorageClaimVariable)
	default:
		hw.claim = claim == "1"
	}
	if !hw.on("cluster") && hw.on("vpc_peering") {
		return errors.New("REAL_API_BUILD_OFF names cluster but not vpc_peering, and a peering needs the cluster's VPC. Turn vpc_peering off too")
	}
	return nil
}

func hardware(ctx context.Context, o *output, repo string) (err error) {
	if err = need("go"); err != nil {
		return err
	}
	bin, err := terraformBin()
	if err != nil {
		return err
	}
	hw, err := newHardwareRun(ctx, o, repo, bin)
	if err != nil {
		return err
	}
	defer hw.unlock()
	pace, err := hw.setup(repo, bin)
	if err != nil {
		return err
	}
	return hw.execute(ctx, repo, bin, pace)
}

func (hw *hwRun) unlock() {
	if hw.lock != nil {
		_ = hw.lock.Close()
		hw.lock = nil
	}
}

var errHardwareLocked = errors.New("hardware lock held")

func openHardwareLock(path, host string) (*os.File, error) {
	// The file stays so each run locks the same inode. Closing it, including
	// when the process is killed, releases the lock.
	f, err := openHardwareLockFile(path)
	if err != nil {
		if errors.Is(err, errHardwareLocked) {
			return nil, fail("another hardware run against %s holds %s", host, path)
		}
		if info, statErr := os.Lstat(path); statErr == nil && info.IsDir() {
			return nil, fail("an older hardware runner uses the lock directory %s. After that runner stops, remove the pid file and lock directory, then rerun the hardware check", path)
		}
		return nil, fmt.Errorf("lock hardware run: %w", err)
	}
	return f, nil
}

func (hw *hwRun) setup(repo string, bin execpath.TerraformCLI) (time.Duration, error) {
	if err := checkHardwareCommandLimit(); err != nil {
		return 0, err
	}
	hw.start = time.Now()
	hw.id = fmt.Sprintf("rapi-hw-%d", time.Now().Unix())
	if err := privateDir(filepath.Join(repo, realAPIDir)); err != nil {
		return 0, err
	}
	hw.dir = filepath.Join(repo, realAPIDir, "hardware", hw.id)
	if err := os.MkdirAll(hw.dir, 0o700); err != nil {
		return 0, fail("could not make %s: %v", hw.dir, err)
	}
	lock := filepath.Join(repo, realAPIDir, "hardware", hw.host+".lock")
	file, lockErr := openHardwareLock(lock, hw.host)
	if lockErr != nil {
		return 0, lockErr
	}
	hw.lock = file
	hw.results = filepath.Join(hw.dir, "results.txt")
	hw.recordSays = "no record written: the run didn't finish"
	if err := os.WriteFile(hw.results, fmt.Appendf(nil, "k0rdent AI Terraform provider: real-API check on hardware\nrun:          %s\ndate:         %s\nlandscape:    %s (%s)\napi version:  %s, %s. The provider tracks %s\nwhere:        region %s, project %s, cluster type %s\nswitches on:  %s\nprovider:     %s\n\n",
		hw.id, now(), hw.label, hw.host, hw.api, hw.apiSource, hw.want, hw.region, hw.project, hw.clusterType, strings.Join(hw.onSwitches, " "), providerInputs()), 0o600); err != nil {
		return 0, err
	}

	hw.o.say("%s", hw.o.bold("k0rdent AI Terraform provider: real-API check on hardware"))
	hw.o.warn("this creates real clusters and hosts on %s and destroys them again. It takes hours.", hw.host)
	hw.o.note("run %s, results in %s", hw.id, hw.results)
	if hw.api != hw.want {
		hw.o.warn("the landscape runs API %s, and %s says %s. The record says both.", hw.api, apiVersionFile, hw.want)
	}
	heartbeat, err := seconds("REAL_API_HEARTBEAT", 300)
	if err != nil {
		return 0, err
	}
	pace, err := seconds("REAL_API_MINT_PACE", 7)
	if err != nil {
		return 0, err
	}
	wait, err := seconds(readWaitVariable, int(readWait/time.Second))
	if err != nil {
		return 0, err
	}
	hw.r = &tfRun{o: hw.o, bin: bin, results: hw.results, heartbeat: heartbeat, ownGroup: true, hardware: true,
		lost: map[string]bool{}, readRetry: retryWindow{limit: wait}, hardwareLock: hw.lock}
	hw.r.creates = &createGuard{api: hw.reader, region: hw.region, project: hw.project, unread: wait, pause: createPause, say: hw.o.warn,
		ours: func(id string) bool { return strings.HasPrefix(id, hw.id) }}
	return pace, nil
}

func (hw *hwRun) execute(ctx context.Context, repo string, bin execpath.TerraformCLI, pace time.Duration) (err error) {
	o := hw.o
	var servers []*server
	defer func() { hw.finish(ctx, servers, &err) }()

	if err = hw.preflight(ctx); err != nil {
		return err
	}
	o.step("Build")
	t, err := buildTools(ctx, o, repo, hw.dir)
	if err != nil {
		return err
	}
	hw.r.result("PASS", "build", "")
	if err = hw.saveInputs(repo); err != nil {
		return err
	}
	side := hw.runners(t)
	upgrade := os.Getenv(HardwareVersionUpgrade) == "1"
	var fakeErr error
	if !upgrade {
		fakeErr = hw.fakeHalf(ctx, repo, t, side, &servers)
		if errors.Is(fakeErr, errStopped) {
			return fakeErr
		}
	}
	realErr := hw.realHalf(ctx, repo, t, side, &servers, pace)
	// The fake exercises the upgrade only if the landscape could select a pair.
	if upgrade && !errors.Is(realErr, errStopped) && ctx.Err() == nil {
		fakeErr = hw.fakeHalf(ctx, repo, t, side, &servers)
	}
	hw.checkFileStoreFailure = fakeErr == nil && (realErr == nil || onlyWalkthroughStoreExits(realErr))
	if err := errors.Join(fakeErr, realErr); err != nil {
		hw.r.result("SKIP", stepFakeDrift, "a walkthrough didn't finish. Results stay in "+hw.dir)
		return err
	}
	return hw.compareAndRecord(ctx, repo, t.drift, bin)
}

func (hw *hwRun) realHalf(ctx context.Context, repo string, t tools, side runnerFor, servers *[]*server, pace time.Duration) error {
	hw.o.step("The landscape: look/ and full-everything on " + hw.host)
	land, err := startRecorder(ctx, t.drift, filepath.Join(hw.dir, "real.ndjson.log"), hw.endpoint, filepath.Join(hw.dir, "real.ndjson"))
	if err != nil {
		return err
	}
	*servers = append(*servers, land)
	realRunner := side("real", land.url, hw.clientID, hw.secret, pace)
	realRunner.sweepEndpoint = land.upstream
	if hw.land, err = hw.lateReads(hw.pools); err != nil {
		return err
	}
	return walkthroughs(ctx, realRunner, repo, hwReal, hw)
}

type runnerFor func(name, endpoint, id, secret string, pace time.Duration) *tfRun

// runners gives each side of the run its Terraform environment.
func (hw *hwRun) runners(t tools) runnerFor {
	unset := append([]string{envVar("REGION"), envVar("PROJECT"), envVar("API_KEY")}, callerTerraform(hw.keptVariables()...)...)
	if hw.claim {
		unset = append(unset, kubeVariables()...)
	}
	limit, poll := operationLimit(), pollInterval()
	runnerEnv := func(endpoint, id, secret string) []string {
		set := map[string]string{"TF_CLI_CONFIG_FILE": t.rc, "TF_IN_AUTOMATION": "1", envVar("OPERATION_TIMEOUT"): limit, envVar("POLL_INTERVAL"): poll,
			envVar("ENDPOINT"): endpoint, envVar("CLIENT_ID"): id, envVar("CLIENT_SECRET"): secret}
		if !readsOrganization() {
			// Both sides leave the reads out, so both recordings hold the same
			// calls. Only look/ declares the variable.
			set["TF_VAR_read_organization"] = "false"
		}
		return env(set, unset...)
	}
	hw.r.env = runnerEnv(hw.endpoint, hw.clientID, hw.secret)

	return func(name, endpoint, id, secret string, pace time.Duration) *tfRun {
		r := *hw.r
		r.dir, r.pace = filepath.Join(hw.dir, name), pace
		if name == "fake" {
			r.creates = nil // the fake has no server to lose
		}
		r.env = runnerEnv(endpoint, id, secret)
		return &r
	}
}

// fakeHalf records the run's walkthroughs against this tree's fake.
func (hw *hwRun) fakeHalf(ctx context.Context, repo string, t tools, side runnerFor, servers *[]*server) error {
	hw.o.step("The fake: look/ and full-everything")
	fake, err := startFake(ctx, t.fake, filepath.Join(hw.dir, "fake.log"), fakeServerConfig{
		secrets: filepath.Join(hw.dir, "fake-secrets.env"), emptyShareTypes: hw.noShareTypes, workloadNodes: true,
	})
	if err != nil {
		return err
	}
	*servers = append(*servers, fake)
	secrets, err := fakeSecrets(filepath.Join(hw.dir, "fake-secrets.env"))
	if err != nil {
		return err
	}
	rec, err := startRecorder(ctx, t.drift, filepath.Join(hw.dir, "fake.ndjson.log"), fake.url, filepath.Join(hw.dir, "fake.ndjson"))
	if err != nil {
		return err
	}
	*servers = append(*servers, rec)
	return walkthroughs(ctx, side("fake", rec.url, secrets["FAKE_CLIENT_ID"], secrets["FAKE_CLIENT_SECRET"], 0), repo, hwFake, hw)
}

func (hw *hwRun) finish(ctx context.Context, servers []*server, err *error) {
	for _, s := range servers {
		s.stop()
	}
	hw.cleanup(ctx)
	leftover := hw.reportPlannedLeftovers()
	hw.summary(leftover != nil)
	if ctx.Err() == nil && hw.checkFileStoreFailure && leftover == nil && !hw.claim && os.Getenv("REAL_API_KEEP") != "1" {
		*err = errors.Join(*err, hw.reportFileStoreFailure(ctx))
	}
	if sig := stoppedBy(ctx); sig != nil {
		*err = sig
	}
	if *err == nil {
		*err = leftover
	}
	status := 0
	if *err != nil {
		status = 1
		if s, ok := (*err).(signalled); ok {
			status = int(s)
		}
	}
	if werr := os.WriteFile(filepath.Join(hw.dir, "exit"), fmt.Appendf(nil, "%d\n", status), 0o600); werr != nil {
		hw.o.warn("could not write the exit status: %v", werr)
	}
}

func (hw *hwRun) compareAndRecord(ctx context.Context, repo string, drifter builtTool, bin execpath.TerraformCLI) error {
	o := hw.o
	drift, detail := judgeRecordings(ctx, o, drifter, repo, hw.dir, filepath.Join(hw.dir, "real.ndjson"))
	hw.r.result(drift, stepFakeDrift, detail)
	if os.Getenv("REAL_API_KEEP") == "1" {
		hw.recordSays = "no record written: REAL_API_KEEP=1 skips the destroys, so the run isn't whole"
		return errors.New(hw.recordSays)
	}
	const unchangedRecord = ". " + hwRecordFile + " is unchanged"
	if !hardwareStepsPassed(o, hw.dir, hw.results) {
		reason := cmp.Or(hw.poolUpdateFailure, "a step failed")
		hw.recordSays = "no record written: " + reason + unchangedRecord
		return errors.New(hw.recordSays)
	}
	if missing := hw.missingSteps(); len(missing) > 0 {
		hw.r.result("FAIL", "steps", "the journals hold no pass for "+strings.Join(missing, ", "))
		hw.recordSays = "no record written: the journals hold no pass for " + strings.Join(missing, ", ") + unchangedRecord
		return errors.New(hw.recordSays)
	}
	if missing := hw.uncovered(); len(missing) > 0 {
		hw.r.result("FAIL", "coverage", "the full example left out "+strings.Join(missing, ", "))
		hw.recordSays = "no record written: the full example left out " + strings.Join(missing, ", ") + unchangedRecord
		return errors.New(hw.recordSays)
	}
	if missing := hw.missingChecks(); len(missing) > 0 {
		hw.recordSays = "no record written: no PASS for " + strings.Join(missing, ", ") + unchangedRecord
		return errors.New(hw.recordSays)
	}
	return hw.writeRecord(repo, bin, drift)
}

// callerTerraform names the settings in this shell that change what Terraform
// builds, plans, or loads. A run takes its input from its own files, or it
// could leave out what its record says it covered.
func callerTerraform(keep ...string) []string {
	var names []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		sets := strings.HasPrefix(name, "TF_VAR_") || strings.HasPrefix(name, "TF_CLI_ARGS") || slices.Contains([]string{"TF_WORKSPACE", "TF_REATTACH_PROVIDERS", "TF_DATA_DIR"}, name)
		sets = sets || name == envVar("DELETE_NONEMPTY_PROJECTS")
		if sets && !slices.Contains(keep, name) {
			names = append(names, name)
		}
	}
	return names
}

func providerInputs() string {
	return formatProviderInputs(pollInterval())
}

func formatProviderInputs(poll string) string {
	return "operation limit " + operationLimit() + ", poll interval " + poll
}

// storageVariables are the inputs a landscape can need for the volume claim.
var storageVariables = []string{"TF_VAR_storage_class_name", "TF_VAR_probe_image", "TF_VAR_namespace", "TF_VAR_claim_size"}

func (hw *hwRun) keptVariables() []string {
	if hw.claim {
		return storageVariables
	}
	return nil
}

func (hw *hwRun) recordBuild() map[string]string {
	build := map[string]string{}
	for _, s := range hw.onSwitches {
		build[s] = "on"
	}
	for _, s := range hwKindCovers {
		build[s] = "off, kind covers it"
	}
	for _, s := range hw.off {
		build[s] = "off for this run"
	}
	if hw.noShareTypes {
		build["file_store"] = "off, zero share types"
	}
	if hw.layout.Skip != "" {
		build["pool_metadata"] = "skipped, " + hw.layout.Skip
	} else {
		build["pool_metadata"] = "on"
		if hw.layout.GrowSkip != "" {
			build["pool_metadata_growth"] = "skipped, " + hw.layout.GrowSkip
		}
		if hw.layout.FromZero {
			build["pool_metadata_growth"] = "0 to 1, because no worker pool can hold two nodes"
		}
	}
	return build
}

func (hw *hwRun) writeRecord(repo string, bin execpath.TerraformCLI, drift string) error {
	covered := hw.covered()
	if err := mergeHardwareRecord(repo, hwRecordFile, HardwareRecord{
		Landscape: hw.label, APIVersion: hw.api, APIVersionSource: hw.apiSource, ProviderTracks: hw.want, Fake: hw.fake, Code: hw.code,
		Terraform: cliVersion(bin), Steps: orderedSteps{{stepWalkthroughs, "PASS"}, {stepFakeDrift, drift}}, Took: took(time.Since(hw.start)),
	}, HardwareRun{ID: hw.id, Ran: now(), Build: hw.recordBuild(), Covered: covered, FakeDrift: drift}); err != nil {
		return fail("could not write %s: %v", hwRecordFile, err)
	}
	hw.recordSays = "wrote " + hwRecordFile + ". Commit it."
	if drift != "PASS" {
		hw.recordSays = "wrote " + hwRecordFile + ". The walkthroughs passed and the fake drift comparison didn't, so it isn't release evidence yet. " + judgeAgain(hw.id)
	}
	hw.r.result("PASS", "record", "covers: "+strings.Join(covered, " "))
	return nil
}

// missingChecks names the checks of a run with the storage claim that have no
// PASS. A check that was skipped has none.
func (hw *hwRun) missingChecks() []string {
	if !hw.claim {
		return nil
	}
	passed := map[string]bool{}
	for line := range strings.Lines(readText(hw.results)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "PASS" {
			passed[fields[1]] = true
		}
	}
	return slices.DeleteFunc(WorkerClusterChecks(), func(name string) bool { return passed[name] })
}

func hardwareStepsPassed(o *output, dir, results string) bool {
	fakePassed := passed(o, filepath.Join(dir, "fake"), "fake walkthroughs")
	realPassed := passed(o, filepath.Join(dir, "real"), "hardware walkthroughs")
	return !failedStep(readText(results)) && fakePassed && realPassed
}

func (hw *hwRun) covered() []string {
	raw := stepLogs(filepath.Join(hw.dir, "real"), fullEverything+"-apply")
	var out []string
	for _, m := range createdLine.FindAllStringSubmatch(raw, -1) {
		out = append(out, m[1])
	}
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

func (hw *hwRun) preflight(ctx context.Context) error {
	o := hw.o
	o.step("Preflight: read the landscape, create nothing")
	api, err := client(hw.endpoint, k0rdent.NewServiceAccountCredential(hw.clientID, hw.secret, nil))
	if err != nil {
		return err
	}
	if err := hw.preflightTarget(ctx, api); err != nil {
		return err
	}
	if err := hw.preflightWalkthrough(ctx, api); err != nil {
		return err
	}
	if hw.on("network") {
		if err := hw.preflightNetwork(ctx, api); err != nil {
			return err
		}
	}
	if hw.on("file_store") {
		if err := hw.preflightShareTypes(ctx, api); err != nil {
			return err
		}
	}
	var creates []string
	for _, s := range hw.onSwitches {
		for _, r := range hwSwitchResources[s] {
			creates = append(creates, resourceName(r))
		}
	}
	o.good("this run creates: %s", strings.Join(slices.Compact(slices.Sorted(slices.Values(creates))), " "))
	if !hw.on("cluster") && hw.on("instance_group") && hw.groupGrows {
		o.note("no cluster: the instance group runs alone, and grows by one host before the destroy")
	}
	hw.r.result("PASS", "preflight", "cluster type version "+hw.clusterVersion)
	return nil
}

func (hw *hwRun) preflightList(ctx context.Context, what, key string, call func(context.Context) (*http.Response, error)) ([]map[string]any, error) {
	body, gerr := hw.preflightGet(ctx, call)
	var r []map[string]any
	if gerr == nil {
		r, gerr = rows(body, key)
	}
	if gerr != nil {
		return nil, fail("%s: %v", what, gerr)
	}
	return r, nil
}

func preflightFind(rows []map[string]any, conds ...string) []string {
	var ids []string
rows:
	for _, r := range rows {
		for _, c := range conds {
			k, want, _ := strings.Cut(c, "=")
			have := field(r, k)
			if p, ok := strings.CutSuffix(want, "*"); (ok && !strings.HasPrefix(have, p)) || (!ok && have != want) {
				continue rows
			}
		}
		ids = append(ids, cmp.Or(field(r, "id"), field(r, "versionId")))
	}
	return ids
}
func (hw *hwRun) preflightTarget(ctx context.Context, api *k0rdent.ClientWithResponses) error {
	o := hw.o
	regions, err := hw.preflightList(ctx, "could not list the regions", "regions", func(ctx context.Context) (*http.Response, error) { return api.ListRegions(ctx) })
	if err != nil {
		return fail("the credential got no token from %s, or %v", hw.endpoint, err)
	}
	o.good("the credential gets a token")
	if len(preflightFind(regions, "id="+hw.region)) == 0 {
		return fail("the landscape serves no region %s", hw.region)
	}
	o.good("region %s", hw.region)
	limit := k0rdent.Limit(100)
	clusters, err := hw.preflightList(ctx, "could not list the clusters in project "+hw.project+". Check the project id, and that the credential has compute-admin there", "clusters",
		func(ctx context.Context) (*http.Response, error) {
			return api.ListClusters(ctx, hw.region, hw.project, &k0rdent.ListClustersParams{Limit: &limit})
		})
	if err != nil {
		return err
	}
	o.good("project %s", hw.project)
	if left := preflightFind(clusters, "id=rapi-hw-*"); len(left) > 0 {
		o.warn("clusters an earlier hardware run left in %s: %s", hw.project, strings.Join(left, " "))
	}
	return nil
}

func (hw *hwRun) preflightNetwork(ctx context.Context, api *k0rdent.ClientWithResponses) error {
	o := hw.o
	pools, err := hw.preflightList(ctx, "could not list the address pools", "addressPools", func(ctx context.Context) (*http.Response, error) { return api.ListAddressPools(ctx, hw.region, nil) })
	if err != nil {
		return err
	}
	if pool := os.Getenv("REAL_API_ADDRESS_POOL"); pool != "" {
		if len(preflightFind(pools, "id="+pool, filterActive)) == 0 {
			return fail("no active address pool %s in %s", pool, hw.region)
		}
		o.good("address pool %s is active", pool)
	} else {
		if len(preflightFind(pools, filterActive, "routable=false")) == 0 {
			return fail("no active address pool that isn't routable in %s, for the subnets. Name one in REAL_API_ADDRESS_POOL", hw.region)
		}
		o.good("an active address pool that isn't routable")
	}
	return nil
}

func (hw *hwRun) preflightShareTypes(ctx context.Context, api *k0rdent.ClientWithResponses) error {
	params := k0rdent.ListShareTypesParams{IncludeTotal: new(true), Limit: new(k0rdent.Limit(100)), Offset: new(k0rdent.Offset)}
	page, err := preflightJSON[k0rdent.ShareTypePage](ctx, hw, func(ctx context.Context) (*http.Response, error) {
		return api.ListShareTypes(ctx, hw.region, &params)
	})
	if err != nil {
		return fail("could not read the storage share types in %s: %v", hw.region, err)
	}
	if EmptyShareTypeCatalog(page) && hw.claim {
		hw.r.result("SKIP", StorageClaimSkip, "the region reports zero share types")
		return fail("%s=1 needs storage, and %s reports zero share types. Nothing was created and nothing was proven", StorageClaimVariable, hw.region)
	}
	if EmptyShareTypeCatalog(page) {
		hw.noShareTypes = true
		hw.onSwitches = slices.DeleteFunc(hw.onSwitches, func(name string) bool { return name == "file_store" })
		if hw.r != nil {
			hw.r.result("SKIP", "file store", "storage not proven because the region reports zero share types")
		}
		hw.o.note("%s", UpgradeStorageSkip)
		return nil
	}
	if page.ShareTypes != nil && slices.ContainsFunc(*page.ShareTypes, func(share k0rdent.ShareType) bool {
		return share.State != nil && *share.State == k0rdent.ShareTypeStateActive
	}) {
		hw.o.good("an active share type")
		return nil
	}
	return fail("no active share type in %s for the file store. Turn it off with REAL_API_BUILD_OFF=file_store, and the record says so", hw.region)
}

func (hw *hwRun) sides() []string {
	return []string{filepath.Join(hw.dir, "real", hardwareMetadataDir), filepath.Join(hw.dir, "real", fullEverything), filepath.Join(hw.dir, "real", "look")}
}

// A state that cannot be read counts as holding something, so its destroy is not skipped.
func (hw *hwRun) holds(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, terraformStateFile)); err != nil {
		return false
	}
	out, err := hw.r.output(dir, tfAction{operation: tfStateLS})
	if err != nil {
		return true
	}
	for _, a := range strings.Fields(string(out)) {
		if !strings.HasPrefix(a, "data.") {
			return true
		}
	}
	return false
}

// Retry only a single explicit busy refusal. A generic conflict can mean
// another resource still depends on this one.
func transientDestroyConflict(log string) bool {
	_, detail, ok := strings.Cut(log, "Error:")
	return ok && !strings.Contains(detail, "Error:") &&
		strings.Contains(detail, "The platform answered 409 Conflict.") &&
		strings.Contains(strings.Join(strings.Fields(strings.ToLower(detail)), " "), "retry shortly")
}

func (hw *hwRun) cleanup(ctx context.Context) {
	if os.Getenv("REAL_API_KEEP") == "1" || hw.r == nil {
		return
	}
	for _, d := range hw.sides() {
		if hw.holds(d) {
			hw.cleanupDir(ctx, d)
		}
	}
}

func (hw *hwRun) cleanupDir(ctx context.Context, d string) {
	r := *hw.r
	r.pace, r.heartbeat = 0, 0
	rel := strings.TrimPrefix(d, hw.dir+"/")
	resultName := "cleanup " + rel
	hw.o.say("%s[%s]%s cleanup: destroying what %s still holds. Log: %s-cleanup.log", hw.o.dim, time.Now().Format("15:04:05"), hw.o.rset, rel, d)
	r.dir, r.results = filepath.Dir(d), ""
	cleanup := context.WithoutCancel(ctx)
	hw.dropUnmadeClaim(&r, d)
	name := filepath.Base(d) + "-cleanup"
	retried, err := r.stepWithDetail(cleanup, name, d, tfAction{operation: tfDestroy})
	log := d + "-cleanup.log"
	if err != nil && transientDestroyConflict(readText(log)) && hw.holds(d) {
		// Each command has its limit, so a retry gets as long as the first try.
		if sleep(cleanup, 5*time.Second) == nil {
			log = d + "-cleanup-retry.log"
			var detail string
			detail, err = r.stepWithDetail(cleanup, name+"-retry", d, tfAction{operation: tfDestroy})
			retried += detail
		}
	}
	if err != nil && hasStorageClaim(d) {
		hw.o.warn("dropping the claim and the pod from state, and destroying the cluster without them")
		hw.r.result("FAIL", resultName+" volume", "the claim wasn't deleted, so its volume may be left on the storage backend")
		log = d + "-cleanup-cluster.log"
		if err = r.dropStorageClaim(d); err == nil {
			var detail string
			detail, err = r.stepWithDetail(cleanup, name+"-cluster", d, tfAction{operation: tfDestroy})
			retried += detail
		}
	}
	if err == nil && !hw.holds(d) {
		hw.r.result("PASS", resultName, strings.TrimPrefix(retried, ", "))
	} else {
		hw.r.result("FAIL", resultName, log+retried)
	}
}

// dropUnmadeClaim removes unused claim configuration before destroy when the
// cluster was only partially created. If removal fails, it logs a warning and
// lets destroy proceed.
func (hw *hwRun) dropUnmadeClaim(r *tfRun, dir string) {
	if !hasStorageClaim(dir) {
		return
	}
	if kube, err := r.claimInState(dir); err != nil || len(kube) > 0 {
		return
	}
	if err := r.dropStorageClaim(dir); err != nil {
		hw.o.warn("could not take the claim out of %s: %v", dir, err)
	}
}

func (hw *hwRun) summary(plannedLeft bool) {
	o := hw.o
	o.step(fmt.Sprintf("Summary: hardware run %s on %s, API %s, %s", hw.id, hw.label, hw.api, took(time.Since(hw.start))))
	raw := []byte(readText(hw.results))
	for _, l := range strings.Split(string(raw), "\n") {
		if resultLine.MatchString(l) {
			o.say("   %s", l)
		}
	}
	if c, err := os.ReadFile(filepath.Join(hw.dir, "compare.txt")); err == nil && len(c) > 0 {
		o.note("fake drift: %s", firstLine(string(c), comparedMarker))
	}
	o.note("%s", hw.recordSays)
	state := hw.summaryState()
	crashed := hw.summaryCrashes()
	landscape := hw.summaryLandscape()
	if !state && !crashed && !landscape && !plannedLeft {
		o.note("nothing left on %s from this run, in state or on the landscape", hw.host)
	}
	o.note("Results: %s", hw.results)
}

func (hw *hwRun) summaryState() bool {
	o := hw.o
	anyLeft := false
	for _, d := range hw.sides() {
		if hw.r == nil || !hw.holds(d) {
			continue
		}
		anyLeft = true
		o.warn("%s still holds, on %s:", strings.TrimPrefix(d, hw.dir+"/"), hw.host)
		if s, err := showState(hw.r, d); err == nil {
			hw.held(s.Values.RootModule)
		}
		o.warn("remove it with your landscape's variables set, as for this run:")
		o.warn("  cd %s && TF_CLI_CONFIG_FILE=%s %s destroy", d, filepath.Join(hw.dir, "terraform.rc"), hw.r.bin.Path())
	}
	return anyLeft
}

func (hw *hwRun) summaryCrashes() bool {
	o := hw.o
	logs, err := filepath.Glob(filepath.Join(hw.dir, "real", "*.log"))
	if err != nil {
		o.warn("could not list the logs: %v", err)
	}
	var crashed []string
	for _, l := range logs {
		if b := []byte(readText(l)); bytes.Contains(b, []byte("TERRAFORM CRASH")) {
			crashed = append(crashed, l)
		}
	}
	if len(crashed) > 0 {

		o.warn("Terraform crashed in %s. Its state may miss what it made.", strings.Join(crashed, " "))
	}
	return len(crashed) > 0
}

func (hw *hwRun) summaryLandscape() bool {
	o := hw.o
	anyLeft := false
	// State can miss what the platform made, after a crash or a kill, so ask the landscape too.
	left, unread := hw.landscapeLeft()
	if len(unread) > 0 {
		anyLeft = true
		o.warn("could not read %s to check what's left there, outside state:", hw.host)
		for _, u := range unread {
			o.say("       (%s)", u)
		}
	}
	if len(left) > 0 {
		anyLeft = true
		o.warn("the landscape still has, named for this run:")
		for _, l := range left {
			o.say("       %s", l)
		}
		o.warn("anything no state above holds has to go in the console or through the API")
	}
	return anyLeft
}

func (hw *hwRun) held(m jsonModule) {
	for _, r := range m.Resources {
		if r.Mode == "managed" {
			hw.o.say("       %s  id %v", r.Address, r.Values["id"])
		}
	}
	for _, c := range m.ChildModules {
		hw.held(c)
	}
}

// reader reuses one client for reads outside Terraform. Creating a client for
// each poll would request a new token every few seconds.
func (hw *hwRun) reader() (*k0rdent.ClientWithResponses, error) {
	if hw.reads != nil {
		return hw.reads, nil
	}
	api, err := client(hw.endpoint, k0rdent.NewServiceAccountCredential(hw.clientID, hw.secret, nil))
	if err == nil {
		hw.reads = api
	}
	return api, err
}

func (hw *hwRun) landscapeLeft() (left, unread []string) {
	api, err := hw.reader()
	if err != nil {
		return nil, []string{"could not read the landscape: no client"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	inventory := projectInventory{c: api, region: hw.region, project: hw.project}
	base := "/v1/regions/" + hw.region + "/projects/" + hw.project + "/"
	for _, collection := range inventory.collections() {
		found, err := collection.inventoryList.rows(ctx)
		if err != nil {
			unread = append(unread, "could not list "+strings.TrimPrefix(collection.path, base))
		}
		for _, row := range found {
			if strings.HasPrefix(row.ID, hw.id) {
				left = append(left, collection.label+" "+row.ID)
			}
		}
	}
	return left, unread
}
