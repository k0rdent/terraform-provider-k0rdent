package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const (
	kindFixtureAddressPoolsPath   = "/networking/address-pools"
	kindFixtureMachineTypesPath   = "/infrastructure/machine-types"
	kindFixtureTag                = "tf-kind-pipeline-fixture"
	kindFixtureRunTag             = "tf-kind-pipeline-fixture-run"
	kindFixtureGPU                = "gpu-worker"
	kindFixtureCleanup            = "cleanup"
	kindFixtureAvailable          = "available"
	fixtureDisplayName            = "displayName"
	fixtureInfrastructureProvider = "infrastructureProvider"
)

var kindFixtureCLIPath = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)

var errKindFixtureNoAnswer = errors.New("no HTTP answer from the kind stack")
var errKindFixtureTransient = errors.New("temporary kind fixture inventory failure")

type kindPipelineManifest struct {
	Target kindFixtureTarget `json:"target"`
	Seed   string            `json:"seed"`
}

type kindPipelineFixture struct {
	kindFixtureHTTP
	kindPipelineManifest
	env                 env
	out                 io.Writer
	createdMachineTypes map[string]bool
	runNonce            string
	mode                string
}

type kindPipelinePool struct {
	name, role         string
	cpu, memory, count int
}

func kindPipelinePools(mode string) []kindPipelinePool {
	control := kindPipelinePool{name: "control-plane", role: "control-plane", cpu: 473, memory: 7351, count: 3}
	gpu := kindPipelinePool{name: kindFixtureGPU, role: "worker", cpu: 479, memory: 7357, count: 2}
	system := kindPipelinePool{name: "cpu-worker", role: "worker", cpu: 478, memory: 7355, count: 1}
	switch mode {
	case kindFixtureKilledUpdate:
		control.count = 1
		return []kindPipelinePool{control, gpu}
	case kindFixtureWalkthrough:
		control.count = 1
		system.name = "system-worker"
	}
	return []kindPipelinePool{control, system, gpu}
}

var runLocalKindFixture = flag.Bool("local-kind-fixture", false, "exercise or clean up the isolated kind fixture")

func TestRunLocalKindFixture(t *testing.T) {
	if !*runLocalKindFixture {
		t.Skip("the fixture requires a running local kind stack and an explicit command")
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runKindPipelineFixture(ctx, flag.Args(), environ(os.Environ()), os.Stdout); err != nil {
		t.Fatal(err)
	}
}

func runKindPipelineFixture(ctx context.Context, args []string, e env, out io.Writer) error {
	usage := errors.New("usage: release kind-pipeline-fixture run MANIFEST CLI... | " +
		"walkthrough|killed-update|failed-create-adopt|failed-create-replace|scale-from-zero MANIFEST CLI | cleanup MANIFEST")
	if len(args) < 2 {
		return usage
	}
	mode := args[0]
	switch {
	case mode == kindFixtureRun && len(args) >= 3:
	case (mode == kindFixtureWalkthrough || slices.Contains(kindPipelineFixtures, mode)) && len(args) == 3:
	case mode == kindFixtureCleanup && len(args) == 2:
	default:
		return usage
	}
	target, err := readKindFixtureTarget(e)
	if err != nil {
		return err
	}
	var clis []string
	for _, cli := range args[2:] {
		path, err := exec.LookPath(cli)
		if err != nil || !kindFixtureCLIPath.MatchString(path) {
			return fmt.Errorf("kind pipeline fixture needs an executable CLI with an absolute, shell-safe path: %q", cli)
		}
		clis = append(clis, path)
	}
	if err := target.validate(ctx, e); err != nil {
		return err
	}
	fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), env: e, out: out, mode: mode}
	if mode == kindFixtureCleanup {
		return fixture.cleanupFromManifest(ctx, target, args[1])
	}
	check := realapi.StackCheck
	if e[realapi.StackShared] == "1" {
		check = realapi.SharedStackCheck
	}
	if _, err := check(ctx, out, "."); err != nil {
		return err
	}
	return fixture.exercise(ctx, target, args[1], clis)
}

func (f *kindPipelineFixture) cleanupFromManifest(ctx context.Context, target kindFixtureTarget, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &f.kindPipelineManifest); err != nil {
		return err
	}
	if err := f.sameStack(target); err != nil {
		return err
	}
	if _, err := realapi.StackCheckForCleanup(ctx, f.out, "."); err != nil {
		return err
	}
	if err := f.signin(ctx, target); err != nil {
		return err
	}
	return f.remove(ctx, false)
}

func (f *kindPipelineFixture) exercise(ctx context.Context, target kindFixtureTarget, path string, clis []string) (runErr error) {
	seed, err := kindFixtureSeed(f.env[kindFixtureSlot])
	if err != nil {
		return err
	}
	f.kindPipelineManifest = kindPipelineManifest{Target: target, Seed: hex.EncodeToString(seed)}
	if err := f.signin(ctx, target); err != nil {
		return err
	}
	if err := f.writeManifest(path); err != nil {
		return err
	}
	fmt.Fprintf(f.out, "kind fixture manifest is %s\n", path)
	waitForCapacity := false
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), kindFixtureCleanupTimeout)
		defer cancel()
		if waitForCapacity {
			if err := f.signin(cleanup, target); err != nil {
				runErr = errors.Join(runErr, err)
			} else {
				runErr = errors.Join(runErr, f.waitServers(cleanup))
			}
		}
		runErr = errors.Join(runErr, f.remove(cleanup, true))
	}()
	if err := f.publish(ctx); err != nil {
		return err
	}
	waitForCapacity = f.mode == kindFixtureWalkthrough || f.mode == kindFixtureKilledUpdate
	if f.mode == kindFixtureWalkthrough {
		return f.runWalkthrough(ctx, clis[0])
	}
	for _, cli := range clis {
		if err := f.runCases(ctx, cli); err != nil {
			return err
		}
	}
	return nil
}

// kindFixtureSeed is random. publish takes server numbers from the seed modulo
// 490 and 1900, so seeds of different slots never give the same number.
func kindFixtureSeed(slot string) ([]byte, error) {
	seed := make([]byte, 4)
	for {
		if _, err := rand.Read(seed); err != nil {
			return nil, err
		}
		if slot == "" || strconv.Itoa(int(binary.BigEndian.Uint32(seed)%kindFixtureSlots)) == slot {
			return seed, nil
		}
	}
}

func (f kindPipelineFixture) sameStack(target kindFixtureTarget) error {
	seed, err := hex.DecodeString(f.Seed)
	t := f.Target
	if err != nil || len(seed) != 4 || f.Seed != strings.ToLower(f.Seed) || t.Gateway != target.Gateway ||
		t.Context != target.Context || t.Region != target.Region || t.Project != target.Project || t.UID != target.UID {
		return errors.New("the fixture manifest does not match this kind cluster")
	}
	return nil
}

func (f kindPipelineFixture) writeManifest(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	encodeErr := json.NewEncoder(file).Encode(f.kindPipelineManifest)
	return errors.Join(encodeErr, file.Close())
}

func (f kindPipelineFixture) base() string {
	return f.Target.Gateway + "/v1/regions/" + f.Target.Region
}
func (f kindPipelineFixture) clusterType() string { return realapi.KindFixtureClusterType + f.Seed }
func (f kindPipelineFixture) addressPool() string { return realapi.KindFixtureAddressPool + f.Seed }
func (f kindPipelineFixture) machineType(p kindPipelinePool) string {
	return "mt-deep-e2e-" + f.Seed + "-" + p.name
}

func (f *kindPipelineFixture) publish(ctx context.Context) error {
	seed, err := strconv.ParseUint(f.Seed, 16, 32)
	if err != nil {
		return err
	}
	f.createdMachineTypes = map[string]bool{}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	f.runNonce = hex.EncodeToString(nonce)
	for i, p := range kindPipelinePools(f.mode) {
		name := f.machineType(p)
		selector := map[string]any{"cpuCoresMin": p.cpu, "cpuCoresMax": p.cpu, "memoryGibMin": p.memory, "memoryGibMax": p.memory,
			"tags": map[string][]string{kindFixtureTag: {f.Seed}, kindFixtureRunTag: {f.runNonce}}}
		if p.name == kindFixtureGPU {
			selector["gpuInstalledMin"], selector["gpuInstalledMax"] = 1, 1
		}
		status, err := f.postStatus(ctx, kindFixtureMachineTypesPath, map[string]any{
			"name": name, fixtureInfrastructureProvider: "nico", "selector": selector,
			"config": map[string]any{"image": map[string]any{fixtureInfrastructureProvider: "nico",
				"url": "https://example.invalid/image.qcow2", "checksum": strings.Repeat("0", 64)}},
		})
		if err != nil {
			if status == 0 || status >= http.StatusInternalServerError {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), kindFixtureCleanupTimeout)
				defer cancel()
				if f.ownsMachineType(cleanup, name) {
					f.createdMachineTypes[name] = true
				}
			}
			return err
		}
		f.createdMachineTypes[name] = true
		for slot := 0; slot < p.count; slot++ {
			token := 30000 + int(seed%1900)*10 + i*3 + slot
			if p.name == kindFixtureGPU {
				token = 11000 + int(seed%490)*2 + slot
			}
			if err := f.post(ctx, "/infrastructure/servers", map[string]any{
				fixtureDisplayName:            fmt.Sprintf("pipeline-fixture-%s-%d-%d", f.Seed, i, slot),
				"tags":                        map[string]string{kindFixtureTag: f.Seed, kindFixtureRunTag: f.runNonce},
				fixtureInfrastructureProvider: "nico",
				"serverCreateParameters": map[string]any{
					"bmc": map[string]any{"macAddress": fmt.Sprintf("02:%s:%s:%s:%s:%02x",
						f.Seed[:2], f.Seed[2:4], f.Seed[4:6], f.Seed[6:], i*3+slot), "username": "fixture", "password": "fixture"},
					"chassisSerialNumber": fmt.Sprintf("e2e-%03d%04d%05d", p.cpu, p.memory, token),
				},
			}); err != nil {
				return err
			}
		}
	}
	if err := f.waitServers(ctx); err != nil {
		return err
	}
	if err := f.post(ctx, kindFixtureAddressPoolsPath, map[string]any{
		"id": f.addressPool(), fixtureDisplayName: "Pipeline fixture pool", "ipVersion": "IPV4", "routable": false,
		"prefixes": []string{fmt.Sprintf("10.%d.%d.0/24", 210+seed%16, (seed/16)%256)}, "minPrefixLength": 24, "maxPrefixLength": 30,
	}); err != nil {
		return err
	}
	if err := f.waitState(ctx, kindFixtureAddressPoolsPath+"/"+f.addressPool(), "active"); err != nil {
		return err
	}
	if err := f.post(ctx, "/compute/cluster-types", f.clusterTypeBody()); err != nil {
		return err
	}
	return f.ensureClusterTypeVersions(ctx, 1)
}

func (f kindPipelineFixture) ownsMachineType(ctx context.Context, name string) bool {
	var row struct {
		Name     string
		Selector struct {
			Tags map[string][]string
		}
	}
	code, _, err := f.call(ctx, http.MethodGet, f.base()+kindFixtureMachineTypesPath+"/"+name, nil, &row)
	return err == nil && code == http.StatusOK && row.Name == name &&
		slices.Contains(row.Selector.Tags[kindFixtureTag], f.Seed) &&
		slices.Contains(row.Selector.Tags[kindFixtureRunTag], f.runNonce)
}

func (f kindPipelineFixture) ensureClusterTypeVersions(ctx context.Context, minimum int) error {
	versions := "/compute/cluster-types/" + f.clusterType() + "/versions"
	available := func() (bool, error) {
		var list struct {
			Versions []struct{ VersionID, Status string }
		}
		code, _, err := f.call(ctx, http.MethodGet, f.base()+versions+"?status=available", nil, &list)
		if err != nil || code != http.StatusOK {
			return false, fmt.Errorf("reading the fixture's cluster type versions returned HTTP %d: %v", code, err)
		}
		ids := make(map[string]struct{})
		for _, version := range list.Versions {
			if version.VersionID != "" && version.Status == kindFixtureAvailable {
				ids[version.VersionID] = struct{}{}
			}
		}
		return len(ids) >= minimum, nil
	}
	if ready, err := available(); err != nil || ready {
		return err
	}
	if err := f.post(ctx, versions, map[string]string{"status": kindFixtureAvailable, "description": "Pipeline fixture"}); err != nil {
		return err
	}
	if !testwait.Retry(ctx, 60, time.Second, func(_ int) (bool, time.Duration) {
		ready, err := available()
		return err == nil && ready, time.Second
	}) {
		return fmt.Errorf("the fixture cluster type did not publish %d available version(s)", minimum)
	}
	return nil
}

func (f kindPipelineFixture) clusterTypeBody() map[string]any {
	attachment := map[string]any{"ethernets": map[string]any{"eth0": map[string]any{
		"connectToNetwork": map[string]any{"name": "data"}, "match": map[string]string{"pciSlot": "0001:95:00.0"},
	}}}
	pools := make([]map[string]any, 0, 3)
	region := "/v1/regions/" + f.Target.Region
	var replicas int
	for _, p := range kindPipelinePools(f.mode) {
		pool := map[string]any{"id": p.name, "role": p.role, "machineType": region + kindFixtureMachineTypesPath + "/" + f.machineType(p),
			"nodeCountDefault": p.count, "networkAttachment": attachment}
		switch p.name {
		case "control-plane":
			replicas = p.count
		case kindFixtureGPU:
			pool["nodeCountMin"], pool["nodeCountMax"] = 0, 2
			if f.mode == kindFixtureWalkthrough {
				pool["labels"] = map[string]string{"accelerator": "gpu", "node.kubernetes.io/gpu": "true"}
				pool["taints"] = []map[string]string{{"key": "gpu", "value": "reserved", "effect": "NoSchedule"}}
			}
		case "cpu-worker":
			pool["nodeCountMin"], pool["nodeCountMax"] = 1, 1
		case "system-worker":
			pool["nodeCountMin"], pool["nodeCountMax"], pool["nodeCountDefault"] = 0, 1, 0
		}
		pools = append(pools, pool)
	}
	return map[string]any{
		"id": f.clusterType(), fixtureDisplayName: "Pipeline reservation fixture",
		"k8s": map[string]any{"k0sNetworkProvider": "calico", "k0sVersion": "v1.36.1+k0s.0", "podCidrs": []string{"10.0.0.0/17"},
			"serviceCidrs": []string{"10.96.0.0/12"}, "clusterTemplateName": "tmpl-v1", "clusterTemplateVersion": "v1", "services": []any{},
			"controlPlane": map[string]any{"type": "standalone", "replicas": replicas, "bootstrapConfig": map[string]any{}, "opConfig": map[string]any{}},
			"workers":      map[string]any{"defaults": map[string]any{}}},
		"nodePools": pools,
		"networkSchema": map[string]any{
			"vpcs":     []map[string]any{{"id": "fabric", "backend": "nico"}},
			"networks": []map[string]any{{"id": "data", "vpc": "fabric", "type": "evpn", "evpn": map[string]any{"type": "l3vpn"}}},
			"subnets":  []map[string]any{{"id": "data", "network": "data", "addressPool": region + kindFixtureAddressPoolsPath + "/" + f.addressPool(), "prefixLength": 26}},
		},
	}
}

func (f kindPipelineFixture) post(ctx context.Context, path string, body any) error {
	_, err := f.postStatus(ctx, path, body)
	return err
}

func (f kindPipelineFixture) postStatus(ctx context.Context, path string, body any) (int, error) {
	code, _, err := f.call(ctx, http.MethodPost, f.base()+path, body, nil)
	if err != nil || (code != http.StatusCreated && code != http.StatusAccepted) {
		return code, fmt.Errorf("publishing %s returned HTTP %d: %v", path, code, err)
	}
	return code, nil
}

func (f kindPipelineFixture) waitState(ctx context.Context, path, want string) error {
	var state string
	if testwait.Retry(ctx, 60, time.Second, func(_ int) (bool, time.Duration) {
		var row struct{ State string }
		code, _, err := f.call(ctx, http.MethodGet, f.base()+path, nil, &row)
		state = row.State
		return err == nil && code == http.StatusOK && state == want, time.Second
	}) {
		return nil
	}
	return fmt.Errorf("fixture %s did not reach %s, last state %q", path, want, state)
}

type kindPipelineServer struct {
	ID, DisplayName, CurrentState, TargetState, TransitionState, ReservationID string
	Tags                                                                       map[string]string
}

func (f kindPipelineFixture) servers(ctx context.Context) ([]kindPipelineServer, error) {
	var result struct{ Servers json.RawMessage }
	address := f.base() + "/infrastructure/servers?limit=25&tag=" + url.QueryEscape(kindFixtureTag+"="+f.Seed)
	code, _, err := f.call(ctx, http.MethodGet, address, nil, &result)
	if (err != nil && code == 0) || code/100 == 5 {
		return nil, fmt.Errorf("%w: reading only fixture servers returned HTTP %d: %v", errKindFixtureTransient, code, err)
	}
	if err != nil || code != http.StatusOK {
		return nil, fmt.Errorf("reading only fixture servers returned HTTP %d: %v", code, err)
	}
	if len(result.Servers) == 0 || string(result.Servers) == "null" {
		return nil, errors.New("server listing has no servers array")
	}
	var servers []kindPipelineServer
	if err := json.Unmarshal(result.Servers, &servers); err != nil {
		return nil, fmt.Errorf("decoding the server listing: %w", err)
	}
	for _, s := range servers {
		if !kindFixtureSlug.MatchString(s.ID) || s.Tags[kindFixtureTag] != f.Seed || !strings.HasPrefix(s.DisplayName, "pipeline-fixture-"+f.Seed+"-") {
			return nil, errors.New("server listing returned an object outside the fixture")
		}
	}
	if len(servers) > 6 {
		return nil, errors.New("the server listing exceeded the six owned fixture servers")
	}
	return servers, nil
}

func (f kindPipelineFixture) hostCount() int {
	count := 0
	for _, pool := range kindPipelinePools(f.mode) {
		count += pool.count
	}
	return count
}

func (f kindPipelineFixture) serversReady(ctx context.Context) (bool, error) {
	rows, err := f.servers(ctx)
	if err != nil || len(rows) != f.hostCount() {
		return false, err
	}
	for _, s := range rows {
		if s.CurrentState != kindFixtureAvailable || s.TargetState != kindFixtureAvailable || s.TransitionState != "" || s.ReservationID != "" {
			return false, nil
		}
	}
	return true, nil
}

func (f kindPipelineFixture) waitServers(ctx context.Context) error {
	var failure error
	ok := testwait.Retry(ctx, 120, time.Second, func(_ int) (bool, time.Duration) {
		ready, err := f.serversReady(ctx)
		failure = err
		return ready || err != nil && !errors.Is(err, errKindFixtureTransient), time.Second
	})
	if !ok {
		return fmt.Errorf("%d synthetic fixture servers did not become claimable", f.hostCount())
	}
	return failure
}

func (f kindPipelineFixture) capacityReadiness(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := f.waitServers(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// answerFreeServers holds each connection until every server of the fixture can
// be claimed, and then says so. The caller closes the listener.
func (f kindPipelineFixture) answerFreeServers(ctx context.Context, listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		answer := realapi.FreeServersAnswer
		// The sign-in from the fixture's start can expire during a walkthrough.
		err = f.signin(ctx, f.Target)
		if err == nil {
			err = f.waitServers(ctx)
		}
		if err != nil {
			answer = err.Error()
		}
		_, writeErr := io.WriteString(conn, answer)
		if err := errors.Join(writeErr, conn.Close()); err != nil {
			fmt.Fprintln(f.out, "answer a wait for free servers:", err)
		}
	}
}

func (f kindPipelineFixture) remove(ctx context.Context, deferCatalogRetention bool) error {
	failures := []error{
		f.deleteOwned(ctx, "/compute/cluster-types/"+f.clusterType(), deferCatalogRetention),
		f.deleteOwned(ctx, kindFixtureAddressPoolsPath+"/"+f.addressPool(), deferCatalogRetention),
	}
	rows, err := f.servers(ctx)
	failures = append(failures, err)
	for _, s := range rows {
		if s.CurrentState == "reserved" || s.CurrentState == "provisioned" {
			failures = append(failures, fmt.Errorf("fixture server %s is still %s", s.ID, s.CurrentState))
			continue
		}
		failures = append(failures, f.deleteOwned(ctx, "/infrastructure/servers/"+s.ID, deferCatalogRetention))
	}
	for _, pool := range kindPipelinePools(f.mode) {
		name := f.machineType(pool)
		if f.createdMachineTypes != nil && !f.createdMachineTypes[name] {
			continue
		}
		failures = append(failures, f.deleteOwned(ctx, kindFixtureMachineTypesPath+"/"+name, deferCatalogRetention))
	}
	return errors.Join(failures...)
}

func (f kindPipelineFixture) deleteOwned(ctx context.Context, path string, deferCatalogRetention bool) error {
	address := f.base() + path
	var code int
	var requestErr error
	var deleteSent, retained bool
	done := testwait.Retry(ctx, 60, 2*time.Second, func(_ int) (bool, time.Duration) {
		if !deleteSent {
			var body struct{ Error struct{ Message string } }
			code, _, requestErr = f.call(ctx, http.MethodDelete, address, nil, &body)
			retained = code == http.StatusConflict && strings.HasPrefix(path, kindFixtureMachineTypesPath+"/") &&
				strings.Contains(body.Error.Message, "referenced by one or more reservations")
			switch {
			case code == http.StatusNotFound || retained:
				return true, 0
			case requestErr != nil || code/100 != 2:
				return false, 2 * time.Second
			}
			deleteSent = true
		}
		code, _, requestErr = f.call(ctx, http.MethodGet, address, nil, nil)
		return requestErr == nil && code == http.StatusNotFound, 2 * time.Second
	})
	switch {
	case !done:
		return fmt.Errorf("fixture cleanup still needs %s (HTTP %d): %v", path, code, requestErr)
	case !retained:
		return nil
	case deferCatalogRetention:
		fmt.Fprintf(f.out, "platform retains fixture %s while its reservation history exists. Keep the manifest for cleanup.\n", path)
		return nil
	default:
		return fmt.Errorf("platform retains fixture %s while its reservation history exists", path)
	}
}

func (f kindPipelineFixture) runCases(ctx context.Context, cli string) error {
	gateway, err := url.Parse(f.Target.Gateway)
	if err != nil {
		return err
	}
	makeEnv := append(f.env.List(), "ACC_REAL_CONFIRM="+gateway.Host, "ACC_REAL_GAPS=subnet-cidr",
		"ACC_REAL_CLUSTER_TYPE="+f.clusterType(), "ACC_REAL_WORKER_POOL="+kindFixtureGPU, "ACC_REAL_PIPELINE_PREFIX=acc-pipeline-"+f.Seed)
	var selectors []string
	if f.mode == kindFixtureKilledUpdate {
		selectors = []string{pipelineCaseSelector(pipelineKilledUpdate), pipelineCaseSelector(testmatrix.PipelineKilledScaleTest)}
		makeEnv = append(makeEnv, "ACC_REAL_PIPELINE_NODE_POOL=")
	} else {
		selectors = kindReservationSelectors(f.mode)
		capacity := httptest.NewServer(http.HandlerFunc(f.capacityReadiness))
		defer capacity.Close()
		makeEnv = append(makeEnv,
			"ACC_REAL_PIPELINE_FAILED_CREATE_BLOCKER=1", "ACC_REAL_PIPELINE_FAILED_CREATE_POOL=",
			"ACC_REAL_PIPELINE_KIND_CAPACITY_URL="+capacity.URL,
			"ACC_REAL_PIPELINE_SCALE_BASE_POOL=cpu-worker", "ACC_REAL_PIPELINE_SCALE_CLUSTER_ID=acc-pipeline-"+f.Seed+"-scale",
			`ACC_REAL_PIPELINE_NODE_POOL={"control-plane":{"node_count":3},"cpu-worker":{"node_count":1},"gpu-worker":{"node_count":2}}`)
	}
	for i, selector := range selectors {
		if i > 0 && f.mode == kindFixtureKilledUpdate {
			// The next cluster needs the servers the last one held.
			if err := errors.Join(f.signin(ctx, f.Target), f.waitServers(ctx)); err != nil {
				return err
			}
		}
		cmd := exec.Command("make", "-j1", "testacc-kind", "TF_BIN="+cli, selector, "TESTACC_REAL_PARALLEL=1")
		cmd.Env = makeEnv
		cmd.Stdout, cmd.Stderr = f.out, f.out
		if runErr := runHardwareProcess(ctx, cmd, hardwareInterruptGrace); runErr != nil {
			return fmt.Errorf("kind pipeline fixture test %s: %w", selector, runErr)
		}
	}
	return nil
}

// kindReservationSelectors are the tests that need the six-server fixture.
func kindReservationSelectors(mode string) []string {
	failed := func(cases string) string { return "RUN=^" + pipelineFailedCreate + "/^(" + cases + ")" }
	scale := "RUN=^" + testmatrix.PipelineScaleFromZeroTest
	switch mode {
	case kindFixtureAdopt:
		return []string{failed(kindAdoptCase)}
	case kindFixtureReplace:
		return []string{failed(kindReplaceCase)}
	case kindFixtureScale:
		return []string{scale}
	default:
		return []string{failed(kindAdoptCase + "|" + kindReplaceCase), scale}
	}
}

func (f kindPipelineFixture) runWalkthrough(ctx context.Context, cli string) error {
	if err := f.ensureClusterTypeVersions(ctx, 2); err != nil {
		return err
	}
	gateway, err := url.Parse(f.Target.Gateway)
	if err != nil {
		return err
	}
	makeEnv := maps.Clone(f.env)
	for _, name := range []string{"MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS"} {
		delete(makeEnv, name)
	}
	makeEnv["LIVE_CONFIRM"] = gateway.Host
	makeEnv["TF_VAR_cluster_type_id"] = f.clusterType()
	makeEnv["REAL_API_FAKE_RESERVED_CLUSTER_TYPES"] = "cpu-general,gpu-chain,walkthrough-two-workers"
	makeEnv["REAL_API_POOL_METADATA_CLUSTER_TYPE"] = f.clusterType()
	makeEnv["LIVE_WORKERS"] = "1"
	makeEnv["LIVE_UPGRADE"] = "1"
	makeEnv["LIVE_KEEP"] = "0"
	makeEnv["LIVE_CLUSTER"] = "tf-reserved-" + f.Seed
	makeEnv["TF_BIN"] = cli
	free, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer free.Close()
	go f.answerFreeServers(ctx, free)
	makeEnv[realapi.FreeServersAddress] = free.Addr().String()
	cmd := exec.Command("go", "run", "./internal/tools/realapi", "run")
	cmd.Env = makeEnv.List()
	cmd.Stdout, cmd.Stderr = f.out, f.out
	return runHardwareProcess(ctx, cmd, hardwareInterruptGrace)
}
