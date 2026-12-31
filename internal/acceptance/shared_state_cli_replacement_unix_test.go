//go:build unix

package acceptance

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccCreateToken_SharedStateCLIReplacementTrace(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it records provider requests and counts cluster writes")
	const name = "shared-state-cli-replacement"
	path := clusterAPIPath(name)
	first, second := newCLIRun(t), newCLIRun(t)
	first.destroyOnCleanup()
	config := importedFailed(name, "shared by two states", tokenLine(earlierToken))
	for _, run := range []*cliRun{first, second} {
		run.write(config)
		run.must("apply", "-auto-approve")
	}
	if a, b := first.holds(clusterAddr, path), second.heldUID(clusterAddr); a != b {
		t.Fatalf("first state holds UID %q, second state holds UID %q", a, b)
	}
	t.Cleanup(func() {
		second.write(withoutTheCluster(name))
		second.must("state", "rm", clusterAddr)
	})

	writes := clusterWrites(t, path)
	checkSharedClusterPlan(t, first, "destroy", "# "+clusterAddr+" will be destroyed", true, "-destroy", "-refresh=false")
	normal, prior, _ := traceSharedClusterPlan(t, first)
	mustSay(t, "ordinary plan", normal, "No changes")
	replaced, forced, providerLog := traceSharedClusterPlan(t, first, "-replace="+clusterAddr)
	mustSay(t, "forced plan", replaced, "will be replaced, as requested")
	const takeoverWarning = `exists from an earlier apply`
	if !strings.Contains(providerLog, takeoverWarning) || strings.Contains(replaced, takeoverWarning) {
		t.Error("the forced plan should log the second plan's takeover warning and omit it from CLI output")
	}
	first.must("taint", clusterAddr)
	tainted, requests, _ := traceSharedClusterPlan(t, first)
	mustSay(t, "tainted plan", tainted, "is tainted")
	for field, data := range prior {
		if len(forced[field]) != 2 || !bytes.Equal(data[0], forced[field][0]) {
			t.Fatalf("the forced plan did not start by sending the ordinary plan's %s, then send it again", field)
		}
	}
	if raw := requests["PriorState"][0]; !bytes.Equal(raw, []byte{0xc0}) || !bytes.Equal(raw, forced["PriorState"][1]) {
		t.Error("tainted plan and forced replan should both receive null prior state")
	}
	if len(requests["PriorPrivate"][0]) != 0 || !bytes.Equal(prior["PriorPrivate"][0], forced["PriorPrivate"][1]) {
		t.Error("the tainted plan should omit prior private data and the forced replan should retain it")
	}
	t.Logf("PriorPrivate byte counts: normal %d, forced second call %d, tainted %d.",
		len(prior["PriorPrivate"][0]), len(forced["PriorPrivate"][1]), len(requests["PriorPrivate"][0]))
	mustNotSay(t, "the forced plan", replaced, sharedClusterToken)
	mustNotSay(t, "the tainted plan", tainted, sharedClusterToken)
	mustSay(t, "the tainted plan", tainted, "If this plan replaces it because it's tainted, the apply can delete it")
	writes("the shared cluster plans")
	t.Log("Both states hold one UID. The first -replace RPC matches an ordinary plan. The second RPC returns a takeover warning that the CLI leaves out. The tainted plan and the second -replace RPC receive null prior state.")
	first.must("untaint", clusterAddr)
	second.must("state", "show", clusterAddr)
	first.deletesOnce(path, "-refresh=false")
	second.must("state", "show", clusterAddr)
	t.Log("Destroy in the first state issued one DELETE. The cluster disappeared and the second state still had its row.")
}

func traceSharedClusterPlan(t *testing.T, run *cliRun, args ...string) (string, map[string][][]byte, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "provider.log")
	run.addEnv("TF_LOG_SDK_PROTO_DATA_DIR", dir)
	run.addEnv("TF_LOG_PROVIDER", "TRACE")
	run.addEnv("TF_LOG_PATH", log)
	out := run.must(append([]string{"plan", "-refresh=false"}, args...)...)
	trace, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string][][]byte{}
	for _, field := range []string{"Config", "PriorState", "PriorPrivate", "ProposedNewState"} {
		matches, err := filepath.Glob(filepath.Join(dir, "*_PlanResourceChange_Request_"+field+"*"))
		if err != nil || len(matches) == 0 {
			t.Fatalf("no protocol trace for %s: %v", field, err)
		}
		for _, file := range matches {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			fields[field] = append(fields[field], data)
		}
	}
	return out, fields, string(trace)
}

func TestAccCreateToken_CreateFirstSharedClusterStaysInPlace(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it records provider requests and counts deletes")
	const name = "shared-state-cli-create-first"
	object := clusterAPIPath(name)
	first, fresh := newCLIRun(t), newCLIRun(t)
	config := importedFailed(name, "shared by two states", tokenLine(earlierToken)+replacesLast)
	first.write(config)
	first.must("apply", "-auto-approve")
	first.destroyOnCleanup()
	uid := first.holds(clusterAddr, object)
	fresh.write(config)

	recovery, create, _ := traceSharedClusterPlan(t, fresh)
	mustSay(t, "recovery plan", recovery, "1 to add, 0 to change, 0 to destroy")
	fresh.must("apply", "-auto-approve")
	if got := fresh.holds(clusterAddr, object); got != uid {
		t.Fatalf("second state holds UID %q, want %q", got, uid)
	}
	first.must("taint", clusterAddr)
	replacement, tainted, _ := traceSharedClusterPlan(t, first)
	mustSay(t, "tainted create-first plan", replacement, "is tainted", "1 to add, 0 to change, 1 to destroy")
	for field, data := range create {
		if len(data) != 1 || len(tainted[field]) != 1 || !bytes.Equal(data[0], tainted[field][0]) {
			t.Errorf("the ordinary recovery and tainted create-first plan supplied different %s", field)
		}
	}
	mustNotSay(t, "recovery plan", recovery, sharedClusterToken)
	mustNotSay(t, "tainted create-first plan", replacement, sharedClusterToken)
	deletes := countRequests(t, http.MethodDelete, object)
	first.must("apply", "-auto-approve", "-refresh=false")
	deletes(0)
	if got := first.holds(clusterAddr, object); got != uid {
		t.Fatalf("replacement now holds UID %q, want the adopted %q", got, uid)
	}
}
