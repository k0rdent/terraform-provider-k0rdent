package acceptance

import (
	"fmt"
	"net/http"
	"testing"
)

func TestAccCluster_RefusedUpgradeLeavesRefreshDestroyWorking(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()

	const workers = "workers = { node_count = 2 }"
	grow := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
	for _, tc := range []struct{ name, from, target, pools string }{
		{"target-count", inferenceVersion(1), inferenceVersion(2), "workers = { node_count = 5 }"},
		{"added-labels", grow(1), grow(2), workers + `, system = { node_count = 1, labels = { role = "system" } }`},
		{"added-taints", grow(1), grow(2), workers + `, system = { node_count = 1, taints = [{ key = "system", effect = "NoSchedule" }] }`},
		{"draft", inferenceVersion(1), inferenceVersion(3), workers},
		{"deprecated", boundsVersion("gpu-poolgrow-skip", "aeaeaeae", 1), boundsVersion("gpu-poolgrow-skip", "aeaeaeae", 2), workers},
		{"missing", inferenceVersion(1), inferenceVersion(6), workers},
		{"current-count", inferenceVersion(1), inferenceVersion(1), "workers = { node_count = 9 }"},
		{"current-pool", grow(1), grow(1), workers + ", system = { node_count = 1 }"},
	} {
		for _, state := range []string{"active", "failed"} {
			for _, mode := range []string{"direct", "saved"} {
				t.Run(tc.name+"/"+state+"/"+mode, func(t *testing.T) {
					t.Parallel()
					name := "acc-destroy-" + tc.name + "-" + state + "-" + mode
					c := newCLIRun(t)
					base := editedObject(clusterType, name, tc.from, workers, "")
					c.write(base)
					makeClusterForRefusedDestroy(t, c, name, tc.from, state)
					destroyed := false
					t.Cleanup(func() {
						if !destroyed {
							c.write(base)
							c.must("destroy", "-auto-approve")
						}
					})

					path := clusterAPIPath(name)
					c.write(editedObject(clusterType, name, tc.target, tc.pools, ""))
					noWrites := clusterWrites(t, path)
					if state == "active" && mode == "direct" {
						if out, code := c.runCode("apply", "-auto-approve"); code != 1 {
							t.Fatalf("the configured edit exited %d, want a refusal:\n%s", code, out)
						}
						noWrites("refused edit")
					}
					deleted := requestCounter{method: http.MethodDelete, path: path}
					deleted.start(t)()
					out, code := c.runCode("plan", "-destroy", "-detailed-exitcode", "-out=destroy.tfplan")
					if code != 2 {
						t.Fatalf("destroy plan exited %d, want 2:\n%s", code, out)
					}
					mustSay(t, "destroy plan", out, "0 to add, 0 to change, 1 to destroy")
					noWrites("destroy plan")
					args := []string{"destroy", "-auto-approve"}
					finished := "Destroy complete! Resources: 1 destroyed."
					if mode == "saved" {
						args = []string{"apply", "destroy.tfplan"}
						finished = "0 added, 0 changed, 1 destroyed."
					}
					mustSay(t, "destroy", c.must(args...), finished)
					destroyed = true
					requireNoManagedState(t, c)
					if err := deleted.once()(nil); err != nil {
						t.Error(err)
					}
					if err := checkGoneAt(path)(nil); err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
}

func makeClusterForRefusedDestroy(t *testing.T, c *cliRun, name, ref, state string) {
	t.Helper()
	if state == "active" {
		c.must("apply", "-auto-approve")
		return
	}
	err := postFake(poolComputeCollection("clusters"), fmt.Sprintf(
		`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"workers","nodeCount":2}]}`, name, ref, createFails))
	if err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, clusterAPIPath(name), "failed")
	c.must("import", clusterType+".test", scopedImport(name))
}
