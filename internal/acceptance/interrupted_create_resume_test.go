package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// waitingCreate is one resource whose create waits for the platform, with
// whatever it needs created first. Its address is always `<type>.slow`.
type waitingCreate struct {
	typeName string
	// path is the object's API path, and its parent the collection it's
	// created in.
	path func(name string) string
	// config renders the object with its prerequisites, its display name,
	// the create budget for its `timeouts` block and extra lines for its body.
	config func(name, display, budget, extra string) string
}

func (w waitingCreate) addr() string { return w.typeName + ".slow" }

var accProjectPath = "/v1/regions/" + accRegion + "/projects/" + accProject

// slowBody is the slow object's own block: its type, the lines that describe
// it, the extra lines a case adds and the create budget.
func slowBody(typeName, lines, extra, budget string) string {
	return fmt.Sprintf("\nresource %q \"slow\" {\n%s\n%s  timeouts {\n    create = %s\n  }\n}\n", typeName, lines, extra, budget)
}

// separateCreatePolicy starts a new HCL alignment group for the optional policy.
func separateCreatePolicy(extra string) string {
	if extra == "" {
		return ""
	}
	return "\n" + extra
}

// waitingCreates is every resource whose create waits, as a case.
func waitingCreates() map[string]waitingCreate {
	hardware := func(typeName, collection, pool string) waitingCreate {
		return waitingCreate{
			typeName: typeName,
			path:     func(name string) string { return accProjectPath + collection + name },
			config: func(name, display, budget, extra string) string {
				return slowBody(typeName, fmt.Sprintf("  id           = %q\n  cluster_type = %q\n  display_name = %q\n"+
					"  node_pool = {\n    %q = { %s }\n  }", name, clusterTypeRef, display, accWorkerPool, pool), extra, budget)
			},
		}
	}
	return map[string]waitingCreate{
		"cluster":        hardware(clusterType, "/compute/clusters/", "node_count = 2"),
		"instance_group": hardware(instanceGroupType, "/compute/instance-groups/", "size = 1"),
		"network": {
			typeName: networkType,
			path:     func(name string) string { return accProjectPath + "/networking/networks/" + name },
			config: func(name, display, budget, extra string) string {
				return slowBody(networkType, fmt.Sprintf("  id           = %q\n  display_name = %q\n"+
					"  evpn = {\n    service_type = \"l3vpn\"\n    vlan_id      = \"auto\"\n  }", name, display), extra, budget)
			},
		},
		"subnet": {
			typeName: subnetType,
			path: func(name string) string {
				return accProjectPath + "/networking/networks/" + name + "-parent/subnets/" + name
			},
			config: func(name, display, budget, extra string) string {
				return evpnConfig(name+"-parent", "acceptance") + slowBody(subnetType, fmt.Sprintf(
					"  id            = %q\n  network       = %s.test.id\n  address_pool  = %q\n  prefix_length = 24\n  display_name  = %q",
					name, networkType, "/v1/regions/"+accRegion+"/networking/address-pools/"+accAddressPool, display), separateCreatePolicy(extra), budget)
			},
		},
		"security_group": {
			typeName: securityGroupType,
			path:     func(name string) string { return accProjectPath + "/networking/security-groups/" + name },
			config: func(name, display, budget, extra string) string {
				return slowBody(securityGroupType, fmt.Sprintf("  id           = %q\n  display_name = %q\n%s", name, display, denyIngress), extra, budget)
			},
		},
		"vpc_peering": {
			typeName: peeringType,
			path: func(name string) string {
				return accProjectPath + "/networking/vpcs/vpc-" + name + "-owner/peerings/" + name
			},
			config: func(name, display, budget, extra string) string {
				return clusterConfig(name+"-owner", 1) + slowBody(peeringType, fmt.Sprintf(
					"  id           = %q\n  vpc          = %q\n  remote_vpc   = %q\n  display_name = %q\n  depends_on   = [%s.test]",
					name, "vpc-"+name+"-owner", "/v1/regions/"+accRegion+"/projects/other/networking/vpcs/vpc-inference",
					display, clusterType), separateCreatePolicy(extra), budget)
			},
		},
		"file_store": {
			typeName: fileStoreType,
			path:     func(name string) string { return accProjectPath + "/storage/file-stores/" + name },
			config: func(name, display, budget, extra string) string {
				return slowBody(fileStoreType, fmt.Sprintf("  id           = %q\n  display_name = %q\n  share_type   = \"general\"\n"+
					"  capacity_gib = 1024\n  consumers    = {}", name, display), separateCreatePolicy(extra), budget)
			},
		},
	}
}

// startWaitingCreate counts the creates this workspace sends for the slow
// object and destroys whatever is left at the end, once the slow object has
// finished building so the cleanup's destroy isn't refused mid-create.
func startWaitingCreate(t *testing.T, c *cliRun, w waitingCreate, name string) (checkCreates func()) {
	t.Helper()
	checkCreates = checkSingleCreate(t, c, path.Dir(w.path(name)))
	cleanupWaitingCreate(t, c, w.path(name))
	return checkCreates
}

func cleanupWaitingCreate(t *testing.T, c *cliRun, object string) {
	t.Helper()
	t.Cleanup(func() {
		if status, _, err := readFake(object); err == nil && status == http.StatusOK {
			awaitFakeState(t, object, "active")
		}
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
}

// requireKeptRow fails unless state holds the slow object untainted and
// `creating`, bound to the UID its create verified, and returns that UID.
// Only some kinds publish `uid`, so it's the one the provider holds.
func requireKeptRow(t *testing.T, c *cliRun, w waitingCreate, name, step string) string {
	t.Helper()
	got, uid := c.cliInstance(w.addr()), c.heldUID(w.addr())
	if got.Status != "" || got.Attributes.State != "creating" || uid == "" || uid != fakeUID(t, w.path(name)) {
		t.Fatalf("after %s, %s is in state as %q with state %q and UID %q, want untainted, creating and the platform's UID:\n%s",
			step, w.addr(), got.Status, got.Attributes.State, uid, c.must("state", "pull"))
	}
	return uid
}

// keptRefreshGap is what a refresh-only plan still changes right after a
// create is kept, as `attributes.<name>` or `private.<key>`, each with its
// value before and after the refresh, and why the create couldn't record it.
type keptRefreshGap struct {
	changes map[string]keptRefreshChange
	why     string
}

// keptRefreshChange is one field's JSON value in the kept row and after the
// refresh, "" where it's unset. A private value is compared decoded.
// keptVersion and keptVPC stand for what the platform itself reports: the
// Kubernetes version of the ClusterType version the object binds, and the ID
// of the VPC the platform lists as the object's own.
type keptRefreshChange struct{ before, after string }

const (
	keptVersion = "<version>"
	keptVPC     = "<vpc>"
)

var (
	vpcFromPlatform     = keptRefreshChange{"", `"` + keptVPC + `"`}
	versionFromPlatform = keptRefreshChange{"", `"` + keptVersion + `"`}
	ipv4Unreported      = keptRefreshChange{`"IPV4"`, ""}
	activeOnRefresh     = keptRefreshChange{"", `"active"`}
	settledOnRefresh    = keptRefreshChange{"true", ""}
)

// keptRefreshGaps names, by how the create stopped and its kind, the only
// fields an immediate refresh-only plan may change, and the values it may
// change them between. The kept row holds everything else from answers the
// create already had: its own response and the reads of its wait. A case not
// listed must refresh with no change.
var keptRefreshGaps = map[string]keptRefreshGap{
	"interrupt/cluster": {map[string]keptRefreshChange{"attributes.kubernetes_version": versionFromPlatform, "attributes.vpc": vpcFromPlatform},
		"both need a read, the bound ClusterType version and the VPC list, and nothing is read after an interrupt"},
	"interrupt/instance_group": {map[string]keptRefreshChange{"attributes.vpc": vpcFromPlatform},
		"the group's VPC needs a read of the VPC list, which a kept create doesn't make"},
	"timeout/instance_group": {map[string]keptRefreshChange{"attributes.vpc": vpcFromPlatform},
		"the group's VPC needs a read of the VPC list, which a kept create doesn't make"},
	"timeout with the VPC lookup held/cluster": {map[string]keptRefreshChange{"attributes.vpc": vpcFromPlatform},
		"the VPC lookup outlasted the reserve, so the kept create warned and left `vpc` for the next refresh"},
	"interrupt/subnet": {map[string]keptRefreshChange{"attributes.ip_version": ipv4Unreported},
		"Terraform requires a create's result to keep the planned `IPV4`, and a subnet still `creating` reports none"},
	"timeout/subnet": {map[string]keptRefreshChange{"attributes.ip_version": ipv4Unreported},
		"Terraform requires a create's result to keep the planned `IPV4`, and a subnet still `creating` reports none"},
	"readback/cluster": {map[string]keptRefreshChange{"attributes.kubernetes_version": versionFromPlatform,
		"attributes.state": activeOnRefresh, "attributes.vpc": vpcFromPlatform, "private.create_unsettled": settledOnRefresh},
		"`state` stays unset until a refresh confirms readiness, which settles the create. Nothing is read after an interrupt"},
	"readback/file_store": {map[string]keptRefreshChange{"attributes.state": activeOnRefresh, "private.create_unsettled": settledOnRefresh},
		"`state` stays unset until a refresh confirms readiness, which settles the create"},
}

// requireKeptRefresh runs a refresh-only plan right after a create was kept,
// and fails unless it changes exactly the fields keptRefreshGaps names for how
// the create stopped and its kind, each from and to the value named there. It
// reads the saved plan whether the refresh exits 0 or 2.
func requireKeptRefresh(t *testing.T, c *cliRun, w waitingCreate, name, stop, kind string) {
	t.Helper()
	gap := keptRefreshGaps[stop+"/"+kind]
	prefix := "managed." + w.addr() + "."
	var want []string
	for field := range gap.changes {
		want = append(want, prefix+field)
	}
	slices.Sort(want)
	const planFile = "kept-refresh.tfplan"
	out, code := c.runCode("plan", "-refresh-only", "-detailed-exitcode", "-input=false", "-no-color", "-out="+planFile)
	if code != 0 && code != 2 {
		t.Fatalf("the refresh-only plan after the %s exited %d:\n%s", stop, code, out)
	}
	diff, err := refreshStateDiff(filepath.Join(c.dir, planFile))
	if err != nil {
		t.Fatalf("read the refresh-only plan: %v", err)
	}
	if changes := slices.Sorted(maps.Keys(diff)); !slices.Equal(changes, want) {
		t.Errorf("the refresh-only plan after the %s changed %v, want %v (%s):\n%s", stop, changes, want, gap.why, out)
		return
	}
	for field, expect := range gap.changes {
		got := diff[prefix+field]
		before, after := keptValue(t, field, got.before), keptValue(t, field, got.after)
		wantBefore, wantAfter := platformValue(t, w.path(name), expect.before), platformValue(t, w.path(name), expect.after)
		if before != wantBefore || after != wantAfter {
			t.Errorf("the refresh-only plan after the %s changed %s from %s to %s, want from %s to %s (%s)",
				stop, field, before, after, wantBefore, wantAfter, gap.why)
		}
	}
}

// keptValue is a field's JSON value as keptRefreshChange compares it: ""
// for unset, and a private value decoded from the base64 state holds it in.
func keptValue(t *testing.T, field string, raw json.RawMessage) string {
	t.Helper()
	if len(raw) == 0 {
		return ""
	}
	if !strings.HasPrefix(field, "private.") {
		return string(raw)
	}
	var decoded []byte
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("private %s isn't base64: %s", field, raw)
	}
	return string(decoded)
}

// platformValue is value with keptVersion and keptVPC replaced by what the
// fake reports for the object at objectPath.
func platformValue(t *testing.T, objectPath, value string) string {
	t.Helper()
	if strings.Contains(value, keptVersion) {
		value = strings.ReplaceAll(value, keptVersion, fakeBoundVersion(t, objectPath))
	}
	if strings.Contains(value, keptVPC) {
		value = strings.ReplaceAll(value, keptVPC, fakeOwnedVPC(t, objectPath))
	}
	return value
}

// fakeBoundVersion is the Kubernetes version of the ClusterType version the
// object at objectPath binds, as the fake reports them.
func fakeBoundVersion(t *testing.T, objectPath string) string {
	t.Helper()
	var object struct {
		ClusterType string `json:"clusterType"`
	}
	readFakeJSON(t, objectPath, &object)
	var version struct {
		K8s struct {
			K0sVersion string `json:"k0sVersion"`
		} `json:"k8s"`
	}
	readFakeJSON(t, object.ClusterType, &version)
	if version.K8s.K0sVersion == "" {
		t.Fatalf("%s names no Kubernetes version", object.ClusterType)
	}
	return version.K8s.K0sVersion
}

// fakeOwnedVPC is the ID of the VPC the fake lists as owned by the object at
// objectPath, by its UID.
func fakeOwnedVPC(t *testing.T, objectPath string) string {
	t.Helper()
	uid := fakeUID(t, objectPath)
	const limit = 500
	for offset := 0; ; offset += limit {
		var list struct {
			VPCs []struct {
				ID      string `json:"id"`
				OwnerID string `json:"ownerId"`
			} `json:"vpcs"`
		}
		readFakeJSON(t, fmt.Sprintf("%s/networking/vpcs?offset=%d&limit=%d", accProjectPath, offset, limit), &list)
		for _, vpc := range list.VPCs {
			if vpc.OwnerID == uid {
				return vpc.ID
			}
		}
		if len(list.VPCs) < limit {
			break
		}
	}
	t.Fatalf("the fake lists no VPC owned by %s (UID %s)", objectPath, uid)
	return ""
}

func readFakeJSON(t *testing.T, apiPath string, into any) {
	t.Helper()
	status, body, err := readFake(apiPath)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: %d %v", apiPath, status, err)
	}
	if err := json.Unmarshal(body, into); err != nil {
		t.Fatalf("%s: %v: %s", apiPath, err, body)
	}
}

// requireResumed runs a plain apply with no edits and fails unless it plans
// only the update that waits, then finishes the same object and leaves the
// next plan empty.
func requireResumed(t *testing.T, c *cliRun, w waitingCreate, uid string) {
	t.Helper()
	out := c.must("apply", "-auto-approve")
	mustSay(t, "the apply after the stop", out, "Plan: 0 to add, 1 to change, 0 to destroy.",
		"Apply complete! Resources: 0 added, 1 changed, 0 destroyed.")
	if got, held := c.cliInstance(w.addr()), c.heldUID(w.addr()); got.Status != "" || got.Attributes.State != "active" || held != uid {
		t.Errorf("after the resume, %s is %q with state %q and UID %q, want untainted, active and UID %q",
			w.addr(), got.Status, got.Attributes.State, held, uid)
	}
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 0 {
		t.Errorf("the plan after the resume exited %d, want 0:\n%s", code, out)
	}
}

// A Ctrl-C or a CI cancel stops a create after the platform accepted it and
// returned its UID. For every resource whose create waits, through the real
// CLI and with no opt-in:
//
//  1. the interrupted apply warns that the object is still being created and
//     that state records it untainted, even if the CLI reports completion
//  2. `terraform state pull` shows the row untainted, `creating`, with a UID
//  3. a refresh-only plan changes nothing but the gap keptRefreshGaps names
//  4. a plain `terraform apply` with no edits plans "0 to add, 1 to change",
//     sends no second create and finishes the same UID
//  5. the next plan is empty
func TestAccLifecycle_InterruptedCreateResumesByDefault(t *testing.T) {
	fakeOnly(t, "it counts creates through the proxy and relies on display names the fake builds slowly")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for kind, w := range waitingCreates() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			name := "acc-resume-" + strings.ReplaceAll(kind, "_", "-")
			c := newCLIRun(t)
			watch := watchInterruptedCreate(t, c, w.path(name))
			c.write(w.config(name, createsSlowly, `"2m"`, ""))

			out := interruptAcceptedCreate(t, c, watch)
			if strings.Contains(out, "terraform untaint") {
				t.Errorf("the interrupted apply still advises an untaint:\n%s", out)
			}
			uid := requireKeptRow(t, c, w, name, "the interrupt")
			requireKeptRefresh(t, c, w, name, "interrupt", kind)
			requireResumed(t, c, w, uid)
			if n := watch.creates.Load(); n != 1 {
				t.Errorf("workspace sent %d POSTs to %s, want one", n, watch.collection)
			}
		})
	}
}

type interruptedCreateWatch struct {
	object, collection string
	creates            atomic.Int32
	accepted, holding  atomic.Bool
	waiting            chan struct{}
}

func watchInterruptedCreate(t *testing.T, c *cliRun, object string) *interruptedCreateWatch {
	t.Helper()
	watch := &interruptedCreateWatch{object: object, collection: path.Dir(object), waiting: make(chan struct{})}
	proxyClusterRequests(t, c, watch.observeCreate, watch.holdFirstRead)
	cleanupWaitingCreate(t, c, object)
	return watch
}

func (w *interruptedCreateWatch) observeCreate(resp *http.Response) error {
	if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == w.collection &&
		resp.StatusCode >= 200 && resp.StatusCode < 300 {
		w.accepted.Store(true)
	}
	return nil
}

func (w *interruptedCreateWatch) holdFirstRead(_ http.ResponseWriter, req *http.Request) bool {
	if req.Method == http.MethodPost && req.URL.Path == w.collection {
		w.creates.Add(1)
	}
	if req.Method != http.MethodGet || req.URL.Path != w.object || !w.accepted.Load() || !w.holding.CompareAndSwap(false, true) {
		return false
	}
	// This read proves the provider received the create response. Holding it
	// keeps the object from settling before Terraform delivers the interrupt.
	close(w.waiting)
	<-req.Context().Done()
	return true
}

// interruptAcceptedCreate sends SIGINT once the provider starts reading the
// object after a successful create response. It returns the apply's output.
func interruptAcceptedCreate(t *testing.T, c *cliRun, watch *interruptedCreateWatch) string {
	t.Helper()
	var out bytes.Buffer
	apply := c.command("apply", "-auto-approve", "-no-color")
	apply.Stdout, apply.Stderr = &out, &out
	if err := apply.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	select {
	case <-watch.waiting:
	case <-ctx.Done():
		killErr := apply.Process.Kill()
		waitErr := apply.Wait()
		t.Fatalf("the provider never read %s after its create response: %v (kill: %v, wait: %v)\n%s", watch.object, ctx.Err(), killErr, waitErr, out.String())
	}
	if err := apply.Process.Signal(os.Interrupt); err != nil {
		killErr := apply.Process.Kill()
		waitErr := apply.Wait()
		t.Fatalf("interrupt: %v (kill: %v, wait: %v)", err, killErr, waitErr)
	}
	if err := checkInterruptedCreateResult(apply.Wait(), out.String()); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	return out.String()
}

func checkInterruptedCreateResult(err error, out string) error {
	var exited *exec.ExitError
	var ending string
	switch {
	case err == nil:
		// The CLI can finish the apply as it handles the interrupt.
		ending = "Apply complete!"
	case errors.As(err, &exited):
		ending = "execution halted"
	default:
		return fmt.Errorf("could not wait for the interrupted apply: %w", err)
	}
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	for _, want := range []string{"is still being created", "The run was interrupted while the", "State records it untainted", ending} {
		if !strings.Contains(flat, want) {
			return fmt.Errorf("the interrupted apply did not say %q", want)
		}
	}
	return nil
}

// `on_create_timeout` is local. Changing it on a settled object of every
// kind that takes it plans an in-place update that sends the platform
// nothing and records the new value, and the next plan is empty.
func TestAccLifecycle_OnCreateTimeoutChangesInPlace(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for kind, w := range waitingCreates() {
		if w.typeName == clusterType {
			continue // TestAccCluster_OnCreateTimeoutChangesInPlace
		}
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			name := "acc-policy-" + strings.ReplaceAll(kind, "_", "-")
			c := newCLIRun(t)
			var mu sync.Mutex
			var counting bool
			var writes []string
			proxyClusterRequests(t, c, nil, func(_ http.ResponseWriter, req *http.Request) bool {
				mu.Lock()
				defer mu.Unlock()
				if counting && req.Method != http.MethodGet && strings.HasPrefix(req.URL.Path, accProjectPath) {
					writes = append(writes, req.Method+" "+req.URL.Path)
				}
				return false
			})
			c.destroyOnCleanup()
			c.write(w.config(name, "acceptance", `"2m"`, ""))
			c.must("apply", "-auto-approve")
			mu.Lock()
			counting = true
			mu.Unlock()
			c.write(w.config(name, "acceptance", `"2m"`, keepCreate))
			mustSay(t, "the policy change", c.must("apply", "-auto-approve"), "0 added, 1 changed, 0 destroyed")
			if got := c.cliInstance(w.addr()).Attributes.OnCreateTimeout; got != "keep" {
				t.Errorf("saved timeout policy = %q, want keep", got)
			}
			mu.Lock()
			sent := slices.Clone(writes)
			counting = false
			mu.Unlock()
			if len(sent) > 0 {
				t.Errorf("the policy change sent the platform %v", sent)
			}
			c.must("plan", "-detailed-exitcode")
		})
	}
}

// The wait reads the object `active`, and the run is interrupted during the
// create's final read back. Nothing showed a failure or another identity, so
// the create is kept as a stopped wait keeps it, for the cluster and a file
// store, through the real CLI:
//
//  1. the interrupted apply exits nonzero and warns that the final read was
//     interrupted, with no untaint advice
//  2. state holds the row untainted, bound to the platform's UID, with
//     `state` unset until a refresh confirms readiness
//  3. a refresh-only plan changes only what keptRefreshGaps names
//  4. a plain apply, whose refresh reads it `active`, has nothing to do,
//     sends no second create and leaves the same UID `active`
func TestAccLifecycle_InterruptedFinalReadbackKeepsTheCreate(t *testing.T) {
	fakeOnly(t, "it holds the fake's answer to the final read back")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, kind := range []string{"cluster", "file_store"} {
		w := waitingCreates()[kind]
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			name := "acc-readback-" + strings.ReplaceAll(kind, "_", "-")
			at := w.path(name)
			c := newCLIRun(t)
			var sawActive, held atomic.Bool
			var creates atomic.Int32
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, at, func(row map[string]any) int {
					if row["state"] == "active" {
						sawActive.Store(true)
					}
					return http.StatusOK
				})
			}, func(_ http.ResponseWriter, req *http.Request) bool {
				if req.Method == http.MethodPost && req.URL.Path == path.Dir(at) {
					creates.Add(1)
				}
				if req.URL.Path != at || req.Method != http.MethodGet || !sawActive.Load() || !held.CompareAndSwap(false, true) {
					return false
				}
				<-req.Context().Done()
				return true
			})
			c.destroyOnCleanup()
			c.write(w.config(name, "acceptance", `"2m"`, ""))

			var out bytes.Buffer
			apply := c.command("apply", "-auto-approve", "-no-color")
			apply.Stdout, apply.Stderr = &out, &out
			if err := apply.Start(); err != nil {
				t.Fatal(err)
			}
			if !testwait.Within(t.Context(), time.Minute, 10*time.Millisecond, func(context.Context) bool { return held.Load() }) {
				t.Fatalf("the final read back was never held, and stopping the apply said: %v\n%s", apply.Process.Kill(), out.String())
			}
			if err := apply.Process.Signal(os.Interrupt); err != nil {
				t.Fatalf("interrupt: %v", err)
			}
			var exited *exec.ExitError
			if err := apply.Wait(); !errors.As(err, &exited) {
				t.Fatalf("the interrupted apply ended with %v, not a failure:\n%s", err, out.String())
			}
			mustSay(t, "the interrupted apply", out.String(), "final read was interrupted", "State records it untainted", "execution halted")
			if strings.Contains(out.String(), "terraform untaint") {
				t.Errorf("the interrupted apply still advises an untaint:\n%s", out.String())
			}
			got, uid := c.cliInstance(w.addr()), c.heldUID(w.addr())
			if got.Status != "" || got.Attributes.State != "" || uid == "" || uid != fakeUID(t, at) {
				t.Fatalf("after the interrupt, %s is in state as %q with state %q and UID %q, want untainted, no state and the platform's UID:\n%s",
					w.addr(), got.Status, got.Attributes.State, uid, c.must("state", "pull"))
			}
			requireKeptRefresh(t, c, w, name, "readback", kind)
			mustSay(t, "the apply after the interrupt", c.must("apply", "-auto-approve"),
				"Apply complete! Resources: 0 added, 0 changed, 0 destroyed.")
			if got, now := c.cliInstance(w.addr()), c.heldUID(w.addr()); got.Status != "" || got.Attributes.State != "active" || now != uid {
				t.Errorf("after the next apply, %s is %q with state %q and UID %q, want untainted, active and UID %q",
					w.addr(), got.Status, got.Attributes.State, now, uid)
			}
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
				t.Errorf("the plan after the next apply exited %d, want 0:\n%s", code, out)
			}
			if n := creates.Load(); n != 1 {
				t.Errorf("the workspace sent %d creates, want one", n)
			}
		})
	}
}

// A cluster kept under `keep` when its create timed out reads its VPC inside
// the reserve the wait leaves. Here the platform holds that lookup past the
// reserve. The apply still keeps the cluster, warns that `vpc` waits for the
// next refresh, and the refresh-only plan right after changes only `vpc`, to
// the VPC the platform lists as the cluster's.
func TestAccLifecycle_KeptClusterWarnsWhenItsVPCLookupOutlastsTheReserve(t *testing.T) {
	fakeOnly(t, "it holds the fake's answer to the VPC lookup")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	w := waitingCreates()["cluster"]
	name := "acc-keep-held-vpc-cluster"
	c := newCLIRun(t)
	var holding, held atomic.Bool
	var creates atomic.Int32
	holding.Store(true)
	proxyClusterRequests(t, c, nil, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodPost && req.URL.Path == path.Dir(w.path(name)) {
			creates.Add(1)
		}
		if !holding.Load() || req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/networking/vpcs") {
			return false
		}
		held.Store(true)
		<-req.Context().Done()
		return true
	})
	c.destroyOnCleanup()
	c.write(w.config(name, createsSlowly, `"1s"`, keepCreate))
	out := c.must("apply", "-auto-approve")
	holding.Store(false)
	if !held.Load() {
		t.Fatalf("the kept create never looked up its VPC:\n%s", out)
	}
	mustSay(t, "the apply whose VPC lookup was held", out, "is still being created",
		"Some of the kept cluster's fields wait for the next refresh", "state leaves `vpc` unset")
	uid := requireKeptRow(t, c, w, name, "the timeout")
	requireKeptRefresh(t, c, w, name, "timeout with the VPC lookup held", "cluster")
	c.write(w.config(name, createsSlowly, `"2m"`, keepCreate))
	requireResumed(t, c, w, uid)
	if n := creates.Load(); n != 1 {
		t.Errorf("the workspace sent %d creates, want one", n)
	}
}
