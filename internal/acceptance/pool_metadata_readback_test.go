package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// An upgrade from version 1 to 3 goes through version 2, where the `system`
// pool first appears with no labels. The pool keeps those through the step to
// version 3, whose default is `role = "v3"`. Sets equal to version 2's write
// nothing and plan and apply cleanly; sets equal only to version 3's are
// refused at apply, since the pool would never get them.
func TestAccCluster_PoolMetadataUpgradeAddsAPoolAtItsFirstVersion(t *testing.T) {
	fakeOnly(t, "it uses a fake type whose second version adds a pool and third relabels it")
	t.Parallel()
	for _, tc := range []struct {
		name, labels string
		refused      bool
	}{
		{"first-version-defaults", `{}`, false},
		{"target-version-defaults", `{ role = "v3" }`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "acc-pool-metadata-route-" + tc.name
			p := newSyntheticPoolGrowthRun(t, name)
			t.Cleanup(func() { p.command("destroy", "-auto-approve") })
			base := poolGrowthConfig(name, boundsVersion("gpu-poolgrow", "eeeeeeee", 1), 2)
			p.config(base)
			p.must("apply", "-auto-approve")
			p.config(strings.Replace(poolGrowthConfig(name, boundsVersion("gpu-poolgrow", "eeeeeeee", 3), 2),
				"node_pool = {", "node_pool = {\n    system = { node_count = 1, labels = "+tc.labels+", taints = [] }", 1))
			code, out, writes := p.command("plan", "-out=route.tfplan", "-detailed-exitcode")
			if tc.refused {
				if code != 2 || len(writes) != 0 || !strings.Contains(out, "Labels and taints need an existing node pool") {
					t.Fatalf("the upgrade plan exited %d and sent %v, want a warning about the added pool:\n%s", code, writes, out)
				}
				if code, out, writes = p.command("apply", "route.tfplan"); code != 1 || len(writes) != 0 || !strings.Contains(out, "Labels and taints need an existing node pool") {
					t.Fatalf("the upgrade exited %d and sent %v, want a refusal for the added pool:\n%s", code, writes, out)
				}
				return
			}
			if code != 2 {
				t.Fatalf("the upgrade plan exited %d, want 2:\n%s", code, out)
			}
			if sent := sentPoolMetadata(p.must("apply", "route.tfplan")); len(sent) != 0 {
				t.Errorf("the upgrade sent pool sets %v, want none", sent)
			}
			p.expectLabels("after the upgrade", "system", map[string]string{})
			for _, args := range [][]string{{"plan", "-refresh-only", "-detailed-exitcode"}, {"plan", "-detailed-exitcode"}} {
				if code, out, _ := p.command(args...); code != 0 {
					t.Errorf("%v exited %d, want 0:\n%s", args, code, out)
				}
			}
		})
	}
}

// A read during an upgrade's apply that leaves out a pool the cluster already
// has doesn't make it a pool the upgrade adds. Its configured labels equal the
// target version's defaults, but the pool has other labels, so the write
// can't be dropped: the apply either sends it or refuses with nothing sent.
func TestAccCluster_PoolMetadataUpgradeSparseReadKeepsAnExistingPoolsWrite(t *testing.T) {
	fakeOnly(t, "it omits a pool from one cluster read during the apply")
	t.Parallel()
	for omitted := 1; omitted <= 3; omitted++ {
		t.Run(fmt.Sprintf("read-%d", omitted), func(t *testing.T) {
			name := fmt.Sprintf("acc-pool-metadata-sparse-upgrade-%d", omitted)
			p := newPoolRun(t, name)
			t.Cleanup(func() {
				p.tr.setEdit(nil)
				p.command("destroy", "-auto-approve")
			})
			p.config(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 1), 2))
			p.must("apply", "-auto-approve")
			p.expectLabels("before the upgrade", "workers", map[string]string{})
			p.config(strings.Replace(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 2), 2),
				`"workers" = { node_count = 2 }`, `"workers" = { node_count = 2, labels = { accelerator = "gpu" } }`, 1))
			p.must("plan", "-out=upgrade.tfplan")
			var reads atomic.Int32
			omit := omitPool(name, "workers")
			p.tr.setEdit(func(resp *http.Response) error {
				if resp.Request.URL.Path == clusterAPIPath(name) && resp.Request.Method == http.MethodGet &&
					resp.StatusCode == http.StatusOK && reads.Add(1) == int32(omitted) {
					return omit(resp)
				}
				return nil
			})
			code, out, writes := p.command("apply", "upgrade.tfplan")
			p.tr.setEdit(nil)
			if reads.Load() < int32(omitted) {
				t.Fatalf("the apply made %d cluster reads, so read %d was never left sparse", reads.Load(), omitted)
			}
			if code != 0 {
				if !strings.Contains(out, "didn't report") || len(sentPoolMetadata(writes)) != 0 {
					t.Fatalf("the apply exited %d and sent %v, want the unreported-pool refusal and no PATCH:\n%s",
						code, sentPoolMetadata(writes), out)
				}
				p.expectLabels("after the refused apply", "workers", map[string]string{})
				return
			}
			p.expectLabels("after the apply", "workers", map[string]string{"accelerator": "gpu"})
			if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 0 {
				t.Errorf("the next plan exited %d, want 0:\n%s", code, out)
			}
		})
	}
}

// A create with `create_token` that claims an existing cluster keeps that
// cluster's pool sets, not its ClusterType's defaults, and records them.
func TestAccCluster_PoolMetadataClaimRecordsTheClaimedSets(t *testing.T) {
	fakeOnly(t, "it changes the fake cluster's pool sets before claiming it")
	t.Parallel()
	const name = "acc-pool-metadata-claim"
	p := newPoolRun(t, name)
	t.Cleanup(func() { p.command("destroy", "-auto-approve") })
	p.config(strings.Replace(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 2), 1),
		"node_pool = {", "create_token = \"pool-metadata-claim\"\n  node_pool = {\n    control-plane = { node_count = 1 }", 1))
	p.must("apply", "-auto-approve")
	if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"other"},"taints":[{"key":"outside","effect":"NoSchedule"}]}]}`); err != nil {
		t.Fatal(err)
	}
	p.must("state", "rm", clusterAddr)
	p.must("plan", "-out=claim.tfplan")
	if code, out, writes := p.command("apply", "claim.tfplan"); code != 0 {
		t.Fatalf("the claim exited %d and sent %v:\n%s", code, writes, out)
	}
	p.expectLabels("after the claim", "workers", map[string]string{"role": "other"})
	for _, args := range [][]string{{"plan", "-refresh-only", "-detailed-exitcode"}, {"plan", "-detailed-exitcode"}} {
		if code, out, _ := p.command(args...); code != 0 {
			t.Errorf("%v exited %d, want 0:\n%s", args, code, out)
		}
	}
}

// A saved upgrade plan shows each pool keeping the sets state records. When
// another client changes them after the plan, the apply refuses before the
// upgrade instead of recording the plan's sets over the platform's.
func TestAccCluster_PoolMetadataSavedUpgradeRefusesChangedSets(t *testing.T) {
	fakeOnly(t, "it changes the fake cluster's pool sets between plan and apply")
	t.Parallel()
	const name = "acc-pool-metadata-saved-upgrade"
	p := newPoolRun(t, name)
	t.Cleanup(func() { p.command("destroy", "-auto-approve") })
	from, to := boundsVersion("gpu-chain", "dddddddd", 1), boundsVersion("gpu-chain", "dddddddd", 2)
	p.config(strings.Replace(poolConfig(name, from, 1), "node_count = 1", `node_count = 1, labels = { role = "base" }`, 1))
	p.must("apply", "-auto-approve")
	p.config(poolConfig(name, to, 1))
	p.must("plan", "-out=upgrade.tfplan")
	if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"other"},"taints":[{"key":"outside","effect":"NoSchedule"}]}]}`); err != nil {
		t.Fatal(err)
	}
	code, out, writes := p.command("apply", "upgrade.tfplan")
	if code != 1 || len(writes) != 0 || !strings.Contains(out, "changed since the plan") {
		t.Fatalf("the apply exited %d and sent %v, want a refusal before the upgrade:\n%s", code, writes, out)
	}
	p.expectLabels("after the refused apply", "workers", map[string]string{"role": "other"})
}
