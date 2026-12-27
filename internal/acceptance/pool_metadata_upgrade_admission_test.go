package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// expectCleanRefresh checks that a refresh-only plan finds nothing to record:
// state already holds what the platform reports.
func (p *poolRun) expectCleanRefresh(when string) {
	p.t.Helper()
	if code, out, _ := p.command("plan", "-refresh-only", "-detailed-exitcode"); code != 0 {
		p.t.Errorf("%s: the refresh-only plan exited %d, want 0:\n%s", when, code, out)
	}
}

// writeIndex is the place in writes of the first one that has every part, or
// -1 when none does.
func writeIndex(writes []string, parts ...string) int {
	return slices.IndexFunc(writes, func(w string) bool {
		for _, part := range parts {
			if !strings.Contains(w, part) {
				return false
			}
		}
		return true
	})
}

// A saved upgrade plan that leaves out written taints, as the argument or
// with the whole `node_pool`, clears them: it sends one empty set before the
// upgrade, and the plan's empty `effective_taints` is that write's outcome,
// not a set the upgrade keeps. Taints another client changes after the plan
// are refused by the write's own check against the sets the plan was made
// from, with nothing sent.
func TestAccCluster_PoolMetadataSavedUpgradeClearsOwnedTaints(t *testing.T) {
	fakeOnly(t, "it changes the fake cluster's pool sets between plan and apply")
	t.Parallel()
	for _, mode := range []string{"taints-left-out", "node-pool-left-out", "taints-changed-after-plan"} {
		t.Run(mode, func(t *testing.T) {
			name := "acc-pool-metadata-upgrade-clear-" + mode
			p := newPoolRun(t, name)
			p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
			version := func(n int) string { return boundsVersion("gpu-chain", "dddddddd", n) }
			withTaints := strings.Replace(poolConfig(name, version(1), 1), "node_count = 1",
				`node_count = 1, taints = [{ key = "z", effect = "NoSchedule" }, { key = "a", effect = "NoExecute" }]`, 1)
			t.Cleanup(func() { p.command("destroy", "-auto-approve") })
			p.config(withTaints)
			p.must("apply", "-auto-approve")
			target := poolConfig(name, version(2), 1)
			if mode == "node-pool-left-out" {
				target = strings.Split(target, "  node_pool =")[0] + "}\n"
			}
			p.config(target)
			p.must("plan", "-out=upgrade.tfplan")
			if mode == "taints-changed-after-plan" {
				if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","taints":[{"key":"outside","effect":"NoSchedule"}]}]}`); err != nil {
					t.Fatal(err)
				}
				code, out, writes := p.command("apply", "upgrade.tfplan")
				if code != 1 || len(writes) != 0 || !strings.Contains(strings.Join(strings.Fields(out), " "), "no longer the ones this plan was made from") {
					t.Fatalf("the apply exited %d and sent %v, want a refusal before anything is sent:\n%s", code, writes, out)
				}
				return
			}
			code, out, writes := p.command("apply", "upgrade.tfplan")
			if code != 0 {
				t.Fatalf("the saved plan exited %d after sending %v, want 0:\n%s", code, writes, out)
			}
			patches := sentPoolMetadata(writes)
			if len(patches) != 1 || !strings.Contains(patches[0], `"taints":[]`) {
				t.Errorf("removing the written taints sent %v, want one empty set", patches)
			}
			cleared, upgrade := writeIndex(writes, http.MethodPatch, `"taints":[]`), writeIndex(writes, http.MethodPost, "/upgrade")
			if cleared < 0 || upgrade < 0 || cleared > upgrade {
				t.Errorf("the writes were %v, want the empty set sent before the upgrade", writes)
			}
			p.expectCleanRefresh("after the upgrade")
		})
	}
}

// A saved upgrade plan shows a pool keeping the sets state records. When the
// apply's read before the upgrade leaves that pool out, those sets can't be
// checked against the platform's, so the apply refuses with nothing sent
// instead of recording the plan's sets over a change it couldn't see.
func TestAccCluster_PoolMetadataSavedUpgradeSparseReadOfAKeptPool(t *testing.T) {
	fakeOnly(t, "it omits a pool from one cluster read during the apply")
	t.Parallel()
	const name = "acc-pool-metadata-upgrade-sparse-kept"
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	p.config(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 1), 1))
	p.must("apply", "-auto-approve")
	p.config(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 2), 1))
	p.must("plan", "-out=upgrade.tfplan")
	if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"outside"}}]}`); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	omit := omitPool(name, "workers")
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.URL.Path == clusterAPIPath(name) && resp.Request.Method == http.MethodGet &&
			resp.StatusCode == http.StatusOK && reads.Add(1) == 2 {
			return omit(resp)
		}
		return nil
	})
	code, out, writes := p.command("apply", "upgrade.tfplan")
	p.tr.setEdit(nil)
	if code != 1 || len(writes) != 0 || !strings.Contains(out, "didn't report") {
		t.Fatalf("the apply exited %d after %d reads and sent %v, want the unreported-pool refusal with nothing sent:\n%s",
			code, reads.Load(), writes, out)
	}
	p.expectLabels("after the refused apply", "workers", map[string]string{"role": "outside"})
}

// An upgrade plan read version 2 as available, so the `system` pool it adds
// first appears there with no labels, and its configured empty sets need no
// write. When version 2 is deprecated by the time the apply takes the step,
// the route skips it and the pool would first appear at version 3 with
// `role = "v3"`. The apply refuses before that step, with nothing sent,
// however late during the apply the route changed.
func TestAccCluster_PoolMetadataUpgradeRouteChangesBeforeDispatch(t *testing.T) {
	fakeOnly(t, "it changes a fake version's status between the reads of one apply")
	t.Parallel()
	for available := int32(0); available <= 4; available++ {
		t.Run(fmt.Sprintf("listed-available-%d-times", available), func(t *testing.T) {
			name := fmt.Sprintf("acc-pool-metadata-route-change-%d", available)
			p := newPoolRun(t, name)
			p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
			version := func(n int) string { return boundsVersion("gpu-poolgrow-skip", "aeaeaeae", n) }
			base := poolConfig(name, version(1), 2)
			t.Cleanup(func() {
				p.tr.setEdit(nil)
				p.config(base)
				p.command("destroy", "-auto-approve")
			})
			p.config(base)
			p.must("apply", "-auto-approve")
			p.config(strings.Replace(poolConfig(name, version(3), 2), "node_pool = {",
				"node_pool = {\n    system = { node_count = 1, labels = {}, taints = [] }", 1))
			versions := fmt.Sprintf("/v1/regions/%s/compute/cluster-types/gpu-poolgrow-skip/versions", accRegion)
			secondAvailable := func(resp *http.Response) error {
				return editClusterRead(resp, versions, func(row map[string]any) int {
					listed, ok := row["versions"].([]any)
					if !ok {
						return http.StatusOK
					}
					for _, raw := range listed {
						if v, ok := raw.(map[string]any); ok && v["version"] == float64(2) {
							v["status"] = "available"
						}
					}
					return http.StatusOK
				})
			}
			p.tr.setEdit(secondAvailable)
			p.must("plan", "-out=route.tfplan")
			var lists atomic.Int32
			p.tr.setEdit(func(resp *http.Response) error {
				if resp.Request.URL.Path == versions && resp.Request.Method == http.MethodGet && lists.Add(1) <= available {
					return secondAvailable(resp)
				}
				return nil
			})
			code, out, writes := p.command("apply", "route.tfplan")
			p.tr.setEdit(nil)
			if code != 1 || len(writes) != 0 || !strings.Contains(out, "pool the upgrade adds") {
				t.Fatalf("the apply exited %d after %d version lists and sent %v, want the added-pool refusal with nothing sent:\n%s",
					code, lists.Load(), writes, out)
			}
		})
	}
}

// A create that reaches its default timeout leaves a tainted row. The pool
// sets it planned unknown are recorded from the last read that proved the
// cluster, with no request after the deadline, so a refresh-only plan
// doesn't report them as changed.
func TestAccCluster_PoolMetadataTaintedCreateRecordsTheReadSets(t *testing.T) {
	fakeOnly(t, "it uses the fake's slow create")
	t.Parallel()
	const name = "acc-pool-metadata-tainted-create"
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	t.Cleanup(func() { p.command("destroy", "-auto-approve") })
	p.config(importedFailed(name, createsSlowly, "  timeouts { create = \"2s\" }\n"))
	if code, out, _ := p.command("apply", "-auto-approve"); code != 1 {
		t.Fatalf("the slow create exited %d, want 1:\n%s", code, out)
	}
	if got := p.tr.c.cliInstance(clusterAddr); got.Status != "tainted" {
		t.Fatalf("the create left a %q row, want a tainted one", got.Status)
	}
	code, out, _ := p.command("plan", "-refresh-only", "-no-color")
	if code != 0 {
		t.Fatalf("the refresh-only plan exited %d:\n%s", code, out)
	}
	for _, field := range []string{"labels", "effective_taints"} {
		if regexp.MustCompile(`(?m)^\s*[~+-] ` + field + `\b`).MatchString(out) {
			t.Errorf("the refresh-only plan reports the pools' `%s` as changed:\n%s", field, out)
		}
	}
}

// recordedPools is the IDs of the pools Terraform state records for the cluster.
func (p *poolRun) recordedPools() []string {
	p.t.Helper()
	var shown struct {
		Values struct {
			RootModule struct {
				Resources []struct {
					Address string
					Values  struct {
						NodePool map[string]json.RawMessage `json:"node_pool"`
					}
				}
			} `json:"root_module"`
		}
	}
	if err := json.Unmarshal([]byte(p.tr.c.must("show", "-json")), &shown); err != nil {
		p.t.Fatal(err)
	}
	for _, r := range shown.Values.RootModule.Resources {
		if r.Address == clusterAddr {
			return slices.Sorted(maps.Keys(r.Values.NodePool))
		}
	}
	p.t.Fatalf("state has no %s", clusterAddr)
	return nil
}

// An upgrade plan read version 2 as available, so the `system` pool it adds
// first appears there. Version 2 is deprecated by the time the apply reads
// the route for its first step, after it recorded the cluster it found, so
// the apply refuses with nothing sent. The cluster never got the pool, and
// state doesn't record it. Once version 2 is available again, a new plan
// finishes the upgrade, and a refresh-only plan finds nothing to record.
func TestAccCluster_PoolMetadataUpgradeRetriesAfterARouteRefusal(t *testing.T) {
	fakeOnly(t, "it changes a fake version's status between the reads of one apply")
	t.Parallel()
	const name = "acc-pool-metadata-route-retry"
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	version := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
	base := poolConfig(name, version(1), 2)
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.config(base)
		p.command("destroy", "-auto-approve")
	})
	p.config(base)
	p.must("apply", "-auto-approve")
	p.config(strings.Replace(poolConfig(name, version(3), 2), "node_pool = {",
		"node_pool = {\n    system = { node_count = 1, labels = {} }", 1))
	p.must("plan", "-out=route.tfplan")
	versions := fmt.Sprintf("/v1/regions/%s/compute/cluster-types/gpu-poolgrow/versions", accRegion)
	var settling, changed atomic.Bool
	// The upgrade waits for the cluster to settle before its first step, and
	// that wait reads the cluster's runtime events. Every version list from
	// then on is a step's route, read after admission.
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.Method == http.MethodGet && resp.Request.URL.Path == clusterAPIPath(name)+"/runtime/events" {
			settling.Store(true)
		}
		if resp.Request.URL.Path != versions || !settling.Load() {
			return nil
		}
		return editClusterRead(resp, versions, func(row map[string]any) int {
			listed, ok := row["versions"].([]any)
			if !ok {
				return http.StatusOK
			}
			for _, raw := range listed {
				if v, ok := raw.(map[string]any); ok && v["version"] == float64(2) {
					v["status"] = "deprecated"
					changed.Store(true)
				}
			}
			return http.StatusOK
		})
	})
	code, out, writes := p.command("apply", "route.tfplan")
	p.tr.setEdit(nil)
	if code != 1 || len(writes) != 0 || !changed.Load() || !strings.Contains(out, "pool the upgrade adds") {
		t.Fatalf("the apply exited %d and sent %v, with the route changed before its first step: %t. "+
			"Want the added-pool refusal with nothing sent:\n%s", code, writes, changed.Load(), out)
	}
	pools, err := platformPools(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, added := pools["system"]; added {
		t.Fatal("the refused apply sent nothing, but the platform has a system pool")
	}
	if got := p.recordedPools(); slices.Contains(got, "system") {
		t.Errorf("after the refused apply state records pools %v, but the platform never added system", got)
	}
	p.must("plan", "-out=retry.tfplan")
	code, out, writes = p.command("apply", "retry.tfplan")
	if code != 0 {
		t.Fatalf("with the route back, the new plan's apply exited %d after sending %v, want 0:\n%s", code, writes, out)
	}
	if got := p.recordedPools(); !slices.Contains(got, "system") {
		t.Errorf("after the upgrade state records pools %v, want system among them", got)
	}
	p.expectLabels("after the upgrade", "system", map[string]string{})
	p.expectCleanRefresh("after the upgrade")
}

// A saved upgrade plan shows a pool keeping the sets state records. When the
// apply's read before the upgrade leaves out the whole `nodePools` field, none
// of those sets can be checked against the platform's, so the apply refuses
// with nothing sent, as it does when the read leaves out one such pool.
func TestAccCluster_PoolMetadataSavedUpgradeReadWithoutNodePools(t *testing.T) {
	fakeOnly(t, "it removes the pools from one cluster read during the apply")
	t.Parallel()
	const name = "acc-pool-metadata-upgrade-no-pools"
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	p.config(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 1), 1))
	p.must("apply", "-auto-approve")
	p.config(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 2), 1))
	p.must("plan", "-out=upgrade.tfplan")
	if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"outside"}}]}`); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.URL.Path != clusterAPIPath(name) || resp.Request.Method != http.MethodGet ||
			resp.StatusCode != http.StatusOK || reads.Add(1) != 2 {
			return nil
		}
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			delete(row, "nodePools")
			return http.StatusOK
		})
	})
	code, out, writes := p.command("apply", "upgrade.tfplan")
	p.tr.setEdit(nil)
	if code != 1 || len(writes) != 0 || !strings.Contains(out, "didn't report") {
		t.Fatalf("the apply exited %d after %d reads and sent %v, want the unreported-pool refusal with nothing sent:\n%s",
			code, reads.Load(), writes, out)
	}
	p.expectLabels("after the refused apply", "workers", map[string]string{"role": "outside"})
}

// A create that reaches its default timeout records the pool sets its last
// proving read reported, even when that read carries a CA certificate the
// provider can't decode. The pools' sets don't depend on it. A refresh-only
// plan then reports no pool set as changed.
func TestAccCluster_PoolMetadataTaintedCreateRecordsSetsBesideAMalformedCA(t *testing.T) {
	fakeOnly(t, "it uses the fake's slow create and rewrites its cluster reads")
	t.Parallel()
	const name = "acc-pool-metadata-tainted-bad-ca"
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	p.config(importedFailed(name, createsSlowly, "  timeouts { create = \"2s\" }\n"))
	var reads atomic.Int32
	p.tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			reads.Add(1)
			row["controlPlane"] = map[string]any{"endpoint": map[string]any{"caCertificate": "not-a-certificate"}}
			return http.StatusOK
		})
	})
	code, out, _ := p.command("apply", "-auto-approve")
	p.tr.setEdit(nil)
	if code != 1 || reads.Load() == 0 || !strings.Contains(out, "still being created") {
		t.Fatalf("the slow create exited %d after %d cluster reads, want its timeout:\n%s", code, reads.Load(), out)
	}
	if got := p.tr.c.cliInstance(clusterAddr); got.Status != "tainted" {
		t.Fatalf("the create left a %q row, want a tainted one", got.Status)
	}
	code, out, _ = p.command("plan", "-refresh-only", "-no-color")
	if code != 0 {
		t.Fatalf("the refresh-only plan exited %d:\n%s", code, out)
	}
	for _, field := range []string{"labels", "effective_taints"} {
		if regexp.MustCompile(`(?m)^\s*[~+-] ` + field + `\b`).MatchString(out) {
			t.Errorf("the refresh-only plan reports the pools' `%s` as changed:\n%s", field, out)
		}
	}
}
