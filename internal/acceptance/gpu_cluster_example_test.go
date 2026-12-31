package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccGPUCluster_Example(t *testing.T) {
	if !againstFake(t) {
		return
	}
	t.Parallel()

	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	if err := os.CopyFS(c.dir, os.DirFS("../../examples/gpu-cluster-pipeline")); err != nil {
		t.Fatal(err)
	}
	c.must("init", "-input=false")
	c.must("validate")

	const clusterID = "acc-gpu-cluster-example"
	path := clusterAPIPath(clusterID)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, clusterID) })
	const pinned = "abababab-0000-4000-8000-000000000001"
	version := pinned
	fill := func(workers string) {
		writeFile(t, filepath.Join(c.dir, "terraform.tfvars"), fmt.Sprintf(`
region                  = %q
project                 = %q
cluster_id              = %q
cluster_type_id         = "mixed-cpu-gpu"
cluster_type_version_id = %q
system_pool_id          = "cpu-workers"
worker_pools = {
%s
}
`, accRegion, accProject, clusterID, version, workers))
	}

	const system = `cpu-workers = { node_count = 2 }`
	const gpu = `gpu-workers = { node_count = 0 }`
	for _, tc := range []struct {
		name, workers, diagnostic string
	}{
		{"missing worker", system, "Missing pools: gpu-workers"},
		{"unknown worker", system + "\n" + gpu + "\nextra = { node_count = 0 }", "Unknown worker pools: extra"},
		{"system minimum", `cpu-workers = { node_count = 1 }` + "\n" + gpu, "configure at least two nodes for it"},
		{"pool bounds", system + "\n" + `gpu-workers = { node_count = 9 }`, "Check pools: gpu-workers"},
	} {
		fill(tc.workers)
		out, code := c.runCode("plan", "-input=false")
		if code != 1 {
			t.Fatalf("%s: plan exited %d, want 1:\n%s", tc.name, code, out)
		}
		mustSay(t, tc.name, out, "Error: Resource precondition failed", tc.diagnostic)
	}

	// The provider checks the labels and taints, so the example has no rules of its own.
	fill(system + "\n" + `gpu-workers = {
  node_count = 0
  labels = { "kubernetes.io/role" = "gpu" }
  taints = [{ key = "node.kubernetes.io/not-ready", effect = "NoSchedule" }]
}`)
	out, code := c.runCode("plan", "-input=false")
	if code != 1 {
		t.Fatalf("reserved keys: plan exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "reserved keys", out, "Invalid node label key", "Invalid node taint key")

	fill(system + "\n" + gpu)
	c.must("plan", "-input=false")
	c.must("apply", "-input=false", "-auto-approve")
	uid := fakeUID(t, path)
	if got := strings.TrimSpace(c.must("output", "-raw", "uid")); got != uid {
		t.Fatalf("uid output = %q, want %q", got, uid)
	}
	platformPoolsAre(t, path, map[string]int{"cpu-workers": 2, "gpu-workers": 0})
	checkGPUExampleKeyDiagnostics(c, fill, system, gpu)
	checkGPUExampleReservedLabelReplacement(t, c, fill, system, path, uid)

	fill(`cpu-workers = { node_count = 3 }` + "\n" + gpu)
	c.must("apply", "-input=false", "-auto-approve")
	platformPoolsAre(t, path, map[string]int{"cpu-workers": 3, "gpu-workers": 0})
	fill(system + "\n" + gpu)
	c.must("apply", "-input=false", "-auto-approve")
	platformPoolsAre(t, path, map[string]int{"cpu-workers": 2, "gpu-workers": 0})
	if got := fakeUID(t, path); got != uid {
		t.Fatalf("scaling changed the UID from %q to %q", uid, got)
	}

	fill(`cpu-workers = {
  node_count = 2
  labels = { role = "system", "example.com/pool" = "cpu", "node.kubernetes.io/pool" = "cpu", empty = "" }
  taints = [
    { key = "dedicated", value = "system", effect = "PreferNoSchedule" },
    { key = "example.com/startup", effect = "NoSchedule" },
    { key = "example.com/startup", value = "pending", effect = "NoExecute" },
  ]
}` + "\n" + gpu)
	c.must("apply", "-input=false", "-auto-approve")
	status, body, err := readFake(path)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: %d %v", path, status, err)
	}
	for _, want := range []string{`"role":"system"`, `"example.com/pool":"cpu"`, `"node.kubernetes.io/pool":"cpu"`, `"empty":""`,
		`"key":"dedicated"`, `"PreferNoSchedule"`, `"key":"example.com/startup"`, `"value":"pending"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("the platform's cluster lacks %s:\n%s", want, body)
		}
	}
	c.must("plan", "-detailed-exitcode", "-input=false")

	// A version the catalog lacks stops a normal plan. The cluster can still be
	// destroyed without a change to the configuration.
	version = "dddddddd-0000-4000-8000-00000000dead"
	fill(system + "\n" + gpu)
	c.must("plan", "-destroy", "-out=destroy.tfplan", "-input=false")
	out, code = c.runCode("plan", "-input=false")
	if code != 1 {
		t.Fatalf("absent version: plan exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "absent version", out, "Error: Resource precondition failed", "Can't resolve ClusterType", "version "+version)
	c.must("apply", "-input=false", "destroy.tfplan")
	requireNoManagedState(t, c)
	awaitFakeGone(t, path)
}

func checkGPUExampleKeyDiagnostics(c *cliRun, fill func(string), system, gpu string) {
	for _, tc := range []struct {
		name, metadata, diagnostic string
		reserved                   bool
	}{
		{"reserved label", `labels = { "cluster.x-k8s.io/role" = "gpu" }`, "Invalid node label key", true},
		{"reserved taint", `taints = [{ key = "node.kubernetes.io/not-ready", effect = "NoSchedule" }]`, "Invalid node taint key", true},
		{"malformed label", `labels = { "bad key" = "gpu" }`, "Invalid node label key", false},
		{"malformed taint", `taints = [{ key = "bad key", effect = "NoSchedule" }]`, "Invalid node taint key", false},
	} {
		fill(system + "\n" + `gpu-workers = {
  node_count = 0
	` + tc.metadata + "\n}")
		if tc.reserved {
			c.step(tc.name, 0, "Warning: "+tc.diagnostic, "plan")
			c.step(tc.name, 1, "Error: "+tc.diagnostic, "apply", "-auto-approve")
			c.must("plan", "-destroy")
		} else {
			c.step(tc.name, 1, "Error: "+tc.diagnostic, "plan")
			c.step(tc.name, 1, "Error: "+tc.diagnostic, "plan", "-destroy")
		}
	}
	fill(system + "\n" + gpu)
	c.must("plan", "-detailed-exitcode")
}

func checkGPUExampleReservedLabelReplacement(t *testing.T, c *cliRun, fill func(string), system, path, uid string) {
	t.Helper()
	const address = "k0rdent_kubernetes_cluster.pipeline"
	fill(system + "\n" + `gpu-workers = {
  node_count = 0
  labels = { "cluster.x-k8s.io/role" = "gpu" }
}`)
	check := func(replacement string, flags ...string) {
		t.Helper()
		args := append([]string{"plan", "-out=replace.tfplan"}, flags...)
		out := c.must(args...)
		mustSay(t, "replacement plan", out, replacement, "Warning: Invalid node label key", "1 to add, 0 to change, 1 to destroy")
		sentNothing := c.sendsNothingTo(path)
		c.step("apply replacement", 1, "Error: Invalid node label key", "apply", "replace.tfplan")
		sentNothing("apply replacement")
		if got := fakeUID(t, path); got != uid {
			t.Fatalf("cluster UID = %q after refused replacement, want %q", got, uid)
		}
		mustSay(t, "cluster state after refused replacement", c.must("state", "show", address), fmt.Sprintf("uid = %q", uid))
	}
	check("will be replaced, as requested", "-replace="+address)
	c.must("taint", address)
	check(taintedReplaced(t))
	c.must("untaint", address)
}
