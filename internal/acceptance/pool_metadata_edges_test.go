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
	"sync/atomic"
	"testing"
)

// parentRemoved is the cluster's configuration without the pool's entry, or
// without the whole `node_pool` argument.
func (s *taintsScenario) parentRemoved(whole bool) string {
	if whole {
		return formatHCL(fmt.Sprintf("resource %q \"test\" {\n  id           = %q\n  cluster_type = %q\n  display_name = %q\n}\n",
			clusterType, s.name, s.ref, s.display))
	}
	return formatHCL(strings.Replace(poolMetadataConfig(s.name, s.display, nil), mixedTypeRef, s.ref, 1))
}

// Removing a pool's entry from `node_pool`, or the whole argument, clears the
// taints the configuration wrote, as removing `taints` with the entry kept
// does: one PATCH sends the empty set. The pool's labels stay, as removing
// `labels` leaves them. A pool whose taints were never written keeps its
// ClusterType's defaults and sends nothing.
func TestAccCluster_PoolTaintsClearedWithTheirParent(t *testing.T) {
	fakeOnly(t, "it reads each pool's taints back from the fake")
	t.Parallel()
	cases := map[string]struct {
		whole, written bool
	}{
		"pool-entry":               {false, true},
		"node-pool":                {true, true},
		"pool-entry-never-written": {false, false},
		"node-pool-never-written":  {true, false},
	}
	for _, label := range slices.Sorted(maps.Keys(cases)) {
		tc := cases[label]
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			name := "acc-taints-parent-" + label
			s := &taintsScenario{t: t, tr: newLifecycleTrace(t, name), name: name, pool: "cpu-workers", ref: mixedTypeRef, display: "acceptance", count: 1}
			before := []string{"dedicated=cpu:NoSchedule"}
			if !tc.written {
				s.pool, s.ref = accWorkerPool, clusterTypeRef
				before = []string{"accelerator:NoExecute", "gpu=reserved:NoSchedule"}
				s.write("")
			} else {
				s.write(`labels = { role = "cpu" }, ` + writtenTaints)
			}
			t.Cleanup(func() { s.tr.c.runCode("destroy", "-auto-approve") })
			s.command("apply", "-auto-approve")
			labels := platformLabels(t, s)
			s.tr.c.write(s.parentRemoved(tc.whole))
			code, writes := s.command("plan", "-detailed-exitcode", "-out=taints.tfplan")
			if len(writes) != 0 || tc.written && code != 2 {
				t.Errorf("the plan exited %d and sent %v, want 2 and nothing", code, writes)
			}
			_, writes = s.command("apply", "taints.tfplan")
			var want []string
			if tc.written {
				want = []string{taintsPatch(s.name, s.pool, "[]")}
			}
			if got := sentPoolMetadata(writes); len(got) != len(want) || len(want) == 1 && !regexp.MustCompile(want[0]).MatchString(got[0]) {
				t.Errorf("the apply sent %v, want one write matching %v", got, want)
			}
			after := before
			if tc.written {
				after = []string{}
			}
			if got := s.platform(); !slices.Equal(got, after) {
				t.Errorf("the platform's pool has taints %v, want %v", got, after)
			}
			if got := platformLabels(t, s); !maps.Equal(got, labels) {
				t.Errorf("the platform's pool labels went from %v to %v, want them kept", labels, got)
			}
			if code, writes := s.command("plan", "-refresh-only", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
				t.Errorf("the refresh-only plan exited %d and sent %v, want an empty plan", code, writes)
			}
			if code, writes := s.command("plan", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
				t.Errorf("the next plan exited %d and sent %v, want an empty plan", code, writes)
			}
		})
	}
}

func platformLabels(t *testing.T, s *taintsScenario) map[string]string {
	t.Helper()
	pools, err := platformPools(s.name)
	if err != nil {
		t.Fatal(err)
	}
	return pools[s.pool].Labels
}

// Replacing a cluster for a new ID is its create, checked against the
// ClusterType it is created from. The old cluster's taints, with a key
// reserved on its machines, don't refuse the new cluster's labels.
func TestAccCluster_PoolMetadataIDReplacementIsACreate(t *testing.T) {
	fakeOnly(t, "it uses the fake's legacy reserved taint marker")
	t.Parallel()
	const name, next = "acc-pool-metadata-old-id", "acc-pool-metadata-new-id"
	p := newPoolRun(t, name)
	t.Cleanup(func() {
		p.command("destroy", "-auto-approve")
	})
	p.config(poolMetadataConfig(name, "fake-legacy-reserved-taint", map[string]string{"cpu-workers": "node_count = 1"}))
	p.must("apply", "-auto-approve")
	config := poolMetadataConfig(next, "acceptance", map[string]string{"cpu-workers": `node_count = 1, labels = { role = "next" }`})
	p.config(strings.Replace(config, "node_pool", "allow_replace = true\n  node_pool", 1))
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 2 {
		t.Fatalf("the replacement plan exited %d, want 2:\n%s", code, out)
	}
	writes := p.must("apply", "-auto-approve")
	if len(writes) < 2 || !strings.HasPrefix(writes[0], http.MethodDelete) || !strings.Contains(strings.Join(writes, "\n"), `"labels":{"role":"next"}`) {
		t.Errorf("the replacement sent %v, want a delete and a create with the labels", writes)
	}
	pools, err := platformPools(next)
	if err != nil || pools["cpu-workers"].Labels["role"] != "next" {
		t.Errorf("the new cluster's pools are %v, %v", pools, err)
	}
}

// A configured taint set whose value resolves during apply isn't an
// omission: the plan doesn't refuse a labels change for keeping the pool's
// reserved taints, and the apply sends both sets in one PATCH.
func TestAccCluster_PoolMetadataLateBoundCounterpart(t *testing.T) {
	fakeOnly(t, "it uses the fake's legacy reserved taint marker")
	t.Parallel()
	const name, display = "acc-pool-metadata-late-taints", "fake-legacy-reserved-taint"
	p := newPoolRun(t, name)
	t.Cleanup(func() { p.command("destroy", "-auto-approve") })
	p.config(poolMetadataConfig(name, display, map[string]string{"cpu-workers": "node_count = 1"}))
	p.must("apply", "-auto-approve")
	config := poolMetadataConfig(name, display, map[string]string{
		"cpu-workers": `node_count = 1, labels = { role = "next" }, taints = [{ key = "replacement", value = terraform_data.replacement.output, effect = "NoSchedule" }]`,
	})
	p.config(config + "\nresource \"terraform_data\" \"replacement\" {\n  input = \"custom\"\n}\n")
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 2 {
		t.Fatalf("the plan exited %d, want 2:\n%s", code, out)
	}
	writes := sentPoolMetadata(p.must("apply", "-auto-approve"))
	want := patchBody(name, "202", `{"nodePools":[{"id":"cpu-workers","labels":{"role":"next"},"taints":[{"effect":"NoSchedule","key":"replacement","value":"custom"}]}]}`)
	if len(writes) != 1 || !regexp.MustCompile(want).MatchString(writes[0]) {
		t.Errorf("the apply sent %v, want one PATCH with both sets", writes)
	}
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 0 {
		t.Errorf("the next plan exited %d, want 0:\n%s", code, out)
	}
}

// Explicit empty sets for a pool an upgrade adds, whose target ClusterType
// gives it none, write nothing, so the upgrade plans and applies with them.
func TestAccCluster_PoolMetadataUpgradeAddsAPoolAtItsDefaults(t *testing.T) {
	fakeOnly(t, "it uses a fake type whose second version adds a pool")
	t.Parallel()
	const name = "acc-pool-metadata-upgrade-defaults"
	p := newPoolRun(t, name)
	// An earlier or unknown version can't confirm the added pool's count.
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	t.Cleanup(func() { p.command("destroy", "-auto-approve") })
	p.config(poolConfig(name, boundsVersion("gpu-poolgrow", "eeeeeeee", 1), 2))
	p.must("apply", "-auto-approve")
	p.config(strings.Replace(poolConfig(name, boundsVersion("gpu-poolgrow", "eeeeeeee", 2), 2),
		"node_pool = {", "node_pool = {\n    system = { node_count = 1, labels = {}, taints = [] }", 1))
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 2 {
		t.Fatalf("the upgrade plan exited %d, want 2:\n%s", code, out)
	}
	if writes := sentPoolMetadata(p.must("apply", "-auto-approve")); len(writes) != 0 {
		t.Errorf("the upgrade sent pool sets %v, want none", writes)
	}
	pools, err := platformPools(name)
	if err != nil || len(pools["system"].Labels) != 0 || len(pools["system"].Taints) != 0 {
		t.Errorf("the added pool is %+v, %v, want no labels or taints", pools["system"], err)
	}
	for _, args := range [][]string{{"plan", "-refresh-only", "-detailed-exitcode"}, {"plan", "-detailed-exitcode"}} {
		if code, out, _ := p.command(args...); code != 0 {
			t.Errorf("%v exited %d, want 0:\n%s", args, code, out)
		}
	}
}

// The saved-base check uses the write permit's read, the last before the
// PATCH: a set another client changed after the apply's confirmation read
// is refused, not overwritten.
func TestAccCluster_SavedPlanPoolMetadataPermitRead(t *testing.T) {
	fakeOnly(t, "it changes a pool's labels through the fake during the apply")
	t.Parallel()
	const name = "acc-pool-metadata-permit"
	p := newPoolRun(t, name)
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	p.config(workersLabelsConfig(name, `{ role = "base" }`, 2))
	p.must("apply", "-auto-approve")
	p.config(workersLabelsConfig(name, `{ role = "planned" }`, 2))
	p.must("plan", "-out=labels.tfplan")
	var reads atomic.Int32
	var injected atomic.Bool
	// The second read is the confirmation just before the write. Another
	// client's change lands after it, so only the permit's read sees it.
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.URL.Path != clusterAPIPath(name) || resp.Request.Method != http.MethodGet || resp.StatusCode != http.StatusOK {
			return nil
		}
		if reads.Add(1) == 2 {
			err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"other"}}]}`)
			injected.Store(err == nil)
			return err
		}
		return nil
	})
	code, out, writes := p.command("apply", "labels.tfplan")
	p.tr.setEdit(nil)
	if !injected.Load() {
		t.Fatal("the other client's change wasn't made")
	}
	if code != 1 || len(sentPoolMetadata(writes)) != 0 || !strings.Contains(out, "changed since the plan") {
		t.Errorf("the apply exited %d and sent %v, want a refusal and no PATCH:\n%s", code, sentPoolMetadata(writes), out)
	}
	p.expectLabels("after the refused apply", "workers", map[string]string{"role": "other"})
}

// omitPool drops one pool from each read of the cluster, as a sparse
// response would.
func omitPool(name, pool string) func(*http.Response) error {
	return func(resp *http.Response) error {
		if resp.Request.Method != http.MethodGet || resp.Request.URL.Path != clusterAPIPath(name) || resp.StatusCode != http.StatusOK {
			return nil
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		var body map[string]json.RawMessage
		var pools []map[string]json.RawMessage
		if err = json.Unmarshal(raw, &body); err != nil {
			return err
		}
		if err = json.Unmarshal(body["nodePools"], &pools); err != nil {
			return err
		}
		pools = slices.DeleteFunc(pools, func(p map[string]json.RawMessage) bool { return string(p["id"]) == `"`+pool+`"` })
		if body["nodePools"], err = json.Marshal(pools); err != nil {
			return err
		}
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		resp.Header.Del("Content-Length")
		return nil
	}
}

// An apply whose reads don't report a pool it would change can't verify the
// change, so it fails and sends nothing instead of reporting success.
func TestAccCluster_PoolMetadataUnreportedPoolFails(t *testing.T) {
	fakeOnly(t, "it edits the fake's responses")
	t.Parallel()
	const name = "acc-pool-metadata-unreported"
	p := newPoolRun(t, name)
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	p.config(workersLabelsConfig(name, `{ role = "old" }`, 2))
	p.must("apply", "-auto-approve")
	p.config(workersLabelsConfig(name, `{ role = "new" }`, 2))
	p.must("plan", "-out=labels.tfplan")
	p.tr.setEdit(omitPool(name, "workers"))
	code, out, writes := p.command("apply", "labels.tfplan")
	p.tr.setEdit(nil)
	if code != 1 || len(sentPoolMetadata(writes)) != 0 || !strings.Contains(out, "didn't report") {
		t.Errorf("the apply exited %d and sent %v, want a failure and no PATCH:\n%s", code, sentPoolMetadata(writes), out)
	}
	p.expectLabels("after the failed apply", "workers", map[string]string{"role": "old"})
}

// The same holds after the change: when the reads that follow the PATCH
// don't report the pool it changed, the apply can't confirm the pool's set,
// so it fails instead of reporting success.
func TestAccCluster_PoolMetadataUnreportedAfterTheChangeFails(t *testing.T) {
	fakeOnly(t, "it edits the fake's responses")
	t.Parallel()
	const name = "acc-pool-metadata-unreported-after"
	p := newPoolRun(t, name)
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	p.config(workersLabelsConfig(name, `{ role = "old" }`, 2))
	p.must("apply", "-auto-approve")
	p.config(workersLabelsConfig(name, `{ role = "new" }`, 2))
	p.must("plan", "-out=labels.tfplan")
	var patched atomic.Bool
	omit := omitPool(name, "workers")
	p.tr.setEdit(func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPatch && resp.Request.URL.Path == clusterAPIPath(name) {
			patched.Store(true)
		}
		if !patched.Load() {
			return nil
		}
		return omit(resp)
	})
	code, out, writes := p.command("apply", "labels.tfplan")
	p.tr.setEdit(nil)
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	if code != 1 || len(sentPoolMetadata(writes)) != 1 || !strings.Contains(flat, `pools "workers" after the change, so it can't be confirmed`) {
		t.Errorf("the apply exited %d and sent %v, want one PATCH and a failure for the unconfirmed pool:\n%s", code, sentPoolMetadata(writes), out)
	}
}

// An `api_version` older than v1.3.2-rc.2 predates settable pool labels and
// taints, so the plan refuses a configuration that sets them, naming the
// pool, and sends nothing. The same configuration without them plans.
func TestAccCluster_PoolMetadataRefusedOnAnOlderAPIVersion(t *testing.T) {
	fakeOnly(t, "it declares an API version older than the fake's")
	t.Parallel()
	const name = "acc-pool-metadata-older-api"
	p := newPoolRun(t, name)
	p.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.1")
	p.config(poolMetadataConfig(name, "acceptance", map[string]string{"cpu-workers": `node_count = 1, labels = { role = "batch" }`}))
	code, out, writes := p.command("plan", "-detailed-exitcode")
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	if code != 1 || len(writes) != 0 || !strings.Contains(flat, "This API version can't set node pool labels or taints") ||
		!strings.Contains(flat, "`api_version` is v1.3.1") || !strings.Contains(flat, "out of `node_pool[\"cpu-workers\"]`") {
		t.Errorf("the plan exited %d and sent %v, want a refusal naming the API version and the pool:\n%s", code, writes, out)
	}
	p.config(poolMetadataConfig(name, "acceptance", map[string]string{"cpu-workers": `node_count = 1`}))
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 2 {
		t.Errorf("the plan without labels exited %d, want 2:\n%s", code, out)
	}
}

// `effective_taints` is known at plan where the catalog or the prior state
// decides it: on a create whose ClusterType gives the pool no taints, and on
// the existing pools of an upgrade, which keeps both sets on an API that
// reports the pools' sets. The labels of an upgraded pool are known too.
func TestAccCluster_EffectiveTaintsKnownAtPlan(t *testing.T) {
	fakeOnly(t, "it upgrades through the fake's versions")
	t.Parallel()
	cases := []struct {
		name, pool, from, to string
		taints, labels       string
	}{
		{name: "create", pool: "cpu-workers", from: mixedVersionRef, taints: "null"},
		{name: "upgrade-none", pool: "workers", from: boundsVersion("gpu-chain", "dddddddd", 1), to: boundsVersion("gpu-chain", "dddddddd", 2),
			taints: "null", labels: "null"},
		{name: "upgrade-set", pool: "workers", from: boundsVersion("gpu-chain", "dddddddd", 2), to: boundsVersion("gpu-chain", "dddddddd", 3),
			taints: `[{"effect":"PreferNoSchedule","key":"gpu","value":null}]`, labels: `{"accelerator":"gpu"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-effective-known-" + tc.name
			s := &taintsScenario{t: t, tr: newLifecycleTrace(t, name), name: name, pool: tc.pool, ref: tc.from, display: "acceptance", count: 1}
			s.tr.c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
			t.Cleanup(func() { s.tr.c.runCode("destroy", "-auto-approve") })
			s.write("")
			if tc.to != "" {
				s.command("apply", "-auto-approve")
				s.ref = tc.to
				s.write("")
			}
			s.command("plan", "-detailed-exitcode", "-out=taints.tfplan")
			if got := s.plannedField("effective_taints"); got != tc.taints {
				t.Errorf("effective_taints planned %s, want %s", got, tc.taints)
			}
			if got := s.plannedField("labels"); tc.labels != "" && got != tc.labels {
				t.Errorf("labels planned %s, want %s", got, tc.labels)
			}
			s.command("apply", "taints.tfplan")
			for _, args := range [][]string{{"plan", "-refresh-only", "-detailed-exitcode"}, {"plan", "-detailed-exitcode"}} {
				if code, writes := s.command(args...); code != 0 || len(writes) != 0 {
					t.Errorf("%v exited %d and sent %v, want an empty plan", args, code, writes)
				}
			}
		})
	}
}
