package acceptance

import (
	"slices"
	"testing"
)

func TestAccCluster_DroppingPoolKeyStopsManagingIt(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()

	const name = "acc-drop-pool-key"
	const retained = `"cpu-workers" = { node_count = 1 }`
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	c.write(editedObject(clusterType, name, mixedVersionRef, retained+`, "gpu-workers" = { node_count = 2 }`, ""))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { c.must("destroy", "-auto-approve") })
	counts := map[string]int{"cpu-workers": 1, "gpu-workers": 2}
	platformPoolsAre(t, path, counts)
	if got := c.recordedPools(); !slices.Equal(got, []string{"cpu-workers", "gpu-workers"}) {
		t.Fatalf("before dropping the key, state manages pools %v, want cpu-workers and gpu-workers", got)
	}

	c.write(editedObject(clusterType, name, mixedVersionRef, retained, ""))
	noWrites := c.sendsNothingTo(path)
	c.must("apply", "-auto-approve")
	platformPoolsAre(t, path, counts)
	if got := c.recordedPools(); !slices.Equal(got, []string{"cpu-workers"}) {
		t.Errorf("state manages pools %v, want only cpu-workers", got)
	}
	requirePoolPlanExit(t, c, 0)
	noWrites("dropping the pool key and planning again")
}
