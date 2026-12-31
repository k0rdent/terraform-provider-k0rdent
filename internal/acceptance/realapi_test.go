package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// Real-API mode runs this suite against a running k0rdent API instead of the
// fake, as Linode, Hetzner, Vultr and CoreWeave run theirs against their own
// clouds. It's off unless asked for, because it creates and deletes real
// objects. It reads the provider's own ENDPOINT, REGION, PROJECT, CLIENT_ID
// and CLIENT_SECRET variables (see provider.EnvVar), and three of its own:
//
//	TF_ACC=1 ACC_REAL_CONFIRM=<endpoint host> \
//	  ACC_REAL_CLUSTER_TYPE=<cluster type id> \
//	  ACC_REAL_ORGANIZATION=<organization id> \
//	  ACC_REAL_WORKER_POOL=<the cluster type's worker pool> \
//	  ACC_REAL_ADDRESS_POOL=<address pool id> \
//	  ACC_REAL_GAPS="<gap> ..." \
//	  go test ./internal/acceptance/
//
// The organization, the address pool and the four kind-stack names below are
// optional: the tests that need one skip without it. ACC_REAL_GAPS names what
// the landscape can't do, in the words REAL_API_WALKTHROUGH_GAPS uses for make
// real-api-check, and the tests that need it skip.
//
// ACC_REAL_CONFIRM has to name the endpoint's host, as SWEEP_CONFIRM does for
// `make sweep`, so a shell left holding another landscape's credential fails
// instead of building there. Everything a test makes has an `acc-` id, so
// `make sweep` removes what an interrupted run leaves.
//
// A test that needs what only the fake does, a fault it injects on a marker,
// an object it seeds or its harness endpoints, skips in this mode and says
// which.

// realConfirm names the endpoint host a real-API run is confirmed against.
const realConfirm = "ACC_REAL_CONFIRM"

// realClusterType is the cluster type a real-API run builds clusters from,
// the stack's counterpart of the fake's gpu-training.
const realClusterType = "ACC_REAL_CLUSTER_TYPE"

// realOrganization names the organization the project is in. Optional: the
// tests that name the organization skip without it.
const realOrganization = "ACC_REAL_ORGANIZATION"

// realAddressPool names an address pool in the region, for subnets.
const realAddressPool = "ACC_REAL_ADDRESS_POOL"

// realWorkerPool names the cluster type's worker pool, the fake's
// gpu-workers.
const realWorkerPool = "ACC_REAL_WORKER_POOL"

// realGaps names what the landscape can't do.
const realGaps = "ACC_REAL_GAPS"

// realOtherRegion and realOtherProject name a project locked to another
// region than the run's. Optional: the region mismatch tests use the fake's
// names without them.
const (
	realOtherRegion  = "ACC_REAL_OTHER_REGION"
	realOtherProject = "ACC_REAL_OTHER_PROJECT"
)

// realControlPlanePool names the cluster type's control-plane pool, the
// fake's control-plane. Optional: the tests that name the pool skip unless
// it's that name.
const realControlPlanePool = "ACC_REAL_CONTROL_PLANE_POOL"

// realClusterTypeV2 is the id of the cluster type's version 2, the fake's
// 22222222-2222-2222-2222-222222222222.
const realClusterTypeV2 = "ACC_REAL_CLUSTER_TYPE_VERSION_2"

// landscapeGaps are the gaps ACC_REAL_GAPS can name, and the resource and
// data source types each leaves the landscape unable to serve. subnet-cidr
// isn't one: a subnet still builds there, with a CIDR not from its pool.
var landscapeGaps = map[string][]string{
	"no-file-store": {"file_store", "file_stores", "share_type", "share_types"},
	"no-hosts":      {"instance_group", "instance_groups", "instance", "instances", "instance_power", "vpc_peering", "vpc_peerings"},
	"subnet-cidr":   nil,
}

// gapTypes maps each type this run's landscape can't serve to its gap.
var gapTypes = map[string]string{}

// realAPI is whether this run targets a real API rather than the fake.
var realAPI bool

// Logs from raw Terraform commands must reach gate S4 too.
var rawTerraformCommands atomic.Int64

var realCredentialLogPaths sync.Map

var realCredentialLogCleanups sync.Map

var errRawCommandTraceMissing = errors.New("raw Terraform commands ran without a searchable TRACE log")

// The region, project, cluster type and address pool the suite builds in.
// The fake's seeded ones unless a real-API run names others. They're read
// when the package initializes, not in TestMain, so every package-level name
// built from them, such as clusterTypeRef, is the real one too.
var (
	accRegion           = realOr(provider.EnvVar("REGION"), "us-texas-1")
	accProject          = realOr(provider.EnvVar("PROJECT"), "demo")
	accClusterType      = realOr(realClusterType, "gpu-training")
	accAddressPool      = realOr(realAddressPool, "tenant")
	accWorkerPool       = realOr(realWorkerPool, "gpu-workers")
	accControlPlanePool = realOr(realControlPlanePool, "control-plane")
	// The id of accClusterType's version 2.
	accClusterTypeV2ID = realOr(realClusterTypeV2, "22222222-2222-2222-2222-222222222222")
)

// controlPlaneMarker is the fake marker for the pool only the fake's cluster
// types have, which a real-API run's type has too when it names the pool.
const controlPlaneMarker = `"control-plane" =`

// regionMismatch is a project, the region it's locked to and another region
// to ask for it in: the run's project and the fake's eu-west-1, or on a
// landscape that names a project in another region, that one and the run's
// region.
func regionMismatch() (asked, project, home string) {
	if p, r := realOr(realOtherProject, ""), realOr(realOtherRegion, ""); p != "" && r != "" {
		return accRegion, p, r
	}
	return "eu-west-1", accProject, accRegion
}

// realOr is the variable name's value in a real-API run that sets it, and
// fake otherwise.
func realOr(name, fake string) string {
	// upgrade-test-real clears ACC_REAL_CONFIRM to isolate its target.
	// Its pipeline operations still share the runner's deadlines.
	upgradeLimit := os.Getenv("UPGRADE_REAL") == "1" && (name == "ACC_REAL_PIPELINE_CREATE_TIMEOUT" || name == "ACC_REAL_PIPELINE_WAIT_SECONDS")
	if v := os.Getenv(name); (realAPIRequested() || upgradeLimit) && v != "" {
		return v
	}
	return fake
}

// realAPIRequested is whether the environment asks for a real-API run.
func realAPIRequested() bool { return os.Getenv(realConfirm) != "" }

func realStandInEnv() []string {
	return environWithout("AGAINST_FAKE", "WALKTHROUGH_API_ONLY", "REAL_API_KUBE_CONTEXT", "KIND_NAMESPACE")
}

// configureRealAPI checks the environment a real-API run needs and points the
// suite at it. The provider reads its endpoint, credential, region and project
// from the same variables a user sets.
func configureRealAPI() error {
	ep := os.Getenv(provider.EnvVar("ENDPOINT"))
	if ep == "" {
		return fmt.Errorf("%s is set but %s is not: a real-API run needs the API's endpoint",
			realConfirm, provider.EnvVar("ENDPOINT"))
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s is %q, which is not a URL", provider.EnvVar("ENDPOINT"), ep)
	}
	if got := os.Getenv(realConfirm); got != u.Host {
		return fmt.Errorf("%s is %q and the endpoint's host is %q. Set %s=%s to run against it",
			realConfirm, got, u.Host, realConfirm, u.Host)
	}
	for _, name := range []string{"REGION", "PROJECT"} {
		if os.Getenv(provider.EnvVar(name)) == "" {
			return fmt.Errorf("%s is not set: a real-API run builds in one region and project", provider.EnvVar(name))
		}
	}
	if os.Getenv(provider.EnvVar("CLIENT_ID")) == "" && os.Getenv(provider.EnvVar("API_KEY")) == "" {
		return fmt.Errorf("no credential: set %s and %s, or %s",
			provider.EnvVar("CLIENT_ID"), provider.EnvVar("CLIENT_SECRET"), provider.EnvVar("API_KEY"))
	}
	if os.Getenv(realClusterType) == "" {
		return fmt.Errorf("%s is not set: it names a cluster type in %s with a worker pool",
			realClusterType, os.Getenv(provider.EnvVar("REGION")))
	}
	if os.Getenv(realWorkerPool) == "" {
		return fmt.Errorf("%s is not set: it names %s's worker pool", realWorkerPool, os.Getenv(realClusterType))
	}
	realAPI = true
	endpoint = ep
	for _, gap := range strings.Fields(os.Getenv(realGaps)) {
		types, known := landscapeGaps[gap]
		if !known {
			return fmt.Errorf("%s names %q, and the gaps are no-file-store, no-hosts and subnet-cidr", realGaps, gap)
		}
		for _, t := range types {
			gapTypes[provider.ResourceName(t)] = gap
		}
	}
	// A real cluster settles in its own time. Polling once a second keeps
	// the reads well under any per-minute limit, where the provider's 10s
	// default would make every wait slower than the platform.
	if os.Getenv(provider.EnvVar("POLL_INTERVAL")) == "" {
		if err := os.Setenv(provider.EnvVar("POLL_INTERVAL"), "1s"); err != nil {
			return err
		}
	}
	return nil
}

// countsServed is why a test that counts what the fake served skips in a
// real-API run.
const countsServed = "it counts the requests the fake served, which only the fake's harness reports"

// poolStart is how many nodes a pool a test scales starts with: fake on the
// fake, and none on a real API. A real API grows a pool that has nodes only
// into an infrastructure reservation, and answers 422 "node pool has no
// reservation and 1 existing node(s); scale-up without a reservation is only
// supported when the pool has zero nodes" without one, as the contract lists.
// A stack without hardware has none. Growth from zero depends on the
// deployed compute and workflow versions.
func poolStart(fake int) int {
	if realAPI {
		return 0
	}
	return fake
}

// noReservations is whether this run's landscape binds no infrastructure
// reservation to a pool: a real API whose gaps name no-hosts. The contract
// refuses with 422 a scale of a pool with no bound reservation, so a pool
// there can grow from zero but never shrink.
func noReservations() bool {
	return realAPI && gapTypes[provider.ResourceName("instance_group")] == "no-hosts"
}

// noReservationsStep3 is why the pool drift test stops after its plan on such
// a landscape.
const noReservationsStep3 = "landscape gap no-hosts: step 3 scales the pool back down, and the platform refuses a scale of a pool with no bound infrastructure reservation, which only a landscape with hosts binds"

// noEndpoint is why a test that needs a cluster's API endpoint skips on a
// landscape that gives a cluster none. A kind stack runs the API in mock
// mode, with no control plane behind a cluster, and GET answers the cluster
// with no controlPlane.endpoint.
const noEndpoint = "landscape gap: the platform gave cluster %s no API endpoint, as a kind stack in mock mode gives none"

// needsEndpoint skips the test when the platform gave cluster name no API
// endpoint. A real landscape gives one once the cluster is active.
func needsEndpoint(t *testing.T, name string) {
	t.Helper()
	if !realAPI {
		return
	}
	got, err := readFakeObject(clusterAPIPath(name))
	if err != nil {
		t.Fatal(err)
	}
	if got.ControlPlane.Endpoint.URL == "" {
		skipTest(t, fmt.Sprintf(noEndpoint, name))
	}
}

// needsRoutablePool skips the test on a real API whose address pool isn't
// routable. The contract sets a subnet's gateway only from a routable pool,
// so `allocate_gateway = true` there gets none, and an import, which infers
// the setting from the gateway, can't read it back.
func needsRoutablePool(t *testing.T) {
	t.Helper()
	if !realAPI {
		return
	}
	status, body, err := readFake("/v1/regions/" + accRegion + "/networking/address-pools/" + accAddressPool)
	var pool struct{ Routable bool }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &pool) != nil {
		t.Fatalf("reading address pool %s answered %d: %v %s", accAddressPool, status, err, body)
	}
	if !pool.Routable {
		skipTest(t, fmt.Sprintf("landscape gap: address pool %s isn't routable, and the platform gives a subnet a gateway only from a routable pool; set %s to one", accAddressPool, realAddressPool))
	}
}

// needsKeyReads skips the test on a real API when the run's credential can't
// read the project's SSH key credentials. The provider then refuses, by
// design, an apply that sets keys on an imported resource, since it can't
// check them. An organization's service account can't: the platform passes
// only compute roles from an organization down to its projects.
func needsKeyReads(t *testing.T) {
	t.Helper()
	if !realAPI {
		return
	}
	status, _, err := readFake("/v1/regions/" + accRegion + "/projects/" + accProject + "/credentials/acc-probe")
	if err != nil {
		t.Fatal(err)
	}
	if status == http.StatusForbidden {
		skipTest(t, "credential gap: the run's credential can't read the project's SSH key credentials (403); run it with one that holds credentials.metadata.read in the project, such as the project's service account")
	}
}

// fakeOnly skips the test in a real-API run, with the reason it needs the
// fake.
func fakeOnly(t *testing.T, reason string) {
	t.Helper()
	if realAPI {
		skipTest(t, "fake only: "+reason)
	}
}

// fakeMarkers are the strings a configuration or import id carries only to
// steer the fake, and what each asks of it. A real API ignores them, so a
// test that sends one asserts something a real API won't do.
var fakeMarkers = []struct{ marker, means string }{
	{"fake-", "a display name or id that makes the fake inject a fault or delay"},
	{"churns", "an id that makes the fake change a value on every read"},
	{"no-subnets", "an id that makes the fake build a VPC with no subnets"},
	{"on-ufo", "an id that puts the fake's VPC on the ufo fabric backend"},
	{"us-texas-1", "the fake's seeded region"},
	{"us-elsewhere-1", "a region only the fake's tests name"},
	{"eu-west-1", "a region only the fake's tests name"},
	{"gpu-inference", "a cluster type the fake seeds"},
	{"cpu-general", "a cluster type the fake seeds"},
	{"gpu-chain", "a cluster type the fake seeds"},
	{"gpu-minlower", "a cluster type the fake seeds"},
	{"gpu-minraise", "a cluster type the fake seeds"},
	{"gpu-poolgrow", "a cluster type the fake seeds"},
	{"gpu-poolgrow-skip", "a cluster type the fake seeds"},
	{"gpu-preview", "a cluster type the fake seeds"},
	{"gpu-single", "a cluster type the fake seeds"},
	{"11111111-1111-1111-1111-111111111111", "a cluster type version the fake seeds"},
	{"22222222-2222-2222-2222-222222222222", "a cluster type version the fake seeds"},
	{"33333333-3333-3333-3333-333333333333", "a cluster type version the fake seeds"},
	{"44444444-4444-4444-4444-444444444444", "a cluster type version the fake seeds"},
	{"55555555-5555-5555-5555-555555555555", "a cluster type version the fake seeds"},
	{"66666666-6666-6666-6666-666666666666", "a cluster type version the fake seeds"},
	{"vpc-inference", "a VPC the fake seeds"},
	{controlPlaneMarker, "a node pool only the fake's cluster types have; set " + realControlPlanePool},
	{"fake.invalid", "the host the fake gives a cluster's API server"},
	{"/projects/other", "a project the fake seeds"},
	{"org-demo", "the fake's seeded organization; set " + realOrganization},
	{"address-pools/tenant", "the fake's seeded address pool; set " + realAddressPool},
	{"address-pools/cluster-local", "an address pool the fake seeds"},
	{"/projects/example", "a project the fake seeds"},
	{"vpc-acc-", "a VPC named after its cluster, as the fake names one and a real API doesn't"},
}

// fakeMarkerIn returns the first fake marker in s, and what it asks of the
// fake, or "" when there's none.
func fakeMarkerIn(s string) (string, string) {
	for _, m := range fakeMarkers {
		if m.marker == controlPlaneMarker && realOr(realControlPlanePool, "") == "control-plane" {
			continue
		}
		region := m.marker == "us-texas-1" || m.marker == "us-elsewhere-1" || m.marker == "eu-west-1"
		if region && (m.marker == realOr(provider.EnvVar("REGION"), "") || m.marker == realOr(realOtherRegion, "")) {
			continue
		}
		if region && !containsRegionIdentifier(s, m.marker) {
			continue
		}
		if region || strings.Contains(s, m.marker) {
			return m.marker, m.means
		}
	}
	return "", ""
}

func containsRegionIdentifier(s, region string) bool {
	pattern := `(^|[^A-Za-z0-9-])` + regexp.QuoteMeta(region) + `($|[^A-Za-z0-9-])`
	return regexp.MustCompile(pattern).MatchString(s)
}

// skipOnFakeMarker skips the test in a real-API run when s, the thing it's
// about to send, carries a fake marker or a type the landscape can't serve.
// what says which thing it is, for the reason.
func skipOnFakeMarker(t *testing.T, realMode bool, what, s string) {
	t.Helper()
	if !realMode {
		return
	}
	if m, means := fakeMarkerIn(s); m != "" {
		skipTest(t, fmt.Sprintf("fake only: %s sends %q, %s", what, m, means))
	}
	for typ, gap := range gapTypes {
		if strings.Contains(s, `"`+typ+`"`) {
			skipTest(t, fmt.Sprintf("landscape gap %s: %s uses %s", gap, what, typ))
		}
	}
}

// accTest is resource.Test, skipped in a real-API run when a step sends a
// fake marker or needs what the landscape can't do.
func accTest(t *testing.T, tc resource.TestCase) {
	t.Helper()
	for i, step := range tc.Steps {
		what := fmt.Sprintf("step %d", i+1)
		skipOnFakeMarker(t, realAPI, what, step.Config)
		skipOnFakeMarker(t, realAPI, what+"'s import id", step.ImportStateId+" "+step.ImportStateIdPrefix)
	}
	resource.Test(t, tc)
}

// runReal runs the suite against the real API the environment names. Gate S4
// still searches the TRACE log, for the real client secret. The request
// visibility audit doesn't run: it reads the fake's request log.
func runReal(m *testing.M) (int, error) {
	if strings.HasPrefix(os.Getenv("REAL_API_KUBE_CONTEXT"), "kind-") {
		restoreCtx, cancel := context.WithTimeout(context.Background(), kindWorkerResumeTimeout)
		restored, restoreErr := restoreKindWorkflowWorker(restoreCtx, os.Getenv("REAL_API_KUBE_CONTEXT"), endpoint, os.Getenv("KIND_NAMESPACE"), runKindKubectl)
		cancel()
		if restoreErr != nil {
			return 0, fmt.Errorf("restore the kind workflow worker before the run: %w", restoreErr)
		}
		if restored {
			fmt.Fprintln(os.Stderr, "acceptance: restored the kind workflow worker to the chart's one replica")
		}
	}
	scratch, err := os.MkdirTemp("", "k0rdent-acc-")
	if err != nil {
		return 0, fmt.Errorf("making a scratch directory: %w", err)
	}
	keep := os.Getenv("ACC_REAL_KEEP_LOG") != ""
	if !keep {
		defer func() { _ = os.RemoveAll(scratch) }()
	}
	pipelineScratch = scratch
	// Two rows a page, as against the fake, so a handful of objects is more
	// than one page of the real API's lists too.
	provider.OffsetPageLimit = 2
	logPath, err := setUpTerraform(scratch)
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(os.Stderr, "acceptance: real API at %s, region %s, project %s, cluster type %s\n",
		endpoint, accRegion, accProject, accClusterType)
	code := runWithCLIProvider(m)
	if keep {
		fmt.Fprintln(os.Stderr, "acceptance: the TRACE log is kept at", logPath)
	}
	if realCredentialGateFailed(logPath) {
		return 1, nil
	}
	fmt.Fprintln(os.Stderr, "acceptance: the request visibility audit reads the fake's log, so it did not run")
	return code, nil
}

func TestConfiguredRegionsAreNotFakeMarkers(t *testing.T) {
	t.Setenv(realConfirm, "configured")
	t.Setenv(provider.EnvVar("REGION"), "us-texas-1")
	t.Setenv(realOtherRegion, "eu-west-1")
	for _, configured := range []string{"region = \"us-texas-1\"", "region = \"eu-west-1\""} {
		if marker, _ := fakeMarkerIn(configured); marker != "" {
			t.Errorf("configured real region produced fake marker %q", marker)
		}
	}
	if marker, _ := fakeMarkerIn(`region = "us-elsewhere-1"`); marker != "us-elsewhere-1" {
		t.Errorf("unconfigured region marker = %q, want us-elsewhere-1", marker)
	}
}

func TestConfiguredRegionWithSharedPrefix(t *testing.T) {
	t.Setenv(provider.EnvVar("REGION"), "eu-west-10")
	t.Setenv(realOtherRegion, "")
	for _, configured := range []string{
		`region = "eu-west-10"`,
		`/v1/regions/eu-west-10/projects/demo/compute/clusters`,
	} {
		if marker, _ := fakeMarkerIn(configured); marker != "" {
			t.Errorf("configured region in %q found fake marker %q", configured, marker)
		}
	}
	if marker, _ := fakeMarkerIn(`/v1/regions/eu-west-1/projects/demo`); marker != "eu-west-1" {
		t.Errorf("unconfigured scoped region marker = %q, want eu-west-1", marker)
	}
}

func TestRawCLICredentialGate(t *testing.T) {
	oldReal := realAPI
	realAPI = true
	t.Cleanup(func() { realAPI = oldReal })
	rawTerraformCommands.Store(0)
	realCredentialLogPaths.Clear()
	t.Cleanup(realCredentialLogPaths.Clear)

	dir := t.TempDir()
	stub := filepath.Join(dir, "terraform")
	environment := filepath.Join(dir, "environment")
	body := "#!/bin/sh\nprintf 'TF_LOG=%s\\nTF_LOG_PATH=%s\\n' \"$TF_LOG\" \"$TF_LOG_PATH\" > \"$RAW_CLI_ENVIRONMENT\"\n"
	if err := os.WriteFile(stub, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RAW_CLI_ENVIRONMENT", environment)
	logPath := filepath.Join(dir, "trace.log")
	t.Setenv("TF_ACC_LOG_PATH", logPath)
	c := &cliRun{t: t, terraform: stub, dir: dir}
	if out, err := c.command("version").CombinedOutput(); err != nil {
		t.Fatalf("stub Terraform failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(environment)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"TF_LOG=TRACE", "TF_LOG_PATH=" + logPath} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("raw CLI environment doesn't contain %q: %s", want, raw)
		}
	}
	if got := rawTerraformCommands.Load(); got != 1 {
		t.Fatalf("executed raw Terraform commands = %d, want 1", got)
	}
	err = checkRealCredentialGate(logPath)
	if errors.Is(err, errNothingSearched) {
		t.Errorf("executed raw command with no log was classified as no tests run: %v", err)
	}
	if !errors.Is(err, errRawCommandTraceMissing) {
		t.Errorf("executed raw command with no log produced %v, want %v", err, errRawCommandTraceMissing)
	}
	if !realCredentialGateFailed(logPath) {
		t.Error("executed raw command with no log returned a passing verdict")
	}

	override := filepath.Join(dir, "caller-trace.log")
	c.env = []string{"TF_LOG_PATH=" + override}
	cmd := c.command("version")
	if got := getenv(cmd.Env, "TF_LOG_PATH"); got != override {
		t.Fatalf("caller-specific log path = %q, want %q", got, override)
	}
	if err := os.WriteFile(override, []byte("clean caller trace\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("clean suite trace\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkRealCredentialGate(logPath); err != nil {
		t.Errorf("gate didn't search the caller-specific trace: %v", err)
	}
}

func TestRawCLICredentialGateRefusesDeletedRecordedTrace(t *testing.T) {
	t.Parallel()
	realCredentialLogPaths.Clear()
	t.Cleanup(realCredentialLogPaths.Clear)
	dir := t.TempDir()
	suiteLog := filepath.Join(dir, "suite.log")
	if err := os.WriteFile(suiteLog, []byte("clean suite trace\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(dir, "caller.log")
	if err := os.WriteFile(trace, []byte("Authorization: Bearer planted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recordRealCommandLog(t, []string{"TF_LOG_PATH=" + trace})
	if err := os.Remove(trace); err != nil {
		t.Fatal(err)
	}
	if err := checkRealCredentialGate(suiteLog); err == nil {
		t.Fatal("a clean suite log hid a recorded caller trace deleted before the suite gate")
	}
	if err := os.WriteFile(trace, []byte("cleaned up caller trace\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecordedRealCommandLogRejectsBearer(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "caller.log")
	if err := os.WriteFile(path, []byte("Authorization: Bearer planted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := checkRecordedRealCommandLog(path)
	if err == nil || !strings.Contains(err.Error(), "Authorization header") {
		t.Fatalf("a planted bearer header in a recorded trace produced %v", err)
	}
}

func recordRealCommandLog(t *testing.T, env []string) {
	t.Helper()
	path := getenv(env, "TF_LOG_PATH")
	if path == "" {
		return
	}
	realCredentialLogPaths.Store(path, struct{}{})
	if path == os.Getenv("TF_ACC_LOG_PATH") {
		return
	}
	key := struct {
		t    *testing.T
		path string
	}{t, path}
	if _, loaded := realCredentialLogCleanups.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	t.Cleanup(func() {
		realCredentialLogCleanups.Delete(key)
		realCredentialLogPaths.Delete(path)
		if err := checkRecordedRealCommandLog(path); err != nil {
			t.Errorf("caller-specific Terraform trace failed gate S4: %v", err)
		}
	})
}

func checkRecordedRealCommandLog(path string) error {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", errRawCommandTraceMissing, path)
		}
		return fmt.Errorf("could not stat the recorded Terraform trace at %s: %w", path, err)
	}
	return assertNoSecretInLog(path)
}

func checkRealCredentialGate(logPath string) error {
	paths := []string{logPath}
	var recordedErr error
	realCredentialLogPaths.Range(func(path, _ any) bool {
		recordedPath, ok := path.(string)
		if !ok {
			recordedErr = fmt.Errorf("recorded command log path is not a string: %v", path)
			return false
		}
		if err := checkRecordedRealCommandLog(recordedPath); err != nil {
			recordedErr = err
			return false
		}
		paths = append(paths, recordedPath)
		return true
	})
	if recordedErr != nil {
		return recordedErr
	}
	err := assertNoSecretInLog(paths...)
	if errors.Is(err, errNothingSearched) && rawTerraformCommands.Load() > 0 {
		return errRawCommandTraceMissing
	}
	return err
}

func realCredentialGateFailed(logPath string) bool {
	switch gateErr := checkRealCredentialGate(logPath); {
	case gateErr == nil:
		return false
	case errors.Is(gateErr, errNothingSearched):
		fmt.Fprintln(os.Stderr, "acceptance: gate S4 had nothing to search, no acceptance test ran")
		return false
	default:
		fmt.Fprintln(os.Stderr, "acceptance:", gateErr)
		return true
	}
}

// realToken is the bearer the harness reads and changes the real API with.
// The API allows a credential ten mints a minute, and the provider spends
// one per Terraform command, so the harness mints once and keeps the token
// until shortly before it expires.
var realToken struct {
	value   string
	expires time.Time
}

var realTokenGate = make(chan struct{}, 1)

// mintRealToken returns the harness's token, minting one when there's none
// or it's about to expire.

func mintRealTokenContext(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case realTokenGate <- struct{}{}:
		defer func() { <-realTokenGate }()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if realToken.value != "" && time.Now().Before(realToken.expires) {
		return realToken.value, nil
	}
	grant, err := realHarnessGrant()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(grant)
	if err != nil {
		return "", err
	}
	return requestRealToken(ctx, payload)
}

func realHarnessGrant() (map[string]string, error) {
	id, secret := os.Getenv(provider.EnvVar("CLIENT_ID")), os.Getenv(provider.EnvVar("CLIENT_SECRET"))
	if key := os.Getenv(provider.EnvVar("API_KEY")); key != "" {
		if id != "" || secret != "" {
			return nil, errors.New("the harness refuses both an API key and a service account")
		}
		return map[string]string{"grant_type": "api_key", "api_key": key}, nil
	}
	if id == "" || secret == "" {
		return nil, errors.New("the harness needs both service account fields")
	}
	return map[string]string{"grant_type": "client_credentials", "client_id": id, "client_secret": secret}, nil
}

func requestRealToken(ctx context.Context, payload []byte) (string, error) {
	// The provider's own mints share the credential's ten a minute, so a
	// 429 here is the suite's load, not a fault: wait it out, as the
	// provider does.
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1/regions/global/auth/token", bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		client := hardwareMintClient(harnessHTTP)
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt == 10 {
			return cacheRealToken(resp)
		}
		_ = resp.Body.Close()
		wait := 10 * time.Second
		if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s > 0 {
			wait = time.Duration(s) * time.Second
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
}

func cacheRealToken(resp *http.Response) (string, error) {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", &unexpectedAnswer{request: "the token request", status: resp.StatusCode, want: []int{http.StatusOK}}
	}
	var minted struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&minted); err != nil {
		return "", err
	}
	if minted.AccessToken == "" || minted.ExpiresIn <= 0 {
		return "", errors.New("the token request answered no token or no lifetime")
	}
	// A minute's margin, so a token isn't sent just as it lapses.
	realToken.value = minted.AccessToken
	realToken.expires = time.Now().Add(time.Duration(minted.ExpiresIn)*time.Second - time.Minute)
	return realToken.value, nil
}

// webhooksPath is the collection a real API serves subscriptions from. It
// serves no subscription by id, so readReal finds one in the list.
const webhooksPath = "/v1/regions/global/notifications/webhooks"

// readReal is readFakeStore in a real-API run: a GET of path with the
// harness's token, or for a webhook subscription, which the API serves no
// GET for, its entry in the list, and a 404 when the list has none.
func readReal(path string) (int, []byte, error) {
	id, isWebhook := strings.CutPrefix(path, webhooksPath+"/")
	if !isWebhook || strings.Contains(id, "/") {
		return readFake(path)
	}
	status, body, err := readFake(webhooksPath)
	if err != nil || status != http.StatusOK {
		return status, body, err
	}
	var list map[string]json.RawMessage
	if err := json.Unmarshal(body, &list); err != nil {
		return 0, nil, fmt.Errorf("listing webhook subscriptions: %w", err)
	}
	for _, raw := range list {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			continue
		}
		for _, item := range items {
			var got struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(item, &got) == nil && got.ID == id {
				return http.StatusOK, item, nil
			}
		}
	}
	return http.StatusNotFound, nil, nil
}

// hardwareMintClient applies the release schedule to the harness client.
func hardwareMintClient(client *http.Client) http.Client {
	paced := *client
	paced.Transport = k0rdent.PaceHardwareMints(paced.Transport, os.Getenv)
	return paced
}
