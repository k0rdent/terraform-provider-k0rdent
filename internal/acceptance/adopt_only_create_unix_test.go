//go:build unix

package acceptance

import (
	"bytes"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAccCluster_AdoptOnlyCreateChecksPlatformValues(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	const name = "acc-adopt-only-create-changed"
	path := clusterAPIPath(name)
	lost := newCLIRun(t)
	lost.write(createOutcomeConfig(name, neverSettles, keepCreate+"  description = \"configured description\"\n"))
	interruptAdoptOnlyCreate(t, lost, path)

	uid := fakeUID(t, path)
	t.Cleanup(func() { cancelAndRemoveClusterFromFake(t, path, uid) })
	if err := patchFake(path, `{"displayName":"platform name","description":"platform description"}`); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, "active")
	if err := postFake(path+"/scale", `{"nodePools":[{"id":"gpu-workers","nodeCount":3}]}`); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, "active")
	checkAdoptOnlyCreateRecovery(t, name, path, uid)
}

// A plain create without prior state, whose create token matches a cluster
// the platform changed since. The plan reads that cluster, so it warns, naming
// each differing value as HCL. It can't tell a lost-state retry from a tainted
// row's replacement, so it warns and doesn't refuse. The apply refuses.
func TestAccCluster_PlainCreatePlanNamesPlatformValues(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	const name = "acc-plain-create-plan-warns"
	path := clusterAPIPath(name)
	stale := createOutcomeConfig(name, neverSettles, keepCreate)
	lost := newCLIRun(t)
	lost.write(stale)
	interruptAdoptOnlyCreate(t, lost, path)
	uid := fakeUID(t, path)
	t.Cleanup(func() { cancelAndRemoveClusterFromFake(t, path, uid) })
	if err := patchFake(path, `{"displayName":"platform name"}`); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, "active")
	warns := []string{
		"Warning: display_name differs from the platform's cluster",
		"The platform has `display_name = \"platform name\"`.",
		"If this plan lists a create for the cluster, applying refuses to adopt it unless the configuration matches.",
		"Set that in the configuration and plan again.",
		"If it lists a replace, applying deletes the cluster first, then creates it from this configuration.",
	}

	c := newCLIRun(t)
	c.write(stale)
	requireNoManagedState(t, c)
	creates := countRequests(t, http.MethodPost, clusterCollection)
	unchanged := clusterWrites(t, path)
	plan := c.must("plan", "-out=plain.tfplan")
	mustSay(t, "stale plain plan", plan, append(warns, "will be created")...)
	out, code := c.runCode("apply", "plain.tfplan")
	if code == 0 {
		t.Fatalf("the plain create applied with stale values:\n%s", out)
	}
	mustSay(t, "stale plain apply", out, "Error: Configuration differs from the platform's cluster",
		"The platform has `display_name = \"platform name\"`.", "So nothing was recorded")
	requireNoManagedState(t, c)
	unchanged("refused plain create")
	creates(1) // the create answered 409
	creates = countRequests(t, http.MethodPost, clusterCollection)

	c.write(createOutcomeConfig(name, "platform name", keepCreate))
	plan = c.must("plan", "-out=plain.tfplan")
	mustNotSay(t, "matching plain plan", plan, "differs from the platform", "The platform has")
	c.must("apply", "plain.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	c.must("plan", "-detailed-exitcode")
	unchanged("matching adoption and its next plan")
	creates(1)

	// A tainted row's replacement plans as a create without prior state too,
	// so its plan warns the same way. Its last sentence is the one that applies.
	c.must("taint", clusterAddr)
	c.write(stale)
	plan = c.must("plan")
	mustSay(t, "tainted replacement plan", plan, append(warns, taintedReplaced(t))...)
	t.Logf("tainted replacement plan:\n%s", plan)
	c.must("untaint", clusterAddr)
	unchanged("tainted replacement plan")
}

// Each differing value gets its own warning summary, so neither CLI folds
// the second into "one more similar warning". The apply's errors name both.
func TestAccCluster_PlainCreatePlanNamesEachValue(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	const name = "acc-plain-create-plan-each"
	path := clusterAPIPath(name)
	stale := createOutcomeConfig(name, neverSettles, keepCreate+"  description = \"configured description\"\n")
	lost := newCLIRun(t)
	lost.write(stale)
	interruptAdoptOnlyCreate(t, lost, path)
	uid := fakeUID(t, path)
	t.Cleanup(func() { cancelAndRemoveClusterFromFake(t, path, uid) })
	if err := patchFake(path, `{"displayName":"platform name","description":"platform description"}`); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, "active")
	values := []string{"The platform has `display_name = \"platform name\"`.",
		"The platform has `description = \"platform description\"`."}

	c := newCLIRun(t)
	c.write(stale)
	ssh := countRequests(t, http.MethodGet, path+"/ssh-access")
	creates := countRequests(t, http.MethodPost, clusterCollection)
	unchanged := clusterWrites(t, path)
	plan := c.must("plan", "-out=plain.tfplan")
	mustSay(t, "stale plain plan", plan, append(values, "Warning: display_name differs from the platform's cluster",
		"Warning: description differs from the platform's cluster")...)
	mustNotSay(t, "stale plain plan", plan, "similar warning")
	t.Logf("two-value stale plan:\n%s", plan)
	ssh(0)
	out, code := c.runCode("apply", "plain.tfplan")
	if code == 0 {
		t.Fatalf("the plain create applied with stale values:\n%s", out)
	}
	mustSay(t, "stale plain apply", out, append(values, "Error: Configuration differs from the platform's cluster")...)
	mustNotSay(t, "stale plain apply", out, "similar")
	requireNoManagedState(t, c)
	unchanged("refused plain create")
	creates(1) // the create answered 409
}

func interruptAdoptOnlyCreate(t *testing.T, c *cliRun, path string) {
	t.Helper()
	var output bytes.Buffer
	cmd := c.command("apply", "-input=false", "-auto-approve", "-no-color")
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(time.Minute)
	for accepted := false; !accepted; {
		select {
		case <-deadline:
			killErr := cmd.Process.Kill()
			waitErr := cmd.Wait()
			t.Fatalf("the fake never accepted the interrupted create (kill: %v, wait: %v):\n%s", killErr, waitErr, output.String())
		case <-tick.C:
			status, _, err := readFake(path)
			accepted = err == nil && status == http.StatusOK
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		waitErr := cmd.Wait()
		t.Fatalf("interrupting the create: %v (wait: %v)\n%s", err, waitErr, output.String())
	}
	if err := cmd.Wait(); err == nil {
		t.Fatalf("the interrupted create exited successfully:\n%s", output.String())
	}
}

func checkAdoptOnlyCreateRecovery(t *testing.T, name, path, uid string) {
	t.Helper()
	// The new working directory has the original configuration and token,
	// but none of the interrupted runner's state.
	c := newCLIRun(t)
	c.write(createOutcomeConfig(name, neverSettles, keepCreate+"  adopt_only = true\n  description = \"configured description\"\n"))
	requireNoManagedState(t, c)
	creates := countRequests(t, http.MethodPost, clusterCollection)
	unchanged := clusterWrites(t, path)
	plan, code := c.runCode("plan", "-out=adopt.tfplan")
	if code == 0 {
		// Record the original failure when run against an unfixed provider.
		out, applyCode := c.runCode("apply", "adopt.tfplan")
		if applyCode == 0 {
			t.Fatalf("adoption unexpectedly applied with stale configuration:\n%s", out)
		}
		row := c.cliInstance(clusterAddr)
		next, nextCode := c.runCode("plan", "-detailed-exitcode")
		t.Fatalf("adoption apply exited %d:\n%s\nstate status = %q\nnext plan exited %d:\n%s", applyCode, out, row.Status, nextCode, next)
	}
	mustSay(t, "adopt plan", plan, "Adopt-only configuration differs from the platform",
		"The platform has `display_name = \"platform name\"`.", "The platform has `description = \"platform description\"`.",
		"The platform has `\"gpu-workers\" = { node_count = 3 }` in `node_pool`.",
		"Set that in the configuration and plan again.", "Don't remove `adopt_only` or set it to `false`")
	mustNotSay(t, "adopt plan", plan, "and import", "terraform import")
	requireNoManagedState(t, c)
	unchanged("refused adopt plan")

	creates(0)

	// adopt_only = false plans a plain create. Its 409 and token match adopt
	// the cluster, which would taint the row. The apply refuses to record it.
	c.write(createOutcomeConfig(name, neverSettles, keepCreate+"  adopt_only = false\n  description = \"configured description\"\n"))
	c.must("plan", "-out=plain.tfplan")
	plain, code := c.runCode("apply", "plain.tfplan")
	if rows, _ := c.runCode("state", "list"); code == 0 || strings.Contains(rows, clusterAddr) {
		row := c.cliInstance(clusterAddr)
		next, nextCode := c.runCode("plan", "-detailed-exitcode")
		t.Fatalf("the plain create applied with stale values. Apply exited %d:\n%s\nstate status = %q\nnext plan exited %d:\n%s",
			code, plain, row.Status, nextCode, next)
	}
	mustSay(t, "plain create apply", plain, "Configuration differs from the platform's cluster",
		"The platform has `display_name = \"platform name\"`.", "Set that in the configuration and plan again.",
		"This apply found the cluster already there, and its create token matches this configuration", "So nothing was recorded")
	mustNotSay(t, "plain create apply", plain, "inconsistent result")
	requireNoManagedState(t, c)
	unchanged("refused plain create")
	creates(1) // the create answered 409
	creates = countRequests(t, http.MethodPost, clusterCollection)

	missing := newCLIRun(t)
	missing.write(createOutcomeConfig(name+"-missing", "platform name", keepCreate+"  adopt_only = true\n"))
	out, code := missing.runCode("plan")
	if code == 0 {
		t.Fatalf("adoption planned a create for an absent cluster:\n%s", out)
	}
	mustSay(t, "absent adopt plan", out, "No cluster to adopt", "Nothing was created or recorded")
	requireNoManagedState(t, missing)

	matching := createOutcomeConfig(name, "platform name", keepCreate+"  adopt_only = true\n  description = \"platform description\"\n")
	c.write(strings.Replace(matching, "node_count = 2", "node_count = 3", 1))
	c.must("plan", "-out=adopt.tfplan")
	c.must("apply", "adopt.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	mustSay(t, "adopted state", c.must("state", "show", clusterAddr), "platform name", "platform description")
	c.must("plan", "-detailed-exitcode")
	unchanged("adoption and its next plan")
	creates(0)
	t.Log("Stale and absent adoption plans were refused. Matching values recorded the original UID without writes or taint, and the next plan was empty.")
}
