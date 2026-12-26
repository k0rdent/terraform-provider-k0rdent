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
	fill := func(workers string) {
		writeFile(t, filepath.Join(c.dir, "terraform.tfvars"), fmt.Sprintf(`
region                  = %q
project                 = %q
api_version             = "1.3.2"
cluster_id              = %q
cluster_type_id         = "mixed-cpu-gpu"
cluster_type_version_id = "abababab-0000-4000-8000-000000000001"
system_pool_id          = "cpu-workers"
worker_pools = {
%s
}
`, accRegion, accProject, clusterID, workers))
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
	c.must("destroy", "-input=false", "-auto-approve")
	requireNoManagedState(t, c)
	awaitFakeGone(t, path)
}
