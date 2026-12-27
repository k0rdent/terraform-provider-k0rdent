package acceptance

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

type pipelineRun struct {
	client *http.Client
	timing pipelineTiming
	*cliRun
	name           string
	token          string
	path           string
	mintToken      func(context.Context) (string, error)
	deleteInterval time.Duration
	backend        *pipelineStateBackend
	mirror         *pipelineProviderMirror
	recorder       *pipelineRecorder
	owned          map[string]bool
	cleanupOnlyUID string
}

type pipelineRequest struct {
	method        string
	path          string
	status        int
	fixture       bool
	responseError string
}

func (r pipelineRequest) String() string {
	if r.responseError != "" {
		return fmt.Sprintf("%s %s -> %s", r.method, r.path, r.responseError)
	}
	if !r.fixture {
		return fmt.Sprintf("%s %s -> %d", r.method, r.path, r.status)
	}
	if r.status == 0 {
		return fmt.Sprintf("%s %s -> dropped by fixture", r.method, r.path)
	}
	return fmt.Sprintf("%s %s -> fixture %d", r.method, r.path, r.status)
}

type pipelineRecorder struct {
	endpoint string
	mu       sync.Mutex
	rows     []pipelineRequest
	// refusedSeeds counts the fixture's own creates the quota refused, which
	// made no cluster and aren't the provider's.
	refusedSeeds   int
	requestFixture *pipelineRequest
	pair           *pipelineReadPair
	responseGate   *pipelineResponseGate
	responseEdit   func(*http.Response) error
	firstCreate    *pipelineCreateRewrite
}

// pipelineReadPair is two reads of a path at the same time. The first is held
// until the second has come. If its caller gives up before that, the next read is
// the first one again.
type pipelineReadPair struct {
	path  string
	first *http.Request // The read that's held, if there is one.
	both  chan struct{}
	limit time.Duration
}

// pairReads pairs the next two reads of path. The function it returns fails the
// test if they didn't come at the same time.
func (r *pipelineRecorder) pairReads(t *testing.T, path string) (paired func()) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	pair := &pipelineReadPair{path: path, both: make(chan struct{}), limit: 10 * time.Second}
	r.pair = pair
	return func() {
		t.Helper()
		select {
		case <-pair.both:
		default:
			t.Errorf("%s had no two reads at the same time", path)
		}
	}
}

func (r *pipelineRecorder) waitForPair(req *http.Request) {
	r.mu.Lock()
	pair := r.pair
	if pair == nil || req.Method != http.MethodGet || req.URL.Path != pair.path {
		r.mu.Unlock()
		return
	}
	if first := pair.first; first != nil && first.Context().Err() == nil {
		r.pair = nil
		close(pair.both)
		r.mu.Unlock()
		return
	}
	pair.first = req
	r.mu.Unlock()
	expired := false
	select {
	case <-pair.both:
		return
	case <-req.Context().Done():
	case <-time.After(pair.limit):
		expired = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if pair.first != req {
		return // Its caller had gone, and another read is held now.
	}
	pair.first = nil
	if expired {
		r.pair = nil // The second read never came, and one that comes later is no pair.
	}
}

// A first read whose caller has gone is no half of a pair, even before the gate
// has noticed.
func TestPairedReadsAreBothAlive(t *testing.T) {
	t.Parallel()
	gone, stop := context.WithCancel(t.Context())
	stop()
	read := httptest.NewRequestWithContext(gone, http.MethodGet, "/one", nil)
	pair := &pipelineReadPair{path: "/one", first: read, both: make(chan struct{}), limit: time.Minute}
	(&pipelineRecorder{pair: pair}).waitForPair(read.WithContext(gone))
	select {
	case <-pair.both:
		t.Error("a read that was given up counts as half of a pair")
	default:
	}
}

// Two reads that follow each other are no pair.
func TestPairedReadsOverlap(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		limit  time.Duration
		cancel bool // The first read's caller gives up.
		want   bool
	}{
		"at the same time": {limit: time.Minute, want: true},
		"given up":         {limit: time.Minute, cancel: true},
		"timed out":        {limit: time.Millisecond},
	} {
		pair := &pipelineReadPair{path: "/one", both: make(chan struct{}), limit: tc.limit}
		r := &pipelineRecorder{pair: pair}
		ctx, cancel := context.WithCancel(t.Context())
		read := httptest.NewRequestWithContext(ctx, http.MethodGet, "/one", nil)
		first := make(chan struct{})
		go func() {
			defer close(first)
			r.waitForPair(read)
		}()
		if tc.cancel {
			cancel()
		}
		if !tc.want {
			<-first
		} else if !testwait.Within(t.Context(), time.Minute, time.Millisecond, func(context.Context) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return pair.first != nil
		}) {
			t.Fatal("the first read isn't held")
		}
		// The second caller gives up at once, so it isn't held as a new first one.
		gone, stop := context.WithCancel(t.Context())
		stop()
		r.waitForPair(read.WithContext(gone))
		overlapped := false
		select {
		case <-pair.both:
			overlapped = true
		default:
		}
		if cancel(); overlapped != tc.want {
			t.Errorf("%s: the two reads count as a pair: %t, want %t", name, overlapped, tc.want)
		}
		<-first
	}
}

type pipelineResponseGate struct {
	after string
	// skip lets that many matching answers through first. An empty method
	// matches all of them.
	skip     int
	method   string
	path     string
	uid      string
	accepted chan struct{}
	release  chan struct{}
}

func newPipelineRecorder(t *testing.T, upstreamURL string) *pipelineRecorder {
	t.Helper()
	upstream, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	recorder := &pipelineRecorder{}
	proxy := &httputil.ReverseProxy{
		Rewrite:        func(req *httputil.ProxyRequest) { req.SetURL(upstream) },
		ModifyResponse: recorder.recordResponse,
		ErrorHandler:   recorder.recordProxyError,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !pipelineRecorderClient(req) {
			http.Error(w, "the pipeline recorder serves only its own loopback host and doesn't serve browsers", http.StatusForbidden)
			return
		}
		req = recorder.recordIncoming(req)
		recorder.waitForPair(req)
		if fixture := recorder.takeFixture(req); fixture != nil {
			fixture.answer(w)
			return
		}
		if err := recorder.rewriteCreate(req); err != nil {
			recorder.recordHandlerStatus(req, http.StatusBadRequest)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)
	recorder.endpoint = server.URL
	return recorder
}

// interceptWrite answers once, before forwarding a matching method and path.
// Status zero means the recorder drops the connection without an HTTP answer.
func (r *pipelineRecorder) interceptWrite(t *testing.T, method, path string, status int) func() {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.requestFixture != nil {
		t.Fatal("a request fixture is already armed")
	}
	fixture := &pipelineRequest{method: method, path: path, status: status, fixture: true}
	r.requestFixture = fixture
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.requestFixture == fixture {
			r.requestFixture = nil
		}
	}
}

type pipelineRequestRowKey struct{}

func (r *pipelineRecorder) recordIncoming(req *http.Request) *http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, pipelineRequest{method: req.Method, path: req.URL.Path})
	return req.WithContext(context.WithValue(req.Context(), pipelineRequestRowKey{}, len(r.rows)-1))
}

func pipelineRequestRow(req *http.Request) (int, bool) {
	row, ok := req.Context().Value(pipelineRequestRowKey{}).(int)
	return row, ok
}

func (r *pipelineRecorder) recordHandlerStatus(req *http.Request, status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if row, ok := pipelineRequestRow(req); ok {
		r.rows[row].status = status
	}
}

func (r *pipelineRecorder) recordProxyError(w http.ResponseWriter, req *http.Request, err error) {
	r.mu.Lock()
	if row, ok := pipelineRequestRow(req); ok {
		r.rows[row].responseError = err.Error()
	}
	r.mu.Unlock()
	http.Error(w, "pipeline upstream request failed", http.StatusBadGateway)
}

func (r *pipelineRecorder) takeFixture(req *http.Request) *pipelineRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	fixture := r.requestFixture
	if fixture == nil || fixture.method != req.Method || fixture.path != req.URL.Path {
		return nil
	}
	r.requestFixture = nil
	if row, ok := pipelineRequestRow(req); ok {
		r.rows[row] = *fixture
	}
	return fixture
}

func (r pipelineRequest) answer(w http.ResponseWriter) {
	if r.status == 0 {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = conn.Close()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"reason":"UNAVAILABLE","message":"fixture: no answer"}}`, r.status)
}

// holdAcceptedWrite records the platform's answer before signaling the
// runner-loss controller. The provider cannot receive it until release.
func (r *pipelineRecorder) holdAcceptedWrite(t *testing.T, method, path string) *pipelineResponseGate {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.responseGate != nil {
		t.Fatal("an accepted response is already held")
	}
	r.responseGate = &pipelineResponseGate{
		method: method, path: path, accepted: make(chan struct{}), release: make(chan struct{}),
	}
	return r.responseGate
}

// disarmResponseGate drops a gate that no answer opened, so that the commands
// of the cleanup don't wait at it.
func (r *pipelineRecorder) disarmResponseGate() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.responseGate = nil
}

func (r *pipelineRecorder) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.rows)
}

func (r *pipelineRecorder) writesSince(start int) []pipelineRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	var writes []pipelineRequest
	for _, row := range r.rows[start:] {
		if pipelineClusterPath(row.path) && slices.Contains([]string{http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete}, row.method) {
			writes = append(writes, row)
		}
	}
	return writes
}

func (r *pipelineRecorder) createCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, row := range r.rows {
		if row.method == http.MethodPost && pipelineClusterCollection(row.path) {
			count++
		}
	}
	return count
}

// deletedCluster is whether the platform accepted a cluster delete from this
// run, by the provider or by the harness.
func (r *pipelineRecorder) deletedCluster() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.rows, func(row pipelineRequest) bool {
		return row.method == http.MethodDelete && pipelineClusterPath(row.path) && row.status >= 200 && row.status < 300 && !row.fixture
	})
}

func (r *pipelineRecorder) countRefusedSeed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refusedSeeds++
}

func (r *pipelineRecorder) refusedSeedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refusedSeeds
}

func pipelineClusterCollection(path string) bool {
	const suffix = "/compute/clusters"
	return strings.HasSuffix(path, suffix)
}

func pipelineClusterPath(path string) bool {
	const suffix = "/compute/clusters"
	at := strings.LastIndex(path, suffix)
	return at >= 0 && (len(path) == at+len(suffix) || path[at+len(suffix)] == '/')
}

func (r *pipelineRecorder) snapshot() []pipelineRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.rows)
}

func TestPipelineClusterIDLength(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		prefixSize int
		wantError  bool
	}{
		{name: "longest valid saved destroy reuse", prefixSize: 30, wantError: false},
		{name: "old prefix limit", prefixSize: 36, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := strings.Repeat("a", tc.prefixSize) + "-saved-destroy-reuse-" + strings.Repeat("0", 12)
			err := validatePipelineClusterID(name)
			if (err != nil) != tc.wantError {
				t.Errorf("completed cluster ID length %d produced error %v, want error %t", len(name), err, tc.wantError)
			}
		})
	}
}

func validatePipelineClusterID(name string) error {
	if len(name) > 63 {
		return fmt.Errorf("completed pipeline cluster ID %q is %d characters, exceeding the API's 63-character limit", name, len(name))
	}
	return nil
}

func newPipelineRun(t *testing.T, id string, plain bool) *pipelineRun {
	t.Helper()
	return newPipelineRunWithMirror(t, id, plain, &pipelineFastMirror)
}

func newPipelineRunWithMirror(t *testing.T, id string, plain bool, mirror *pipelineProviderMirror) *pipelineRun {
	t.Helper()
	p := preparePipelineRun(t, id, mirror)
	p.writeModule(plain)
	p.init()
	return p
}

func preparePipelineRun(t *testing.T, id string, mirror *pipelineProviderMirror) *pipelineRun {
	t.Helper()
	prefix := realOr("ACC_REAL_PIPELINE_PREFIX", "acc-pipeline")
	if !regexp.MustCompile(`^[a-z][a-z0-9-]{0,35}$`).MatchString(prefix) {
		t.Fatalf("pipeline prefix %q isn't lowercase or is longer than 36 characters", prefix)
	}
	c := newCLIRunWithConfig(t, func() string { return mirror.rc(t) })
	p := &pipelineRun{
		cliRun:  c,
		mirror:  mirror,
		name:    prefix + "-" + id + "-" + pipelineRandomHex(t, 6),
		token:   pipelineRandomHex(t, 32),
		backend: newPipelineStateBackend(t),
		owned:   map[string]bool{},
	}
	if err := validatePipelineClusterID(p.name); err != nil {
		t.Fatal(err)
	}
	p.path = clusterAPIPath(p.name)
	p.backend.attach(c, "/"+p.name)
	c.addEnv(testmatrix.RejectPlannedPrivateTokenEnv, p.token)
	p.recorder = newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
	t.Cleanup(p.cleanup)
	for name, value := range map[string]string{
		"TF_VAR_cluster_id":     p.name,
		"TF_VAR_region":         accRegion,
		"TF_VAR_project":        accProject,
		"TF_VAR_cluster_type":   clusterTypeRef,
		"TF_VAR_display_name":   p.name,
		"TF_VAR_create_token":   p.token,
		"TF_VAR_adopt_only":     "false",
		"TF_VAR_create_timeout": realOr("ACC_REAL_PIPELINE_CREATE_TIMEOUT", "10m"),
		"TF_VAR_node_pool":      pipelineNodePool(t),
	} {
		c.addEnv(name, value)
	}
	p.requireGone()
	return p
}

// newDirectory copies the configuration inputs without carrying over any
// local state or installed plugin. The caller can attach a different backend.
func (p *pipelineRun) newDirectory() *pipelineRun {
	p.t.Helper()
	next := *p
	next.cliRun = newCLIRunWithConfig(p.t, func() string { return p.mirror.rc(p.t) })
	next.env = slices.Clone(p.env)
	next.writeModule(false)
	if next.dir == p.dir {
		p.t.Fatal("a pipeline run reused its previous working directory")
	}
	return &next
}

func (p *pipelineRun) init() {
	p.t.Helper()
	p.expect(0, "init", "-input=false")
	p.requireInstalledProvider()
}

// A stable version lets an unversioned required_providers block select the
// only build in the mirror. Terraform doesn't select a prerelease for it.
const pipelineProviderVersion = "0.2.0"

// Both mirrors live for the package run. Each CLI command launches the
// provider installed for that run, with no reattachment.
var (
	pipelineScratch       string
	pipelineFastMirror    = pipelineProviderMirror{name: "pipeline-mirror", build: buildProviderBinary}
	pipelineReleaseMirror = pipelineProviderMirror{name: "pipeline-release-window-mirror", build: buildPipelineReleaseProvider}
)

type pipelineProviderMirror struct {
	name  string
	build func(string) error
	once  sync.Once
	dir   string
	bin   string
	err   error
}

func (m *pipelineProviderMirror) rc(t *testing.T) string {
	t.Helper()
	host := "registry.terraform.io"
	if underOpenTofu(t) {
		host = openTofuRegistry
	}
	m.once.Do(func() { m.err = m.install(host) })
	if m.err != nil {
		t.Fatalf("building the pipeline provider mirror: %v", m.err)
	}
	t.Logf("selected pipeline provider: %s", m.bin)
	return fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", m.dir)
}

func (m *pipelineProviderMirror) install(host string) error {
	if pipelineScratch == "" {
		return fmt.Errorf("the acceptance package has no scratch directory")
	}
	m.dir = filepath.Join(pipelineScratch, m.name)
	m.bin = filepath.Join(m.dir, host, provider.RegistryNamespace, provider.ProviderTypeName,
		pipelineProviderVersion, runtime.GOOS+"_"+runtime.GOARCH,
		"terraform-provider-"+provider.ProviderTypeName+"_v"+pipelineProviderVersion)
	if err := os.MkdirAll(filepath.Dir(m.bin), 0o700); err != nil {
		return err
	}
	return m.build(m.bin)
}

func buildPipelineReleaseProvider(bin string) error {
	// Omit the acceptance link override and use the same window as a release.
	if out, err := exec.Command("go", "build", "-tags=testmatrix", "-o", bin, "../..").CombinedOutput(); err != nil {
		return fmt.Errorf("building the release-window provider: %w: %s", err, out)
	}
	return nil
}

// requireInstalledProvider proves init used the mirror rather than a
// development override: the lock file names the provider and its binary is in
// the working directory's installed provider tree.
func (p *pipelineRun) requireInstalledProvider() {
	p.t.Helper()
	lock, err := os.ReadFile(filepath.Join(p.dir, ".terraform.lock.hcl"))
	if err != nil {
		p.t.Fatalf("reading the lock file written by init: %v", err)
	}
	if !bytes.Contains(lock, []byte(providerAddress(p.t))) {
		p.t.Fatalf("the lock file doesn't name %s:\n%s", providerAddress(p.t), lock)
	}
	pattern := filepath.Join(p.dir, ".terraform", "providers", providerAddress(p.t), pipelineProviderVersion,
		runtime.GOOS+"_"+runtime.GOARCH, "terraform-provider-"+provider.ProviderTypeName+"*")
	installed, err := filepath.Glob(pattern)
	if err != nil || len(installed) != 1 {
		p.t.Fatalf("init installed %d provider binaries at %s, want one: %v", len(installed), pattern, err)
	}
}

func pipelineNodePool(t *testing.T) string {
	t.Helper()
	if configured := realOr("ACC_REAL_PIPELINE_NODE_POOL", ""); configured != "" {
		var pools map[string]map[string]any
		if json.Unmarshal([]byte(configured), &pools) != nil || len(pools) == 0 {
			t.Fatalf("ACC_REAL_PIPELINE_NODE_POOL isn't a nonempty JSON object: %q", configured)
		}
		return configured
	}
	pools := map[string]map[string]int{accWorkerPool: {"node_count": 2}}
	if realAPI {
		pools[accWorkerPool]["node_count"] = 0
	} else {
		pools[accControlPlanePool] = map[string]int{"node_count": 1}
	}
	return string(mustJSON(t, pools))
}

func (p *pipelineRun) writeModule(plain bool, extra ...string) {
	p.t.Helper()
	config := pipelineModuleConfig(plain) + strings.Join(extra, "\n")
	writeFile(p.t, filepath.Join(p.dir, "main.tf"), config)
}

func pipelineModuleConfig(plain bool) string {
	config := strings.Replace(adoptOnlyConfig(), "terraform {", "terraform {\n  backend \"http\" {}\n", 1)
	config = strings.Replace(config, strconv.Quote(clusterTypeRef), "var.cluster_type", 1)
	config = strings.Replace(config, `"acceptance"`, "var.display_name", 1)
	poolStart := strings.Index(config, "  node_pool = {")
	poolEnd := strings.Index(config[poolStart:], "\n  }\n  timeouts {")
	config = config[:poolStart] + "  node_pool         = var.node_pool\n" + config[poolStart+poolEnd+5:]
	config = strings.Replace(config, `create = "3h"`, "create = var.create_timeout", 1)
	if plain {
		begin := strings.Index(config, "data "+strconv.Quote(clusterType+"s"))
		end := strings.Index(config[begin:], "resource "+strconv.Quote(clusterType))
		config = config[:begin] + config[begin+end:]
		config = strings.Replace(config, "  for_each          = local.adoptees\n", "", 1)
		for old, replacement := range map[string]string{
			"each.key":           "var.cluster_id",
			"each.value.region":  "var.region",
			"each.value.project": "var.project",
		} {
			config = strings.ReplaceAll(config, old, replacement)
		}
	}
	return config + `
variable "cluster_type" { type = string }
variable "display_name" { type = string }
variable "node_pool" { type = map(object({ node_count = number })) }
variable "create_timeout" { type = string }
`
}

func pipelineMovedBlock(name string) string {
	return testutil.AdoptOnlyMovedBlock(clusterType, name)
}

type pipelineManualRecoveryPattern struct{ pattern *regexp.Regexp }

func (p pipelineManualRecoveryPattern) MatchString(out string) bool {
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	return p.pattern.MatchString(flat)
}

var pipelineManualRecovery = pipelineManualRecoveryPattern{regexp.MustCompile(
	`(?i)\bterraform (?:untaint|force-unlock|import|state (?:rm|mv|push|replace-provider))\b|-replace\b|\ballow_replace\b`)}

func TestPipelineManualRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		out  string
		want bool
	}{
		{name: "force unlock", out: "Run terraform force-unlock LOCK_ID", want: true},
		{name: "wrapped untaint", out: "│ terraform\n│ untaint k0rdent_kubernetes_cluster.test", want: true},
		{name: "no recovery advice", out: "Apply complete! Resources: 1 added, 0 changed, 0 destroyed.", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pipelineManualRecovery.MatchString(tc.out); got != tc.want {
				t.Errorf("manual recovery match = %t, want %t for %q", got, tc.want, tc.out)
			}
		})
	}
}

func (p *pipelineRun) expect(want int, args ...string) string {
	p.t.Helper()
	checkLock := p.backend != nil && (args[0] == "plan" || args[0] == "apply")
	var start int
	if checkLock {
		start = len(p.backend.methodLog("/" + p.name))
	}
	out, code := p.runUnthrottled(func() {}, args...)
	if code != want {
		p.t.Fatalf("terraform %v exited %d, want %d:\n%s", args, code, want, out)
	}
	if checkLock {
		methods := p.backend.methodLog("/" + p.name)[start:]
		if !lockedStateAccess(methods) {
			p.t.Fatalf("%s did not lock state for %v: %v", args[0], args, methods)
		}
		p.t.Logf("HTTP backend for %v: %v", args, methods)
	}
	if args[0] == "show" || args[0] == "state" && len(args) > 1 && args[1] == "pull" {
		p.t.Logf("terraform %v", args)
	} else {
		p.t.Logf("terraform %v\n%s", args, out)
	}
	return out
}

func (p *pipelineRun) plan(label string, want int, args ...string) (string, *tfjson.Plan) {
	p.t.Helper()
	planArgs := append([]string{"plan", "-input=false", "-out=" + label + ".tfplan"}, args...)
	out := p.expect(want, planArgs...)
	p.requireNoManualRecovery("plan "+label, out)
	if want == 1 {
		return out, nil
	}
	return out, p.readSavedPlan(label)
}

func (p *pipelineRun) readSavedPlan(label string) *tfjson.Plan {
	p.t.Helper()
	rendered := p.expect(0, "show", "-json", label+".tfplan")
	if strings.Contains(rendered, p.token) {
		p.t.Fatalf("the create token reached saved plan %s", label)
	}
	var plan tfjson.Plan
	if err := json.Unmarshal([]byte(rendered), &plan); err != nil {
		p.t.Fatalf("saved plan %s isn't JSON: %v", label, err)
	}
	return &plan
}

func (p *pipelineRun) apply(label string) string {
	p.t.Helper()
	return p.applyExpect(label, 0)
}

func (p *pipelineRun) applySavedPlanUnthrottled(label string, checks ...func(*tfjson.Plan)) (string, int) {
	p.t.Helper()
	return p.runUnthrottled(func() {
		_, plan := p.plan(label, 0)
		for _, check := range checks {
			check(plan)
		}
	}, "apply", "-input=false", label+".tfplan")
}

func (p *pipelineRun) applyExpect(label string, want int) string {
	p.t.Helper()
	out := p.expect(want, "apply", "-input=false", label+".tfplan")
	p.requireNoManualRecovery("apply "+label, out)
	return out
}

func (p *pipelineRun) requireNoManualRecovery(step, out string) {
	p.t.Helper()
	if pipelineManualRecovery.MatchString(out) {
		p.t.Fatalf("%s advised manual recovery:\n%s", step, out)
	}
}

func pipelineManagedChanges(plan *tfjson.Plan) []*tfjson.ResourceChange {
	var managed []*tfjson.ResourceChange
	for _, change := range plan.ResourceChanges {
		if change.Mode == tfjson.ManagedResourceMode {
			managed = append(managed, change)
		}
	}
	return managed
}

func pipelineActions(plan *tfjson.Plan) []string {
	var actions []string
	for _, change := range pipelineManagedChanges(plan) {
		if !change.Change.Actions.NoOp() {
			actions = append(actions, joinActions(change.Change.Actions))
		}
	}
	return actions
}

func (p *pipelineRun) requireActions(step string, plan *tfjson.Plan, want ...string) {
	p.t.Helper()
	if got := pipelineActions(plan); !slices.Equal(got, want) {
		p.t.Fatalf("%s actions = %v, want %v", step, got, want)
	}
}

type pipelineStateRow struct {
	resourceType string
	name         string
	indexKey     json.RawMessage
	status       string
	attributes   struct {
		UID           string            `json:"uid"`
		State         string            `json:"state"`
		DisplayName   string            `json:"display_name"`
		ReceiptDigest string            `json:"create_receipt_digest"`
		Tags          map[string]string `json:"tags"`
	}
}

func (p *pipelineRun) state() []pipelineStateRow {
	p.t.Helper()
	out := p.expect(0, "state", "pull")
	if strings.Contains(out, p.token) {
		p.t.Fatal("the create token reached Terraform state")
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	var state struct {
		Resources []struct {
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				IndexKey   json.RawMessage `json:"index_key"`
				Status     string          `json:"status"`
				Attributes json.RawMessage `json:"attributes"`
				Private    string          `json:"private"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		p.t.Fatalf("state pull isn't JSON: %v", err)
	}
	var rows []pipelineStateRow
	for _, resource := range state.Resources {
		if resource.Mode != "managed" {
			continue
		}
		for _, instance := range resource.Instances {
			if instance.Private != "" {
				found, err := pipelineStatePrivateToken(instance.Private, p.token)
				if err != nil {
					p.t.Fatalf("checking %s.%s provider-private state: %v", resource.Type, resource.Name, err)
				}
				if found {
					p.t.Fatalf("the create token reached %s.%s provider-private state", resource.Type, resource.Name)
				}
			}
			row := pipelineStateRow{resourceType: resource.Type, name: resource.Name, indexKey: instance.IndexKey, status: instance.Status}
			if err := json.Unmarshal(instance.Attributes, &row.attributes); err != nil {
				p.t.Fatalf("state attributes aren't an object: %v", err)
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func (p *pipelineRun) checkState(uid, lifecycle string, keyed bool) pipelineStateRow {
	p.t.Helper()
	row := p.checkHeldUID(uid, keyed)
	if row.attributes.State != lifecycle {
		p.t.Fatalf("state lifecycle = %q, want %q for UID %s", row.attributes.State, lifecycle, uid)
	}
	return row
}

func (p *pipelineRun) checkHeldUID(uid string, keyed bool) pipelineStateRow {
	p.t.Helper()
	rows := p.state()
	if len(rows) != 1 {
		p.t.Fatalf("managed state rows = %d, want one", len(rows))
	}
	row := rows[0]
	if row.resourceType+"."+row.name != clusterType+".test" {
		p.t.Fatalf("state address = %s.%s, want %s.test", row.resourceType, row.name, clusterType)
	}
	if keyed {
		var key string
		if json.Unmarshal(row.indexKey, &key) != nil || key != p.name {
			p.t.Fatalf("state index key = %s, want %q", row.indexKey, p.name)
		}
	} else if len(row.indexKey) != 0 && string(row.indexKey) != "null" {
		p.t.Fatalf("singleton state index key = %s, want null", row.indexKey)
	}
	if row.status == "tainted" || row.attributes.UID != uid {
		p.t.Fatalf("state = status %q, UID %q, lifecycle %q, want untainted UID %q",
			row.status, row.attributes.UID, row.attributes.State, uid)
	}
	return row
}

func (p *pipelineRun) checkDisplay(uid, display string) *pipelineCluster {
	p.t.Helper()
	if got := p.checkState(uid, "active", true).attributes.DisplayName; got != display {
		p.t.Fatalf("state display name = %q, want %q", got, display)
	}
	row := p.observe()
	if row.UID != uid || row.DisplayName != display {
		p.t.Fatalf("platform UID and display name = %s %q, want %s %q", row.UID, row.DisplayName, uid, display)
	}
	return row
}

func (p *pipelineRun) requireNoManagedState() {
	p.t.Helper()
	if rows := p.state(); len(rows) != 0 {
		p.t.Fatalf("state holds %d managed rows, want none", len(rows))
	}
}

func (p *pipelineRun) create(keyed bool) string {
	p.t.Helper()
	p.plan("create", 0)
	start := time.Now()
	p.apply("create")
	p.timing.create = time.Since(start)
	p.timing.cluster = p.observe()
	uid := p.timing.cluster.UID
	p.owned[uid] = true
	p.checkState(uid, "active", keyed)
	return uid
}

func (p *pipelineRun) adopt() (string, *tfjson.Plan) {
	p.t.Helper()
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	out, plan := p.plan("adopt", 0)
	for _, change := range pipelineManagedChanges(plan) {
		if change.Change.Importing != nil {
			p.t.Fatalf("unexpected import of existing address %s", change.Address)
		}
	}
	actions := pipelineActions(plan)
	if len(actions) > 1 || len(actions) == 1 && actions[0] != "update" {
		p.t.Fatalf("adopt actions = %v, want no-op or one update", actions)
	}
	p.apply("adopt")
	p.requireNoWrites(start, "adoption")
	return out, plan
}

func (p *pipelineRun) requireNoWrites(start int, step string) {
	p.t.Helper()
	if writes := p.recorder.writesSince(start); len(writes) != 0 {
		p.t.Fatalf("%s sent cluster writes: %+v", step, writes)
	}
}

func (p *pipelineRun) requireWrites(start int, step string, want ...pipelineRequest) {
	p.t.Helper()
	got := p.recorder.writesSince(start)
	p.t.Logf("%s: %v", step, got)
	if !slices.Equal(got, want) {
		p.t.Errorf("%s: got %d writes, want %d\ngot:  %v\nwant: %v", step, len(got), len(want), got, want)
	}
}

func (p *pipelineRun) destroy(expected int, uid string) {
	p.t.Helper()
	if len(p.state()) != expected {
		p.t.Fatalf("expected %d managed instances before destroy", expected)
	}
	if expected == 0 {
		p.addEnv("TF_VAR_adopt_only", "false")
		_, plan := p.plan("destroy", 0, "-destroy")
		if changes := pipelineManagedChanges(plan); len(changes) != 0 {
			p.t.Fatalf("absent destroy planned managed changes: %v", changes)
		}
	} else {
		p.planDestroy("destroy", uid)
	}
	start := time.Now()
	p.apply("destroy")
	p.timing.destroy = time.Since(start)
	p.requireNoManagedState()
	p.requireGone()
}

func (p *pipelineRun) planDestroy(label, uid string) {
	p.t.Helper()
	p.addEnv("TF_VAR_adopt_only", "false")
	start := p.recorder.mark()
	_, plan := p.plan(label, 0, "-destroy")
	p.requireNoWrites(start, label+" planning")
	p.requireActions(label, plan, "delete")
	if p.failedKeyedChange(plan).Change.Importing != nil {
		p.t.Fatal("destroy unexpectedly planned an import")
	}
	if uid != "" {
		before, ok := pipelineManagedChanges(plan)[0].Change.Before.(map[string]any)
		if !ok || before["uid"] != uid {
			p.t.Fatalf("%s targets before %v, want UID %s", label, before, uid)
		}
	}
}

func (p *pipelineRun) requireCreates(want int) {
	p.t.Helper()
	if got := p.recorder.createCount() - p.recorder.refusedSeedCount(); got != want {
		p.t.Fatalf("cluster create requests = %d, want %d", got, want)
	}
}

func (p *pipelineRun) verifyBackend() {
	p.t.Helper()
	p.t.Logf("HTTP backend methods: %v", p.backend.methodLog("/"+p.name))
	for _, row := range p.recorder.snapshot() {
		p.t.Logf("API %s", row)
	}
}

type pipelineCluster struct {
	UID         string            `json:"uid"`
	State       string            `json:"state"`
	StateReason string            `json:"stateReason"`
	DisplayName string            `json:"displayName"`
	ClusterType string            `json:"clusterType"`
	Tags        map[string]string `json:"tags"`
	NodePools   []struct {
		ID        string `json:"id"`
		NodeCount int    `json:"nodeCount"`
	} `json:"nodePools"`
	Operation struct {
		ExecutionID string `json:"executionId"`
		Status      string `json:"status"`
		CompletedAt string `json:"completedAt"`
	} `json:"operation"`
}

func (c *pipelineCluster) nodesIn(pool string) int {
	for _, nodePool := range c.NodePools {
		if nodePool.ID == pool {
			return nodePool.NodeCount
		}
	}
	return -1
}

// api sends one request and returns its expected answer. It sends a read
// again through a short outage. It never sends a write twice.
func (p *pipelineRun) api(ctx context.Context, method, path string, payload any, expected ...int) (int, []byte) {
	p.t.Helper()
	if deadline, ok := ctx.Deadline(); ok && time.Now().After(deadline) {
		p.t.Fatalf("no time remains for %s %s", method, path)
	}
	outage := readOutage{logf: p.t.Logf}
	for {
		status, raw, err := p.send(ctx, method, path, payload, expected)
		if err == nil {
			return status, raw
		}
		if method != http.MethodGet {
			p.t.Fatal(err)
		}
		if stop := outage.ride(ctx, method+" "+path, err); stop != nil {
			p.t.Fatal(stop)
		}
	}
}

func (p *pipelineRun) send(ctx context.Context, method, path string, payload any, expected []int) (int, []byte, error) {
	mint := p.mintToken
	if mint == nil {
		mint = pipelineToken
	}
	token, err := mint(ctx)
	if err != nil {
		return 0, nil, err
	}
	var body io.Reader
	if payload != nil {
		encoded, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return 0, nil, marshalErr
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.recorder.endpoint+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := cmp.Or(p.client, harnessHTTP).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, &droppedBody{err}
	}
	if !slices.Contains(expected, resp.StatusCode) {
		return 0, nil, &unexpectedAnswer{request: method + " " + path, status: resp.StatusCode, want: expected, body: raw}
	}
	if method == http.MethodGet && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || object == nil {
			return 0, nil, fmt.Errorf("GET %s answered %d without a JSON object: %s", path, resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, raw, nil
}

func pipelineToken(ctx context.Context) (string, error) {
	if realAPI {
		return mintRealTokenContext(ctx)
	}
	return mintFakeToken()
}

func (p *pipelineRun) read(ctx context.Context) *pipelineCluster {
	p.t.Helper()
	status, raw := p.api(ctx, http.MethodGet, p.path, nil, http.StatusOK, http.StatusNotFound)
	if status == http.StatusNotFound {
		return nil
	}
	var row pipelineCluster
	if err := json.Unmarshal(raw, &row); err != nil {
		p.t.Fatal(err)
	}
	return &row
}

func (p *pipelineRun) observe() *pipelineCluster {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	row := p.read(ctx)
	if row == nil || row.UID == "" {
		p.t.Fatal("the platform returned no cluster UID")
	}
	return row
}

func newPipelineDeletionFixture(t *testing.T, server *httptest.Server) *pipelineRun {
	t.Helper()
	t.Cleanup(server.Close)
	return &pipelineRun{
		cliRun:         &cliRun{t: t},
		name:           "fixture",
		path:           "/fixture",
		mintToken:      func(context.Context) (string, error) { return "fixture-token", nil },
		deleteInterval: time.Second,
		recorder:       newPipelineRecorder(t, server.URL),
	}
}

func TestPipelineRequireGoneWaitsFor404(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			if _, err := io.WriteString(w, `{"uid":"fixture","state":"deleted"}`); err != nil {
				t.Error(err)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	p := newPipelineDeletionFixture(t, server)
	p.requireGone()
	if got := calls.Load(); got != 2 {
		t.Errorf("absence check GET count = %d, want a deleted tombstone followed by 404", got)
	}
}

func TestPipelineWaitGoneRejectsTombstoneOnly(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"uid":"fixture","state":"deleted"}`); err != nil {
			t.Error(err)
		}
	}))
	p := newPipelineDeletionFixture(t, server)
	// Expire the wait after decoding the tombstone. A short deadline can
	// abort the very first GET on a busy runner and never test this branch.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := p.waitGoneReading(ctx, func(ctx context.Context) *pipelineCluster {
		row := p.read(ctx)
		cancel()
		return row
	})
	if err == nil || !strings.Contains(err.Error(), "want 404") {
		t.Errorf("tombstone-only absence error = %v, want a 404 requirement", err)
	}
}

func TestPipelineCleanupWaitsThroughTombstoneWithoutWrite(t *testing.T) {
	t.Parallel()
	var gets, deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodDelete {
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if gets.Add(1) == 1 {
			if _, err := io.WriteString(w, `{"uid":"fixture","state":"deleted"}`); err != nil {
				t.Error(err)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	p := newPipelineDeletionFixture(t, server)

	p.removeCleanupUID(t.Context(), "fixture")
	if got := deletes.Load(); got != 0 {
		t.Errorf("cleanup sent %d DELETE requests after a deleted tombstone, want 0", got)
	}
	if got := gets.Load(); got != 2 {
		t.Errorf("cleanup GET count = %d, want a deleted tombstone followed by 404", got)
	}
}

func (p *pipelineRun) deletePollInterval() time.Duration {
	if p.deleteInterval != 0 {
		return p.deleteInterval
	}
	if realAPI {
		return time.Second
	}
	return 20 * time.Millisecond
}

func (p *pipelineRun) waitGone(ctx context.Context) error {
	p.t.Helper()
	return p.waitGoneReading(ctx, p.read)
}

func (p *pipelineRun) waitGoneReading(ctx context.Context, read func(context.Context) *pipelineCluster) error {
	p.t.Helper()
	pause := p.deletePollInterval()
	for {
		row := read(ctx)
		if row == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the platform still has cluster %s with UID %s in state %q, want 404: %w", p.name, row.UID, row.State, ctx.Err())
		case <-time.After(pause):
		}
	}
}

func (p *pipelineRun) requireGone() {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := p.waitGone(ctx); err != nil {
		p.t.Fatal(err)
	}
}

// seed creates an owned fixture outside Terraform. Its requests cross the
// same recorder as the provider, so fixture creates are visible to the case.
func (p *pipelineRun) seed(token string) string {
	p.t.Helper()
	return p.seedInState(token, p.name, "active")
}

func (p *pipelineRun) seedInState(token, display, state string) string {
	p.t.Helper()
	var configured map[string]struct {
		NodeCount int `json:"node_count"`
	}
	if err := json.Unmarshal([]byte(pipelineNodePool(p.t)), &configured); err != nil {
		p.t.Fatal(err)
	}
	pools := make([]map[string]any, 0, len(configured))
	for name, pool := range configured {
		pools = append(pools, map[string]any{"id": name, "nodeCount": pool.NodeCount})
	}
	payload := map[string]any{
		"id": p.name, "clusterType": clusterTypeRef, "nodePools": pools,
	}
	if display != "" {
		payload["displayName"] = display
	}
	if token != "" {
		payload["tags"] = map[string]string{createTokenKey: token, receiptTag: pipelineRandomHex(p.t, 16)}
	}
	raw := p.sendSeed(payload, seedQuotaWait, seedQuotaPause)
	if len(raw) != 0 {
		var created pipelineCluster
		if err := json.Unmarshal(raw, &created); err != nil {
			p.t.Fatal(err)
		}
		if created.UID != "" {
			p.owned[created.UID] = true
		}
	}
	row := p.wait(state)
	p.owned[row.UID] = true
	return row.UID
}

// The platform frees a deleted cluster's quota shortly after its 404, so a
// fixture that follows a delete can be refused until then.
const (
	seedQuotaWait  = 5 * time.Minute
	seedQuotaPause = 5 * time.Second
)

// sendSeed sends the fixture's create. If this run has deleted a cluster, it
// sends the create again while the quota refuses it, for at most limit. Any
// other refusal, or one with no delete before it, fails the test at once.
func (p *pipelineRun) sendSeed(payload map[string]any, limit, pause time.Duration) []byte {
	p.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		status, raw := p.api(ctx, http.MethodPost, clusterCollection, payload,
			http.StatusOK, http.StatusCreated, http.StatusAccepted, http.StatusConflict)
		cancel()
		if status != http.StatusConflict {
			return raw
		}
		if !refusedForQuota(raw) || !p.recorder.deletedCluster() {
			p.t.Fatalf("the fixture create answered 409: %s", raw)
		}
		if time.Now().Add(pause).After(deadline) {
			p.t.Fatalf("the quota still refused the fixture create %s after this run deleted a cluster, the fixture create answered 409: %s", limit, raw)
		}
		p.recorder.countRefusedSeed()
		p.t.Logf("the quota refused the fixture create after a delete by this run, sending it again in %s", pause)
		<-time.After(pause)
	}
}

func refusedForQuota(raw []byte) bool {
	var refusal struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	return json.Unmarshal(raw, &refusal) == nil && refusal.Error.Reason == "QUOTA_EXCEEDED"
}

// wait observes a lifecycle state, or absence when want is empty, without
// accepting an unexpected failed cluster as progress.
func (p *pipelineRun) wait(want string) *pipelineCluster {
	p.t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), pipelineDeadline(p.t))
	defer cancel()
	pause := 20 * time.Millisecond
	if realAPI {
		pause = time.Second
	}
	var last string
	for {
		row := p.read(ctx)
		if row == nil {
			if want == "" {
				return nil
			}
			last = "absent"
		} else {
			last = row.State
			if row.State == want {
				if row.UID == "" {
					p.t.Fatal("the platform returned no cluster UID")
				}
				return row
			}
			if row.State == "failed" && want != "" {
				p.t.Fatalf("the platform reports a failed cluster while waiting for %q", want)
			}
		}
		select {
		case <-ctx.Done():
			p.t.Fatalf("the platform didn't reach %q before the wait expired, last %q", want, last)
		case <-time.After(pause):
		}
	}
}

// delete removes only the owned UID the caller observed. Waiting for absence
// keeps a later fixture from racing the original cluster's teardown.
func (p *pipelineRun) delete(uid string) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	row := p.read(ctx)
	if row == nil || row.UID != uid || !p.owned[uid] {
		p.t.Fatalf("delete refused UID %q, observed %+v, owned %t", uid, row, p.owned[uid])
	}
	p.api(ctx, http.MethodDelete, p.path, nil, http.StatusOK, http.StatusAccepted, http.StatusNoContent)
	cancel()
	p.wait("")
}

func pipelineDeadline(t *testing.T) time.Time {
	t.Helper()
	seconds, err := strconv.ParseFloat(realOr("ACC_REAL_PIPELINE_WAIT_SECONDS", "900"), 64)
	if err != nil || seconds <= 0 {
		t.Fatalf("ACC_REAL_PIPELINE_WAIT_SECONDS must be positive seconds: %v", err)
	}
	return time.Now().Add(time.Duration(seconds * float64(time.Second)))
}

func (p *pipelineRun) cleanup() {
	// A failed test may still be simulating a different lifecycle state.
	// Cleanup needs the simulator's actual UID and state before it can act.
	if !realAPI {
		p.editReads(nil)
	}
	ctx, cancel := context.WithDeadline(context.Background(), pipelineDeadline(p.t))
	defer cancel()
	row := p.read(ctx)
	if row == nil {
		return
	}
	if p.cleanupOnlyUID != "" && row.UID != p.cleanupOnlyUID {
		p.t.Logf("cleanup left replacement UID %s in place", row.UID)
		return
	}
	if !p.owned[row.UID] && row.Tags[createTokenKey] != p.token {
		p.t.Errorf("cleanup refused unowned UID %s", row.UID)
		return
	}
	if row.State == "creating" && row.Operation.ExecutionID != "" {
		p.api(ctx, http.MethodPost, p.path+"/cancel", map[string]string{"executionId": row.Operation.ExecutionID},
			http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusConflict)
	}
	p.removeCleanupUID(ctx, row.UID)
}

func (p *pipelineRun) removeCleanupUID(ctx context.Context, uid string) {
	for {
		current := p.read(ctx)
		if current == nil {
			return
		}
		if current.UID != uid {
			p.t.Errorf("cleanup stopped because UID changed from %s to %s", uid, current.UID)
			return
		}
		if current.State != "deleting" && current.State != "deleted" {
			p.api(ctx, http.MethodDelete, p.path, nil,
				http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound, http.StatusConflict)
		}
		select {
		case <-ctx.Done():
			p.t.Errorf("cleanup didn't remove %s: %v", p.name, ctx.Err())
			return
		case <-time.After(p.deletePollInterval()):
		}
	}
}

// requireAdoptionPlan checks the planned change of an `adopt_only` apply. With
// no row it's a create, and its plan has to name the cluster it records.
func requireAdoptionPlan(t *testing.T, out string, change *tfjson.ResourceChange, held bool, uid string) {
	t.Helper()
	actions := change.Change.Actions
	if change.Change.Importing != nil || held && !actions.NoOp() && !actions.Update() || !held && !actions.Create() {
		t.Fatalf("the adoption of %s plans %v, importing %v", change.Address, actions, change.Change.Importing)
	}
	if !held {
		mustSay(t, "adoption plan", out, "The apply only records cluster", "it sends nothing", uid)
	}
}
