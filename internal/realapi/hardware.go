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
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

// Hardware mode. A kind stack allocates no subnet from a pool, runs no
// storage service and has no host for an instance group, so those resources
// never meet the real API in run. hardware runs look/ and full-everything on
// a landscape with hardware, against the fake too, through the same recorder.
// TESTING.md lists what it reads.

// hwBuildOn are full/'s build switches hardware mode turns on. cluster can be
// turned off with REAL_API_BUILD_OFF, for a run of the instance group alone: a
// landscape can hold more pools than its quota gives servers for a cluster and
// a group at once.
var hwBuildOn = []string{"cluster", "network", "security_group", "vpc_security_groups", "instance_group", "file_store", "vpc_peering"}

// hwKindCovers stay off: kind covers both, a webhook to an address nobody
// serves gets turned off partway through a long run, and a project of its own
// needs organizations-admin.
var hwKindCovers = []string{"webhook", "own_project"}

// hwSwitchResources are the resources each switch builds.
var hwSwitchResources = map[string][]string{
	"cluster": {"kubernetes_cluster"}, "network": {"network", "subnet"}, "security_group": {"security_group"},
	"vpc_security_groups": {"vpc_security_groups"}, "instance_group": {"instance_group"},
	"file_store": {"file_store"}, "vpc_peering": {"vpc_peering"},
}

// hwRun is one hardware run.
type hwRun struct {
	o                                       *output
	id, dir, results, lock                  string
	endpoint, host, clientID, secret        string
	region, project, clusterType            string
	label, api, apiSource, want, fake, code string
	off, onSwitches                         []string
	start                                   time.Time
	recordSays                              string
	r                                       *tfRun
}

const (
	// realAPIDir is the repo's directory for real API runs.
	realAPIDir = ".real-api"
	// comparedMarker ends the line of fakedrift's report that counts the
	// operations it compared.
	comparedMarker = "operations compared"
	stepFakeDrift  = "fake drift"
	filterActive   = "state=active"
)

func (hw *hwRun) on(s string) bool { return slices.Contains(hw.onSwitches, s) }

// switches turns full/'s build switches this run turns on on, and every other
// one off, and on the landscape's side builds from REAL_API_ADDRESS_POOL. Both
// sides say in their display names and descriptions that a Terraform provider
// automated test made them, so what a killed run leaves reads as safe to
// delete.
func (hw *hwRun) switches(f *walkthrough.Tfvars, sd side) {
	f.OnlyBuild, f.Build = true, map[string]bool{}
	for _, s := range hw.onSwitches {
		f.Build[s] = true
	}
	if pool := os.Getenv("REAL_API_ADDRESS_POOL"); sd == hwReal && pool != "" {
		f.Settings["address_pool"] = pool
	}
	f.Settings["test_purpose"] = "Terraform provider automated test"
}

// grow adds one to the instance group's worker pool in dir's
// terraform.tfvars, for a run with no cluster: the next apply grows the group
// by one host. The pool and its size come from state, so the runner needs no
// knowledge of the cluster type's pools, and worker_counts is the one knob
// full/ sizes a pool with on both sides of the run.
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
		p, ok := pools[pool].(map[string]any)
		if !ok {
			continue
		}
		size, ok := p["size"].(float64)
		if !ok {
			return fail("instance group pool %s has no size in state", pool)
		}
		appendLine(filepath.Join(dir, "terraform.tfvars"), fmt.Sprintf("worker_counts = { %s = %d }", pool, int(size)+1))
		return nil
	}
	return errors.New("no instance group with a pool in state")
}

// LandscapeAPIVersion is a landscape with hardware's API version, read from
// the API's images in REAL_API_KUBE_CONTEXT or stated in REAL_API_VERSION, and
// where it came from. It fails when both are set and differ, or neither is,
// so no run on a landscape reads as proof for an API it didn't run.
func LandscapeAPIVersion() (version, source string, err error) {
	stated, kube := os.Getenv("REAL_API_VERSION"), os.Getenv("REAL_API_KUBE_CONTEXT")
	if kube != "" {
		read, err := stackAPIVersion(kube)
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
	crashingTF    = regexp.MustCompile(`^Terraform v1\.16\.[0-4]$`)
	createdLine   = regexp.MustCompile(`(?m)^([a-z0-9]+_[a-z_]*)\.[^:]*: Creation complete`)
	loopbackHosts = regexp.MustCompile(`^(localhost(:.*)?|127\..*|\[::1\].*)$`)
	resultLine    = regexp.MustCompile(`^(PASS|FAIL|STOP|SKIP) `)
)

// newHardwareRun checks what hardware mode reads, before it builds or creates
// anything.
func newHardwareRun(o *output, repo, bin string) (*hwRun, error) {
	hw := &hwRun{o: o, endpoint: getenv("ENDPOINT")}
	if hw.endpoint == "" {
		return nil, fail("%s is not set. It is the landscape's gateway, such as https://api.example.com", envVar("ENDPOINT"))
	}
	hw.host = host(hw.endpoint)
	if loopbackHosts.MatchString(hw.host) && os.Getenv("REAL_API_HARDWARE_TEST_LOOPBACK") != "1" {
		// The test stands a fake in for a landscape on loopback.
		return nil, fail("%s is %s, on this machine. Hardware mode runs against a landscape with hardware. For a kind stack, run make real-api-check", envVar("ENDPOINT"), hw.endpoint)
	}
	if !encrypted(hw.endpoint) {
		return nil, fail("%s is %s. Use https: the credential goes in the body of the token request", envVar("ENDPOINT"), hw.endpoint)
	}
	switch confirm := os.Getenv("REAL_API_CONFIRM"); {
	case confirm == "":
		return nil, fail("make real-api-check-hardware creates real clusters and hosts on %s, for hours.\n\n   Confirm the landscape by naming its host:\n\n       REAL_API_CONFIRM=%s make real-api-check-hardware", hw.host, hw.host)
	case confirm != hw.host:
		return nil, fail("REAL_API_CONFIRM is %q, and %s's host is %q. They have to match", confirm, envVar("ENDPOINT"), hw.host)
	}
	for _, s := range []string{"REGION", "PROJECT", "CLIENT_ID", "CLIENT_SECRET"} {
		if getenv(s) == "" {
			return nil, fail("%s is not set. TESTING.md lists what make real-api-check-hardware needs", envVar(s))
		}
	}
	hw.region, hw.project, hw.clientID, hw.secret = getenv("REGION"), getenv("PROJECT"), getenv("CLIENT_ID"), getenv("CLIENT_SECRET")
	if hw.clusterType = os.Getenv("REAL_API_CLUSTER_TYPE"); hw.clusterType == "" {
		return nil, fail("REAL_API_CLUSTER_TYPE is not set. It is a cluster type id in %s with a worker pool and hardware free for a control plane, its workers and one host", hw.region)
	}
	hw.off = strings.Fields(os.Getenv("REAL_API_BUILD_OFF"))
	for _, s := range hw.off {
		if !slices.Contains(hwBuildOn, s) {
			return nil, fail("REAL_API_BUILD_OFF names %s. The switches this run turns on are: %s", s, strings.Join(hwBuildOn, " "))
		}
	}
	for _, s := range hwBuildOn {
		if !slices.Contains(hw.off, s) {
			hw.onSwitches = append(hw.onSwitches, s)
		}
	}
	if !hw.on("cluster") && hw.on("vpc_peering") {
		return nil, errors.New("REAL_API_BUILD_OFF names cluster but not vpc_peering, and a peering needs the cluster's VPC. Turn vpc_peering off too")
	}
	// Terraform 1.16.0 to 1.16.4 can crash on one interrupt while two creates
	// wait, and empty the state file (hashicorp/terraform#39287, fixed in
	// 1.16.5). This run's cleanup interrupts Terraform, and the state is all
	// that says which hosts it made.
	if v := cliVersion(bin); crashingTF.MatchString(v) {
		return nil, fail("%s can lose the whole state when a run is interrupted, and this run's cleanup interrupts it. Use Terraform 1.16.5 or later, or OpenTofu, with TF_BIN=<path>", v)
	}
	if hw.label = cmp.Or(os.Getenv("REAL_API_LANDSCAPE"), "hardware"); !labelShape.MatchString(hw.label) {
		return nil, fail("REAL_API_LANDSCAPE is %q. It goes in a public record, so it's a short label such as lab-a, never a host name: lower-case letters, digits and hyphens", hw.label)
	}
	var err error
	if hw.api, hw.apiSource, err = LandscapeAPIVersion(); err != nil {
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

// hardware is make real-api-check-hardware. It creates real clusters and
// hosts, for hours, and writes ci/real-api/hardware-record.json when every
// step passes.
func hardware(ctx context.Context, o *output, repo string) (err error) {
	if err = need("go", "ssh-keygen"); err != nil {
		return err
	}
	bin, err := terraformBin()
	if err != nil {
		return err
	}
	hw, err := newHardwareRun(o, repo, bin)
	if err != nil {
		return err
	}
	hw.start = time.Now()
	hw.id = fmt.Sprintf("rapi-hw-%d", time.Now().Unix()%1000000)
	if err = privateDir(filepath.Join(repo, realAPIDir)); err != nil {
		return err
	}
	hw.dir = filepath.Join(repo, realAPIDir, "hardware", hw.id)
	if err = os.MkdirAll(hw.dir, 0o700); err != nil {
		return fail("could not make %s: %v", hw.dir, err)
	}
	hw.lock = filepath.Join(repo, realAPIDir, "hardware", hw.host+".lock")
	if err = os.Mkdir(hw.lock, 0o700); err != nil {
		return fail("another hardware run against %s holds %s (pid %s). If none is running, remove the directory", hw.host, hw.lock, strings.TrimSpace(readText(filepath.Join(hw.lock, "pid"))))
	}
	if err = os.WriteFile(filepath.Join(hw.lock, "pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		return err
	}
	hw.results = filepath.Join(hw.dir, "results.txt")
	hw.recordSays = "no record written: the run didn't finish"
	err = os.WriteFile(hw.results, fmt.Appendf(nil, "k0rdent AI Terraform provider: real-API check on hardware\nrun:          %s\ndate:         %s\nlandscape:    %s (%s)\napi version:  %s, %s. The provider tracks %s\nwhere:        region %s, project %s, cluster type %s\nswitches on:  %s\n\n",
		hw.id, now(), hw.label, hw.host, hw.api, hw.apiSource, hw.want, hw.region, hw.project, hw.clusterType, strings.Join(hw.onSwitches, " ")), 0o600)

	o.say("%s", o.bold("k0rdent AI Terraform provider: real-API check on hardware"))
	o.warn("this creates real clusters and hosts on %s and destroys them again. It takes hours.", hw.host)
	o.note("run %s, results in %s", hw.id, hw.results)
	if hw.api != hw.want {
		o.warn("the landscape runs API %s, and %s says %s. The record says both.", hw.api, apiVersionFile, hw.want)
	}
	heartbeat, err := seconds("REAL_API_HEARTBEAT", 300)
	if err != nil {
		return err
	}
	pace, err := seconds("REAL_API_MINT_PACE", 7)
	if err != nil {
		return err
	}
	hw.r = &tfRun{o: o, bin: bin, results: hw.results, heartbeat: heartbeat, ownGroup: true}
	var servers []*server
	defer func() {
		for _, s := range servers {
			s.stop()
		}
		hw.cleanup(ctx)
		hw.summary()
		_ = os.Remove(filepath.Join(hw.lock, "pid"))
		_ = os.Remove(hw.lock)
		if sig := stoppedBy(ctx); sig != nil {
			err = sig
		}
		status := 0
		if err != nil {
			status = 1
			if s, ok := err.(signalled); ok {
				status = int(s)
			}
		}
		if werr := os.WriteFile(filepath.Join(hw.dir, "exit"), fmt.Appendf(nil, "%d\n", status), 0o600); werr != nil {
			o.warn("could not write the exit status: %v", werr)
		}
	}()

	if err = hw.preflight(ctx); err != nil {
		return err
	}
	o.step("Build")
	t, err := buildTools(ctx, o, repo, hw.dir)
	if err != nil {
		return err
	}
	hw.r.result("PASS", "build", "")
	// What the cleanup destroys with, against the landscape itself: the
	// recorder may be gone by then.
	hw.r.env = env(map[string]string{"TF_CLI_CONFIG_FILE": t.rc, "TF_IN_AUTOMATION": "1", envVar("ENDPOINT"): hw.endpoint,
		envVar("CLIENT_ID"): hw.clientID, envVar("CLIENT_SECRET"): hw.secret}, envVar("REGION"), envVar("PROJECT"), envVar("API_KEY"))

	o.step("The fake: look/ and full-everything")
	fake, err := start(t.fake, filepath.Join(hw.dir, "fake.log"), "-secrets-file", filepath.Join(hw.dir, "fake-secrets.env"))
	if err != nil {
		return err
	}
	servers = append(servers, fake)
	secrets, err := fakeSecrets(filepath.Join(hw.dir, "fake-secrets.env"))
	if err != nil {
		return err
	}
	rec, err := start(t.drift, filepath.Join(hw.dir, "fake.ndjson.log"), "record", "-upstream", fake.url, "-out", filepath.Join(hw.dir, "fake.ndjson"))
	if err != nil {
		return err
	}
	servers = append(servers, rec)
	unset := []string{envVar("REGION"), envVar("PROJECT"), envVar("API_KEY")}
	side := func(name, endpoint, id, secret string, pace time.Duration) *tfRun {
		r := *hw.r
		r.dir, r.pace = filepath.Join(hw.dir, name), pace
		r.env = env(map[string]string{"TF_CLI_CONFIG_FILE": t.rc, "TF_IN_AUTOMATION": "1", envVar("ENDPOINT"): endpoint,
			envVar("CLIENT_ID"): id, envVar("CLIENT_SECRET"): secret}, unset...)
		return &r
	}
	if err = walkthroughs(ctx, side("fake", rec.url, secrets["FAKE_CLIENT_ID"], secrets["FAKE_CLIENT_SECRET"], 0), repo, hwFake, hw); err != nil {
		return err
	}

	o.step("The landscape: look/ and full-everything on " + hw.host)
	land, err := start(t.drift, filepath.Join(hw.dir, "real.ndjson.log"), "record", "-upstream", hw.endpoint, "-out", filepath.Join(hw.dir, "real.ndjson"))
	if err != nil {
		return err
	}
	servers = append(servers, land)
	// As a reader runs the walkthrough: the endpoint and the credential only.
	if err := walkthroughs(ctx, side("real", land.url, hw.clientID, hw.secret, pace), repo, hwReal, hw); err != nil {
		return err
	}

	o.step("Fake drift: compare")
	// -partial: this run covers a slice of the operations, so an accepted
	// line it didn't see is listed, not failed. The run on kind keeps the
	// list current. -landscape hardware: this run's real recording is the
	// landscape's, so an accepted line for the kind landscape is neither
	// matched nor stale.
	compared, ok := compare(ctx, t.drift, repo, hw.dir, "hardware", true)
	if ok {
		o.good("%s", firstLine(compared, comparedMarker))
		hw.r.result("PASS", stepFakeDrift, firstLine(compared, comparedMarker))
	} else {
		o.say("%s", compared)
		o.warn("fix the fake to answer as the real API does, or add a line with the reason to ci/fake-drift-accepted.json")
		hw.r.result("FAIL", stepFakeDrift, filepath.Join(hw.dir, "compare.txt"))
	}
	if os.Getenv("REAL_API_KEEP") == "1" {
		hw.recordSays = "no record written: REAL_API_KEEP=1 skips the destroys, so the run isn't whole"
		return errors.New(hw.recordSays)
	}
	raw := []byte(readText(hw.results))
	if bytes.Contains(raw, []byte("\nFAIL")) || len(failedSteps(filepath.Join(hw.dir, "fake"))) > 0 || len(failedSteps(filepath.Join(hw.dir, "real"))) > 0 {
		hw.recordSays = "no record written: a step failed. " + hwRecordFile + " is unchanged"
		return errors.New(hw.recordSays)
	}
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
	covered := hw.covered()
	if err := mergeHardwareRecord(filepath.Join(repo, hwRecordFile), HardwareRecord{
		Landscape: hw.label, APIVersion: hw.api, APIVersionSource: hw.apiSource, ProviderTracks: hw.want, Fake: hw.fake, Code: hw.code,
		Terraform: cliVersion(bin), Steps: orderedSteps{{"walkthroughs", "PASS"}, {stepFakeDrift, "PASS"}}, Took: took(time.Since(hw.start)),
	}, HardwareRun{ID: hw.id, Ran: now(), Build: build, Covered: covered}); err != nil {
		return fail("could not write %s: %v", hwRecordFile, err)
	}
	hw.recordSays = "wrote " + hwRecordFile + ". Commit it."
	hw.r.result("PASS", "record", "covers: "+strings.Join(covered, " "))
	return nil
}

// covered is each resource type the landscape created, from the real side's
// apply log.
func (hw *hwRun) covered() []string {
	raw := []byte(readText(filepath.Join(hw.dir, "real", "full-everything-apply.log")))
	out := []string{}
	for _, m := range createdLine.FindAllStringSubmatch(string(raw), -1) {
		out = append(out, m[1])
	}
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

// preflight reads the landscape and creates nothing, so a missing piece fails
// in seconds, not an hour into a create.
func (hw *hwRun) preflight(ctx context.Context) error {
	o := hw.o
	o.step("Preflight: read the landscape, create nothing")
	api, err := client(hw.endpoint, k0rdent.NewServiceAccountCredential(hw.clientID, hw.secret, nil))
	if err != nil {
		return err
	}
	region := hw.region
	list := func(what, key string, call func(context.Context) (*http.Response, error)) ([]map[string]any, error) {
		body, gerr := get(ctx, call)
		var r []map[string]any
		if gerr == nil {
			r, gerr = rows(body, key)
		}
		if gerr != nil {
			return nil, fail("%s: %v", what, gerr)
		}
		return r, nil
	}
	find := func(rows []map[string]any, conds ...string) []string {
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
	regions, err := list("could not list the regions", "regions", func(ctx context.Context) (*http.Response, error) { return api.ListRegions(ctx) })
	if err != nil {
		return fail("the credential got no token from %s, or %v", hw.endpoint, err)
	}
	o.good("the credential gets a token")
	if len(find(regions, "id="+hw.region)) == 0 {
		return fail("the landscape serves no region %s", hw.region)
	}
	o.good("region %s", hw.region)
	limit := k0rdent.Limit(100)
	clusters, err := list("could not list the clusters in project "+hw.project+". Check the project id, and that the credential has compute-admin there", "clusters",
		func(ctx context.Context) (*http.Response, error) {
			return api.ListClusters(ctx, region, hw.project, &k0rdent.ListClustersParams{Limit: &limit})
		})
	if err != nil {
		return err
	}
	o.good("project %s", hw.project)
	if left := find(clusters, "id=rapi-hw-*"); len(left) > 0 {
		o.warn("clusters an earlier hardware run left in %s: %s", hw.project, strings.Join(left, " "))
	}
	versions, err := list("could not read cluster type "+hw.clusterType+"'s versions in "+hw.region, "versions",
		func(ctx context.Context) (*http.Response, error) {
			return api.ListClusterTypeVersions(ctx, region, hw.clusterType, nil)
		})
	if err != nil {
		return err
	}
	if len(find(versions, "status=available")) == 0 {
		return fail("cluster type %s has no available version in %s", hw.clusterType, hw.region)
	}
	o.good("cluster type %s has an available version", hw.clusterType)
	var creates []string
	for _, s := range hw.onSwitches {
		for _, r := range hwSwitchResources[s] {
			creates = append(creates, resourceName(r))
		}
	}
	o.good("this run creates: %s", strings.Join(slices.Compact(slices.Sorted(slices.Values(creates))), " "))
	if !hw.on("cluster") {
		o.note("no cluster: the instance group runs alone, and grows by one host before the destroy")
	}
	if hw.on("network") {
		pools, err := list("could not list the address pools", "addressPools", func(ctx context.Context) (*http.Response, error) { return api.ListAddressPools(ctx, region, nil) })
		if err != nil {
			return err
		}
		if pool := os.Getenv("REAL_API_ADDRESS_POOL"); pool != "" {
			if len(find(pools, "id="+pool, filterActive)) == 0 {
				return fail("no active address pool %s in %s", pool, hw.region)
			}
			o.good("address pool %s is active", pool)
		} else {
			if len(find(pools, filterActive, "routable=false")) == 0 {
				return fail("no active address pool that isn't routable in %s, for the subnets. Name one in REAL_API_ADDRESS_POOL", hw.region)
			}
			o.good("an active address pool that isn't routable")
		}
	}
	if hw.on("file_store") {
		types, err := list("could not list the share types", "shareTypes", func(ctx context.Context) (*http.Response, error) { return api.ListShareTypes(ctx, region, nil) })
		if err != nil {
			return err
		}
		if len(find(types, filterActive)) == 0 {
			return fail("no active share type in %s for the file store. Turn it off with REAL_API_BUILD_OFF=file_store, and the record says so", hw.region)
		}
		o.good("an active share type")
	}
	hw.r.result("PASS", "preflight", "")
	return nil
}

// sides are the landscape side's directories that can hold what the run
// made, in the order the cleanup destroys them.
func (hw *hwRun) sides() []string {
	return []string{filepath.Join(hw.dir, "real", "full-everything"), filepath.Join(hw.dir, "real", "look")}
}

// holds is whether dir's state still holds a managed resource, or can't be
// read: a destroy of an empty state does nothing, and a skipped one can leave
// hardware running.
func (hw *hwRun) holds(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "terraform.tfstate")); err != nil {
		return false
	}
	out, err := hw.r.output(dir, "state", "list")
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

// cleanup destroys what the landscape side still holds, unless
// REAL_API_KEEP=1, against the landscape itself, without the recorder, which
// may be gone.
func (hw *hwRun) cleanup(ctx context.Context) {
	if os.Getenv("REAL_API_KEEP") == "1" || hw.r == nil {
		return
	}
	r := *hw.r
	r.pace, r.heartbeat = 0, 0
	for _, d := range hw.sides() {
		if !hw.holds(d) {
			continue
		}
		rel := strings.TrimPrefix(d, hw.dir+"/")
		hw.o.say("%s[%s]%s cleanup: destroying what %s still holds. Log: %s-cleanup.log", hw.o.dim, time.Now().Format("15:04:05"), hw.o.rset, rel, d)
		r.dir, r.results = filepath.Dir(d), ""
		if r.step(context.WithoutCancel(ctx), filepath.Base(d)+"-cleanup", d, "destroy", flagAutoApprove, flagNoInput) == nil {
			hw.r.result("PASS", "cleanup "+rel, "")
		} else {
			hw.r.result("FAIL", "cleanup "+rel, d+"-cleanup.log")
		}
	}
}

// summary prints one screen: what ran, the drift result, the record, how
// long it took, and what's left on the landscape with the commands that
// remove it.
func (hw *hwRun) summary() {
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
		o.warn("  cd %s && TF_CLI_CONFIG_FILE=%s %s destroy", d, filepath.Join(hw.dir, "terraform.rc"), hw.r.bin)
	}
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
		anyLeft = true
		o.warn("Terraform crashed in %s. Its state may miss what it made.", strings.Join(crashed, " "))
	}
	// State can miss what the platform made, after a crash or a kill, so ask
	// the landscape too.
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
	if !anyLeft {
		o.note("nothing left on %s from this run, in state or on the landscape", hw.host)
	}
	o.note("Results: %s", hw.results)
}

// held prints each managed resource a state module holds, with its id.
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

// landscapeLeft is each object in the project whose id starts with this
// run's id, as "<kind> <id>", read from the landscape, not from state, and
// what couldn't be read.
func (hw *hwRun) landscapeLeft() (left, unread []string) {
	api, err := client(hw.endpoint, k0rdent.NewServiceAccountCredential(hw.clientID, hw.secret, nil))
	if err != nil {
		return nil, []string{"could not read the landscape: no client"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r, p := hw.region, hw.project
	limit := k0rdent.Limit(100)
	for _, k := range []struct {
		path, key string
		call      func(context.Context) (*http.Response, error)
	}{
		{"compute/clusters", "clusters", func(ctx context.Context) (*http.Response, error) {
			return api.ListClusters(ctx, r, p, &k0rdent.ListClustersParams{Limit: &limit})
		}},
		{"compute/instance-groups", "instanceGroups", func(ctx context.Context) (*http.Response, error) {
			return api.ListInstanceGroups(ctx, r, p, &k0rdent.ListInstanceGroupsParams{Limit: &limit})
		}},
		{"storage/file-stores", "fileStores", func(ctx context.Context) (*http.Response, error) {
			return api.ListFileStores(ctx, r, p, &k0rdent.ListFileStoresParams{Limit: &limit})
		}},
		{"networking/networks", "networks", func(ctx context.Context) (*http.Response, error) {
			return api.ListNetworks(ctx, r, p, &k0rdent.ListNetworksParams{Limit: &limit})
		}},
		{"networking/security-groups", "securityGroups", func(ctx context.Context) (*http.Response, error) {
			return api.ListSecurityGroups(ctx, r, p, &k0rdent.ListSecurityGroupsParams{Limit: &limit})
		}},
	} {
		body, err := get(ctx, k.call)
		var found []map[string]any
		if err == nil {
			found, err = rows(body, k.key)
		}
		if err != nil {
			unread = append(unread, "could not list "+k.path)
			continue
		}
		for _, row := range found {
			if id := field(row, "id"); strings.HasPrefix(id, hw.id) {
				_, kind, _ := strings.Cut(k.path, "/")
				left = append(left, kind+" "+id)
			}
		}
	}
	return left, unread
}
