package acceptance

import (
	"bytes"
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
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

type pipelineRun struct {
	*cliRun
	name           string
	token          string
	path           string
	backend        *pipelineStateBackend
	mirror         *pipelineProviderMirror
	recorder       *pipelineRecorder
	owned          map[string]bool
	cleanupOnlyUID string
}

type pipelineRequest struct {
	method  string
	path    string
	status  int
	fixture bool
}

func (r pipelineRequest) String() string {
	if !r.fixture {
		return fmt.Sprintf("%s %s -> %d", r.method, r.path, r.status)
	}
	if r.status == 0 {
		return fmt.Sprintf("%s %s -> dropped by fixture", r.method, r.path)
	}
	return fmt.Sprintf("%s %s -> fixture %d", r.method, r.path, r.status)
}

type pipelineRecorder struct {
	endpoint       string
	mu             sync.Mutex
	rows           []pipelineRequest
	requestFixture *pipelineRequest
	responseGate   *pipelineResponseGate
	responseEdit   func(*http.Response) error
	firstCreate    *pipelineCreateRewrite
}

type pipelineResponseGate struct {
	method   string
	path     string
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
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !pipelineRecorderClient(req) {
			http.Error(w, "the pipeline recorder serves only its own loopback host and doesn't serve browsers", http.StatusForbidden)
			return
		}
		if fixture := recorder.takeFixture(req); fixture != nil {
			fixture.answer(w)
			return
		}
		if err := recorder.rewriteCreate(req); err != nil {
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

func (r *pipelineRecorder) takeFixture(req *http.Request) *pipelineRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	fixture := r.requestFixture
	if fixture == nil || fixture.method != req.Method || fixture.path != req.URL.Path {
		return nil
	}
	r.requestFixture = nil
	r.rows = append(r.rows, *fixture)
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
		isCluster := row.path == clusterCollection || strings.HasPrefix(row.path, clusterCollection+"/")
		if isCluster && slices.Contains([]string{http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete}, row.method) {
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
		if row.method == http.MethodPost && row.path == clusterCollection {
			count++
		}
	}
	return count
}

func (r *pipelineRecorder) snapshot() []pipelineRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.rows)
}

func newPipelineRun(t *testing.T, id string, plain bool) *pipelineRun {
	t.Helper()
	return newPipelineRunWithMirror(t, id, plain, &pipelineFastMirror)
}

func newPipelineRunWithMirror(t *testing.T, id string, plain bool, mirror *pipelineProviderMirror) *pipelineRun {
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
	p.path = clusterAPIPath(p.name)
	p.backend.attach(c, "/"+p.name)
	p.recorder = newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
	t.Cleanup(p.cleanup)
	p.writeModule(plain)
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
	p.init()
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
const pipelineProviderVersion = "0.0.1"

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
	if out, err := exec.Command("go", "build", "-o", bin, "../..").CombinedOutput(); err != nil {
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
	count := 2
	if realAPI {
		count = 0
	}
	return string(mustJSON(t, map[string]map[string]int{accWorkerPool: {"node_count": count}}))
}

func (p *pipelineRun) writeModule(plain bool, extra ...string) {
	p.t.Helper()
	config := pipelineModuleConfig(plain) + strings.Join(extra, "\n") + fmt.Sprintf("\nprovider %q {\n  endpoint = %q\n}\n",
		provider.ProviderTypeName, p.recorder.endpoint)
	writeFile(p.t, filepath.Join(p.dir, "main.tf"), config)
}

func pipelineModuleConfig(plain bool) string {
	config := strings.Replace(adoptOnlyConfig(), "terraform {", "terraform {\n  backend \"http\" {}\n", 1)
	config = strings.Replace(config, strconv.Quote(clusterTypeRef), "var.cluster_type", 1)
	config = strings.Replace(config, `display_name      = "acceptance"`, "display_name      = var.display_name", 1)
	poolStart := strings.Index(config, "  node_pool = {")
	poolEnd := strings.Index(config[poolStart:], "\n  }\n  timeouts {")
	config = config[:poolStart] + "  node_pool         = var.node_pool\n" + config[poolStart+poolEnd+5:]
	config = strings.Replace(config, `create = "10m"`, "create = var.create_timeout", 1)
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
	return fmt.Sprintf(`
moved {
  from = %[1]s.test
  to   = %[1]s.test[%q]
}
`, clusterType, name)
}

var pipelineManualRecovery = regexp.MustCompile(`(?i)\bterraform (?:untaint|import|state (?:rm|mv|push|replace-provider))\b|-replace\b|\ballow_replace\b`)

func (p *pipelineRun) expect(want int, args ...string) string {
	p.t.Helper()
	out, code := p.runUnthrottled(func() {}, args...)
	if code != want {
		p.t.Fatalf("terraform %v exited %d, want %d:\n%s", args, code, want, out)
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
		UID         string            `json:"uid"`
		State       string            `json:"state"`
		DisplayName string            `json:"display_name"`
		Tags        map[string]string `json:"tags"`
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
	p.apply("create")
	uid := p.observe().UID
	p.owned[uid] = true
	p.checkState(uid, "active", keyed)
	return uid
}

func (p *pipelineRun) adopt() (string, *tfjson.Plan) {
	p.t.Helper()
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	out, plan := p.plan("adopt", 0)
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
	rows := p.state()
	if len(rows) == 0 {
		if expected != 0 {
			p.t.Fatal("the delete flow lost the managed cluster before destroy")
		}
		p.t.Log("destroy skipped because state has no managed instances")
		return
	}
	if expected == 0 {
		p.t.Fatal("the delete flow would destroy a cluster it doesn't own")
	}
	p.planDestroy("destroy", uid)
	p.apply("destroy")
	p.requireNoManagedState()
	p.requireGone()
}

func (p *pipelineRun) planDestroy(label, uid string) {
	p.t.Helper()
	_, plan := p.plan(label, 0, "-destroy")
	p.requireActions(label, plan, "delete")
	if uid != "" {
		before, ok := pipelineManagedChanges(plan)[0].Change.Before.(map[string]any)
		if !ok || before["uid"] != uid {
			p.t.Fatalf("%s targets before %v, want UID %s", label, before, uid)
		}
	}
}

func (p *pipelineRun) requireCreates(want int) {
	p.t.Helper()
	if got := p.recorder.createCount(); got != want {
		p.t.Fatalf("cluster create requests = %d, want %d", got, want)
	}
}

func (p *pipelineRun) verifyBackend() {
	p.t.Helper()
	counts := p.backend.methodCounts("/" + p.name)
	for _, method := range []string{http.MethodGet, "LOCK", "UNLOCK"} {
		if counts[method] == 0 {
			p.t.Errorf("HTTP backend saw no %s: %v", method, counts)
		}
	}
	p.t.Logf("HTTP backend methods: %v", counts)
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

func (p *pipelineRun) api(ctx context.Context, method, path string, payload any, expected ...int) (int, []byte) {
	p.t.Helper()
	if deadline, ok := ctx.Deadline(); ok && time.Now().After(deadline) {
		p.t.Fatalf("no time remains for %s %s", method, path)
	}
	token, err := pipelineToken(ctx)
	if err != nil {
		p.t.Fatal(err)
	}
	var body io.Reader
	if payload != nil {
		encoded, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			p.t.Fatal(marshalErr)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.recorder.endpoint+path, body)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := harnessHTTP.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	if !slices.Contains(expected, resp.StatusCode) {
		p.t.Fatalf("%s %s answered %d, want %v: %s", method, path, resp.StatusCode, expected, raw)
	}
	if method == http.MethodGet && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || object == nil {
			p.t.Fatalf("GET %s answered %d without a JSON object: %s", path, resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, raw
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
	if row.State == "deleted" {
		return nil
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

func (p *pipelineRun) requireGone() {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if row := p.read(ctx); row != nil {
		p.t.Fatalf("the platform still has cluster %s with UID %s", p.name, row.UID)
	}
}

// seed creates an owned fixture outside Terraform. Its requests cross the
// same recorder as the provider, so fixture creates are visible to the case.
func (p *pipelineRun) seed(token string) string {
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
		"id": p.name, "displayName": p.name, "clusterType": clusterTypeRef, "nodePools": pools,
	}
	if token != "" {
		payload["tags"] = map[string]string{createTokenKey: token}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	_, raw := p.api(ctx, http.MethodPost, clusterCollection, payload,
		http.StatusOK, http.StatusCreated, http.StatusAccepted)
	cancel()
	if len(raw) != 0 {
		var created pipelineCluster
		if err := json.Unmarshal(raw, &created); err != nil {
			p.t.Fatal(err)
		}
		if created.UID != "" {
			p.owned[created.UID] = true
		}
	}
	row := p.wait("active")
	p.owned[row.UID] = true
	return row.UID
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
		if current.State != "deleting" {
			p.api(ctx, http.MethodDelete, p.path, nil,
				http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound, http.StatusConflict)
		}
		pause := 20 * time.Millisecond
		if realAPI {
			pause = time.Second
		}
		select {
		case <-ctx.Done():
			p.t.Errorf("cleanup didn't remove %s: %v", p.name, ctx.Err())
			return
		case <-time.After(pause):
		}
	}
}
