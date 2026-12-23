package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// holdReads answers the next n reads of cluster name with body, the cluster
// while its operation runs. The fake's own operation stands still meanwhile,
// as one that takes longer does, and settles on the reads after them.
func (tr *lifecycleTrace) holdReads(name string, body []byte, n int32) {
	var left atomic.Int32
	left.Store(n)
	tr.setIntercept(func(r *http.Request) func(http.ResponseWriter, *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != clusterAPIPath(name) || left.Add(-1) < 0 {
			return nil
		}
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(body); err != nil {
				tr.t.Error(err)
			}
		}
	})
}

// A labels and taints change waits out an operation the cluster is still
// running, as a scale does, then sends what still differs. When the operation
// is the same change, sent by an apply that was interrupted, the wait leaves
// nothing to send and the apply succeeds. When it is another client's change
// to another pool, the planned change goes out once it settles.
func TestAccCluster_PoolSetChangeWaitsOutARunningOperation(t *testing.T) {
	fakeOnly(t, "it holds the fake's node pool change in flight")
	t.Parallel()
	cases := map[string]struct {
		running string // the change in flight when the apply starts
		sends   bool
	}{
		"its-own-change": {`{"nodePools":[{"id":"cpu-workers","labels":{"role":"next"}}]}`, false},
		"another-change": {`{"nodePools":[{"id":"gpu-workers","labels":{"role":"gpu"}}]}`, true},
	}
	for _, label := range slices.Sorted(maps.Keys(cases)) {
		tc := cases[label]
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			name := "acc-pool-sets-busy-" + label
			s := &taintsScenario{t: t, tr: newLifecycleTrace(t, name), name: name, pool: "cpu-workers", ref: mixedVersionRef, display: "acceptance", count: 1}
			t.Cleanup(func() {
				s.tr.setIntercept(nil)
				if out, code := s.tr.c.runCode("destroy", "-auto-approve"); code != 0 {
					t.Errorf("destroy exited %d:\n%s", code, out)
				}
			})
			s.write(`labels = { role = "first" }`)
			s.command("apply", "-auto-approve")

			running, err := startPoolMetadataChange(name, tc.running)
			if err != nil {
				t.Fatal(err)
			}
			// More reads than the plan and the apply make before the change is sent.
			s.tr.holdReads(name, running, 8)
			s.write(`labels = { role = "next" }`)
			if code, writes := s.command("plan", "-detailed-exitcode", "-out=taints.tfplan"); code != 2 || len(writes) != 0 {
				t.Fatalf("the plan exited %d and sent %v, want 2 and nothing sent", code, writes)
			}
			// command fails the test when the apply exits non-zero.
			_, writes := s.command("apply", "taints.tfplan")
			sent := sentPoolMetadata(writes)
			want := patchBody(name, "202", `{"nodePools":[{"id":"cpu-workers","labels":{"role":"next"}}]}`)
			switch {
			case !tc.sends && len(sent) != 0:
				t.Errorf("the apply sent %v, want nothing: the change in flight already made it", sent)
			case tc.sends && (len(sent) != 1 || !regexp.MustCompile(want).MatchString(sent[0])):
				t.Errorf("the apply sent %v, want one write matching %s", sent, want)
			}
			if got := platformLabels(t, s); !maps.Equal(got, map[string]string{"role": "next"}) {
				t.Errorf("the platform's pool has labels %v, want the configured ones", got)
			}
			if code, writes := s.command("plan", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
				t.Errorf("the next plan exited %d and sent %v, want an empty plan", code, writes)
			}
		})
	}
}

// A saved upgrade plan shows each pool keeping the sets state records. A
// change another client made to them that the platform accepted and is still
// applying doesn't show in the cluster's read yet. The apply waits for it to
// settle before it checks the kept sets, then refuses as it does a change
// that had already settled, instead of recording the plan's sets over the
// platform's.
func TestAccCluster_PoolMetadataSavedUpgradeWaitsOutAChangeToAKeptSet(t *testing.T) {
	fakeOnly(t, "it holds the fake's node pool change in flight")
	t.Parallel()
	const name = "acc-pool-metadata-saved-upgrade-busy"
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	t.Cleanup(func() {
		p.tr.setIntercept(nil)
		p.command("destroy", "-auto-approve")
	})
	from, to := boundsVersion("gpu-chain", "dddddddd", 1), boundsVersion("gpu-chain", "dddddddd", 2)
	p.config(strings.Replace(poolConfig(name, from, 1), "node_count = 1", `node_count = 1, labels = { role = "base" }`, 1))
	p.must("apply", "-auto-approve")
	p.config(poolConfig(name, to, 1))
	p.must("plan", "-out=upgrade.tfplan")
	running, err := startPoolMetadataChange(name, `{"nodePools":[{"id":"workers","labels":{"role":"other"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	// The apply's first reads still show the cluster with the change running.
	p.tr.holdReads(name, running, 2)
	code, out, writes := p.command("apply", "upgrade.tfplan")
	if code != 1 || len(writes) != 0 || !strings.Contains(out, "changed since the plan") {
		t.Fatalf("the apply exited %d and sent %v, want a refusal before the upgrade:\n%s", code, writes, out)
	}
	p.expectLabels("after the refused apply", "workers", map[string]string{"role": "other"})
	if code, out, _ := p.command("plan", "-refresh-only", "-detailed-exitcode"); code != 0 {
		t.Errorf("the refresh-only plan after the refused apply exited %d, want state at the platform's sets:\n%s", code, out)
	}
}

func TestAccCluster_PoolMetadataUpgradeWaitCountsAgainstTheUpdateTimeout(t *testing.T) {
	fakeOnly(t, "it delays the fake's cluster reads during apply")
	t.Parallel()
	t.Run("admission-and-upgrade", testPoolUpgradeSharedWait)
	t.Run("slow-preflight", testPoolUpgradeSlowPreflight)
}

// Another client's operation and the upgrade each take six seconds. Apply
// sends the upgrade but stops waiting when the nine-second update ends.
func testPoolUpgradeSharedWait(t *testing.T) {
	const name, held = "acc-pool-metadata-upgrade-wait-timeout", 6 * time.Second
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	t.Cleanup(func() {
		p.tr.setIntercept(nil)
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	timed := func(n int) string {
		return strings.Replace(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", n), 1),
			"  node_pool", "  timeouts {\n    update = \"9s\"\n  }\n  node_pool", 1)
	}
	p.config(timed(1))
	p.must("apply", "-auto-approve")
	p.config(timed(2))
	p.must("plan", "-out=upgrade.tfplan")
	status, read, err := readFake(clusterAPIPath(name))
	var body map[string]json.RawMessage
	if err == nil && status == http.StatusOK {
		err = json.Unmarshal(read, &body)
	}
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading the cluster: %d %v", status, err)
	}
	body["state"] = json.RawMessage(`"updating"`)
	running, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	// Each hold answers the cluster's reads with body for 6s from the first
	// read it answers: first another client's operation, then the upgrade.
	var mu sync.Mutex
	var holding []byte
	var until time.Time
	hold := func(body []byte) {
		mu.Lock()
		holding, until = body, time.Time{}
		mu.Unlock()
	}
	hold(running)
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.Method != http.MethodPost || !strings.HasSuffix(resp.Request.URL.Path, "/upgrade") {
			return nil
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		hold(raw)
		return nil
	})
	p.tr.setIntercept(func(r *http.Request) func(http.ResponseWriter, *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != clusterAPIPath(name) {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		if until.IsZero() && holding != nil {
			until = time.Now().Add(held)
		}
		if holding == nil || time.Now().After(until) {
			holding = nil
			return nil
		}
		answer := holding
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(answer); err != nil {
				t.Error(err)
			}
		}
	})
	code, out, writes := p.command("apply", "upgrade.tfplan")
	p.tr.setIntercept(nil)
	p.tr.setEdit(nil)
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	if code != 1 || writeIndex(writes, http.MethodPost, "/upgrade") < 0 || !strings.Contains(flat, "as long as the timeout allows") {
		t.Errorf("the apply exited %d and sent %v, want the upgrade sent and the apply stopped at the 9s update timeout:\n%s", code, writes, out)
	}
}

// Hold the response past the two-second update deadline. A cancelled
// request releases the proxy immediately so cleanup can proceed.
func holdPoolResponse(resp *http.Response) {
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	select {
	case <-resp.Request.Context().Done():
	case <-timer.C:
	}
}

func testPoolUpgradeSlowPreflight(t *testing.T) {
	const name = "acc-pool-upgrade-slow-preflight"
	p := savedPoolUpgrade(t, name, "2s")
	var reads atomic.Int32
	var delayed atomic.Bool
	p.tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(_ map[string]any) int {
			// The apply's first cluster read verifies its identity. The
			// following preflight read must spend the update budget.
			if reads.Add(1) == 2 {
				delayed.Store(true)
				holdPoolResponse(resp)
			}
			return http.StatusOK
		})
	})
	started := time.Now()
	code, out, writes := p.command("apply", "upgrade.tfplan")
	elapsed := time.Since(started)
	p.tr.setEdit(nil)
	t.Logf("preflight reached=%t, apply exit=%d, writes=%v, elapsed=%s", delayed.Load(), code, writes, elapsed.Round(time.Millisecond))
	if !delayed.Load() || code != 1 || len(writes) != 0 || elapsed > 3500*time.Millisecond ||
		!strings.Contains(out, "context deadline exceeded") {
		t.Fatalf("want the preflight read to reach the update deadline with no writes:\n%s", out)
	}
}

func TestAccCluster_RecoveredUpdateAdmissionSharesTheUpdateTimeout(t *testing.T) {
	fakeOnly(t, "it delays the ClusterType read after accepting an active cluster")
	t.Parallel()
	const name = "acc-recovered-update-admission-timeout"
	p := newPoolRun(t, name)
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	p.config(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 1), 1))
	p.must("apply", "-auto-approve")
	target := poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 2), 1)
	p.config(strings.Replace(target, "  node_pool", "  timeouts { update = \"2s\" }\n  node_pool", 1))
	path := clusterAPIPath(name)
	p.tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			row["state"] = "creating"
			return http.StatusOK
		})
	})
	p.must("plan", "-out=upgrade.tfplan")
	p.tr.setEdit(nil)
	plan := parsePlan(t, p.tr.c.must("show", "-json", "upgrade.tfplan"))
	if state := pipelineRefreshedClusterState(t, "saved upgrade plan", plan); state != "creating" {
		t.Fatalf("saved cluster state is %q, want creating", state)
	}

	versions := "/v1/regions/" + accRegion + "/compute/cluster-types/gpu-chain/versions"
	var reads, lists atomic.Int32
	var active, delayed atomic.Bool
	p.tr.setEdit(func(resp *http.Response) error {
		// Terraform first rechecks the plan. Delay the version list from
		// Update's admission, after the provider has preflighted the cluster.
		if resp.Request.Method == http.MethodGet && resp.Request.URL.Path == versions && lists.Add(1) == 2 {
			delayed.Store(true)
			holdPoolResponse(resp)
		}
		return editClusterRead(resp, path, func(row map[string]any) int {
			if reads.Add(1) == 1 {
				active.Store(row["state"] == "active")
			}
			return http.StatusOK
		})
	})
	started := time.Now()
	code, out, writes := p.command("apply", "upgrade.tfplan")
	elapsed := time.Since(started)
	p.tr.setEdit(nil)
	t.Logf("saved state creating, active read=%t, admission reached=%t, apply exit=%d, writes=%v, elapsed=%s", active.Load(), delayed.Load(), code, writes, elapsed.Round(time.Millisecond))
	if !active.Load() || !delayed.Load() || code != 1 || len(writes) != 0 || elapsed >= 3500*time.Millisecond ||
		!strings.Contains(out, "Could not list the cluster type's versions") || !strings.Contains(out, "context deadline exceeded") {
		t.Fatalf("want admission to reach the update deadline with no writes:\n%s", out)
	}
}

func TestAccCluster_SatisfiedUpgradeAdoptsChangedKeptSets(t *testing.T) {
	fakeOnly(t, "it upgrades the cluster and changes its labels during a saved apply")
	t.Parallel()
	const name = "acc-satisfied-upgrade-kept-sets"
	p := savedPoolUpgrade(t, name, "")
	path := clusterAPIPath(name)
	versions := "/v1/regions/" + accRegion + "/compute/cluster-types/gpu-chain/versions"
	var lists atomic.Int32
	var changed atomic.Bool
	p.tr.setEdit(func(resp *http.Response) error {
		// After the plan recheck and admission, the upgrade loop
		// reads the old binding and replans. Its permit sees the new binding.
		if resp.Request.Method != http.MethodGet || resp.Request.URL.Path != versions || lists.Add(1) != 3 {
			return nil
		}
		if err := postFake(path+"/upgrade", `{}`); err != nil {
			return err
		}
		if !testwait.Retry(resp.Request.Context(), 200, 0, func(int) (bool, time.Duration) {
			status, raw, err := readFake(path)
			var cluster struct {
				State       string `json:"state"`
				ClusterType string `json:"clusterType"`
			}
			return err == nil && status == http.StatusOK && json.Unmarshal(raw, &cluster) == nil &&
				cluster.State == "active" && cluster.ClusterType == boundsVersion("gpu-chain", "dddddddd", 2), 20 * time.Millisecond
		}) {
			return fmt.Errorf("the other client's upgrade did not settle")
		}
		if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"other"}}]}`); err != nil {
			return err
		}
		changed.Store(true)
		return nil
	})
	code, out, writes := p.command("apply", "upgrade.tfplan")
	p.tr.setEdit(nil)
	t.Logf("external upgrade and label change settled=%t, apply exit=%d, writes=%v", changed.Load(), code, writes)
	if !changed.Load() || code != 0 || len(writes) != 0 {
		t.Fatalf("want the completed upgrade adopted without a write:\n%s", out)
	}
	p.expectLabels("after adopting the completed upgrade", "workers", map[string]string{"role": "other"})
	if code, out, writes := p.command("plan", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
		t.Fatalf("next plan exited %d and sent %v, want an empty plan:\n%s", code, writes, out)
	}
}

func TestAccCluster_PoolMetadataSavedUpgradeRechecksKeptSetsBeforeDispatch(t *testing.T) {
	fakeOnly(t, "it starts a second fake operation as the first settles")
	t.Parallel()
	const name = "acc-pool-metadata-upgrade-second-operation"
	p := savedPoolUpgrade(t, name, "")
	path := clusterAPIPath(name)
	running := busyPoolUpgradeRead(t, name)
	p.tr.holdReads(name, running, 2)
	var second atomic.Bool
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.URL.Path != path || resp.Request.Method != http.MethodGet || second.Load() {
			return nil
		}
		var active bool
		if err := editClusterRead(resp, path, func(row map[string]any) int {
			active = row["state"] == "active"
			return http.StatusOK
		}); err != nil || !active || !second.CompareAndSwap(false, true) {
			return err
		}
		body, err := startPoolMetadataChange(name, `{"nodePools":[{"id":"workers","labels":{"role":"other"}}]}`)
		if err != nil {
			return err
		}
		p.tr.holdReads(name, body, 1)
		return nil
	})
	code, out, writes := p.command("apply", "upgrade.tfplan")
	p.tr.setEdit(nil)
	p.tr.setIntercept(nil)
	p.expectLabels("after both operations", "workers", map[string]string{"role": "other"})
	refresh, refreshOut, _ := p.command("plan", "-refresh-only", "-detailed-exitcode")
	t.Logf("second operation started=%t, apply exit=%d, writes=%v, refresh exit=%d", second.Load(), code, writes, refresh)
	if !second.Load() || code != 1 || len(writes) != 0 || !strings.Contains(out, "changed since the plan") || refresh != 0 {
		t.Fatalf("want kept-set refusal and refreshed state, got apply:\n%s\nrefresh:\n%s", out, refreshOut)
	}
}

func savedPoolUpgrade(t *testing.T, name, timeout string) *poolRun {
	t.Helper()
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2")
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.tr.setIntercept(nil)
		p.command("destroy", "-auto-approve")
	})
	base := poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 1), 1)
	p.config(strings.Replace(base, "node_count = 1", `node_count = 1, labels = { role = "base" }`, 1))
	p.must("apply", "-auto-approve")
	target := poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 2), 1)
	if timeout != "" {
		target = strings.Replace(target, "  node_pool", fmt.Sprintf("  timeouts { update = %q }\n  node_pool", timeout), 1)
	}
	p.config(target)
	p.must("plan", "-out=upgrade.tfplan")
	return p
}

func busyPoolUpgradeRead(t *testing.T, name string) []byte {
	t.Helper()
	code, data, err := readFake(clusterAPIPath(name))
	if err != nil || code != http.StatusOK {
		t.Fatalf("initial cluster read: %d %v", code, err)
	}
	var row map[string]json.RawMessage
	if decodeErr := json.Unmarshal(data, &row); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	row["state"] = json.RawMessage(`"updating"`)
	data, err = json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAccCluster_SavedPoolMetadataChecksSetsAfterSettlement(t *testing.T) {
	fakeOnly(t, "it holds the fake's node pool change in flight")
	t.Parallel()
	for _, tc := range []struct {
		name, before, after, want string
		sends                     bool
	}{
		{"restores-saved-base", "outside", "base", "next", true},
		{"moves-away-from-planned-sets", "next", "outside", "outside", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-pool-sets-" + tc.name
			p := newPoolRun(t, name)
			t.Cleanup(func() {
				p.tr.setIntercept(nil)
				p.command("destroy", "-auto-approve")
			})
			base := poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 1), 1)
			config := func(role string) string {
				return strings.Replace(base, "node_count = 1", fmt.Sprintf(`node_count = 1, labels = { role = %q }`, role), 1)
			}
			patch := func(role string) string {
				return fmt.Sprintf(`{"nodePools":[{"id":"workers","labels":{"role":%q}}]}`, role)
			}
			p.config(config("base"))
			p.must("apply", "-auto-approve")
			p.config(config("next"))
			p.must("plan", "-out=labels.tfplan")
			if err := changePoolMetadataOutOfBand(name, patch(tc.before)); err != nil {
				t.Fatal(err)
			}
			running, err := startPoolMetadataChange(name, patch(tc.after))
			if err != nil {
				t.Fatal(err)
			}
			p.tr.holdReads(name, running, 5)
			code, out, writes := p.command("apply", "labels.tfplan")
			p.tr.setIntercept(nil)
			if tc.sends {
				if code != 0 || len(writes) != 1 || len(sentPoolMetadata(writes)) != 1 {
					t.Fatalf("apply exited %d and sent %v, want one PATCH after the saved base is restored:\n%s", code, writes, out)
				}
			} else if code != 1 || len(writes) != 0 || !strings.Contains(out, "changed after the plan") {
				t.Fatalf("apply exited %d and sent %v, want a refusal after the running change settles:\n%s", code, writes, out)
			}
			p.expectLabels("after settlement and apply", "workers", map[string]string{"role": tc.want})
		})
	}
}

func TestAccCluster_PoolMetadataRunningFailureEventsShareTheUpdateTimeout(t *testing.T) {
	fakeOnly(t, "it delays the fake's event response for a failed operation")
	t.Parallel()
	const name = "acc-pool-upgrade-slow-failure-events"
	p := savedPoolUpgrade(t, name, "2s")
	path := clusterAPIPath(name)
	var reads atomic.Int32
	var eventRead atomic.Bool
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.URL.Path == path+"/runtime/events" &&
			resp.Request.URL.Query().Has("level") && eventRead.CompareAndSwap(false, true) {
			holdPoolResponse(resp)
		}
		return editClusterRead(resp, path, func(row map[string]any) int {
			switch reads.Add(1) {
			case 1:
			case 2:
				row["state"] = "updating"
			default:
				row["state"] = "failed"
				row["stateReason"] = "CANCELLED"
			}
			return http.StatusOK
		})
	})
	started := time.Now()
	code, out, writes := p.command("apply", "upgrade.tfplan")
	elapsed := time.Since(started)
	p.tr.setEdit(nil)
	t.Logf("failure events reached=%t, apply exit=%d, writes=%v, elapsed=%s", eventRead.Load(), code, writes, elapsed.Round(time.Millisecond))
	if !eventRead.Load() || code != 1 || len(writes) != 0 || elapsed > 3500*time.Millisecond ||
		!strings.Contains(out, "The cluster did not settle before the upgrade") || !strings.Contains(out, "CANCELLED") {
		t.Fatalf("want the running operation's failure within the update deadline, with no writes:\n%s", out)
	}
}
