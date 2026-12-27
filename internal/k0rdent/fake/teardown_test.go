package fake

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// What the platform releases as it moves a resource to `deleting`: an
// instance group reads `"sshAccess":[]` and a cluster's SSH users list `[]`.
// A cluster's node pools stay until the delete settles `deleted` (API v1.3.0),
// so a cluster being torn down, or whose teardown failed, still reads them.

func activeGroup(t *testing.T, s *state, displayName string) {
	t.Helper()
	body := `{"id":"x","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 +
		`","nodePools":[{"nodePool":"workers","size":2}],"displayName":"` + displayName +
		`","sshAccess":[{"username":"ops","sshPublicKeys":["k"]}]}`
	if code, out := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	for range 10 {
		if _, out := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, ""); out["state"] == "active" {
			return
		}
	}
	t.Fatal("the group never settled")
}

func TestNoVPCGroupDeletePreservesClusterVPC(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "mine")
	o := s.scopes[scope{"r", "p"}]
	o.groups[at{id: "mine"}] = &instanceGroup{id: "mine", uid: uidFor(o.scope, "instance_group", "mine"), state: "active",
		pools: map[string]int32{"workers": 1}, held: map[string]int32{"workers": 1}}
	vpc := o.vpcs[at{id: "vpc-mine"}]
	if vpc == nil || vpc.ownerKind != "cluster" {
		t.Fatalf("cluster VPC = %v, want a cluster-owned VPC", vpc)
	}
	originalUID, defaultGroup := vpc.uid, vpc.defaultGroup
	if _, ok := o.networks[at{id: "vpc-mine-net"}]; !ok {
		t.Fatal("the cluster VPC has no network, so this test cannot prove it survives")
	}

	if code, out := in(t, s.deleteInstanceGroup, http.MethodDelete, "r", "p", map[string]string{"id": "mine"}, ""); code != http.StatusNoContent {
		t.Fatalf("delete group: %d %v", code, out)
	}
	deleted := false
	for range 10 {
		if code, _ := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "mine"}, ""); code == http.StatusNotFound {
			deleted = true
			break
		}
	}
	if !deleted {
		t.Fatal("the no-VPC group did not finish deleting")
	}
	if got := o.vpcs[at{id: "vpc-mine"}]; got == nil || got.uid != originalUID {
		t.Errorf("cluster VPC after group deletion = %v, want original UID %s", got, originalUID)
	}
	if _, ok := o.networks[at{id: "vpc-mine-net"}]; !ok {
		t.Error("deleting the no-VPC group removed the cluster VPC's network")
	}
	if _, ok := o.groupsSec[at{id: defaultGroup}]; !ok {
		t.Errorf("deleting the no-VPC group removed the cluster VPC's default group %s", defaultGroup)
	}
}

func TestADeletingGroupReadsItsSSHAccessBlank(t *testing.T) {
	s := newState()
	activeGroup(t, s, "g")
	if code, out := in(t, s.deleteInstanceGroup, http.MethodDelete, "r", "p", map[string]string{"id": "x"}, ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %v", code, out)
	}
	_, got := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, "")
	if got["state"] != "deleting" {
		t.Fatalf("state = %v, want deleting", got["state"])
	}
	if access, present := got["sshAccess"]; !present || fmt.Sprint(access) != "[]" {
		t.Errorf("sshAccess = %v (present %v), want []", access, present)
	}
}

// A test that has to plan against a group mid-teardown needs the teardown to
// last longer than a plan's reads, and still to finish so the test's destroy
// does.
func TestAGroupMarkedToDeleteSlowlyStaysDeletingThenGoes(t *testing.T) {
	s := newState()
	activeGroup(t, s, deletesSlowly)
	in(t, s.deleteInstanceGroup, http.MethodDelete, "r", "p", map[string]string{"id": "x"}, "")
	for i := range slowTeardownReads - 1 {
		if code, got := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, ""); code != http.StatusOK || got["state"] != "deleting" {
			t.Fatalf("read %d: %d %v, want deleting", i+1, code, got["state"])
		}
	}
	if code, _ := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, ""); code != http.StatusNotFound {
		t.Errorf("read %d answered %d, want the teardown finished", slowTeardownReads, code)
	}
}

func TestAClusterBeingTornDownKeepsItsNodePools(t *testing.T) {
	for _, displayName := range []string{"c", teardownFails} {
		t.Run(displayName, func(t *testing.T) {
			checkClustersTeardownPools(t, displayName)
		})
	}
}

func checkClustersTeardownPools(t *testing.T, displayName string) {
	t.Helper()
	s := newState()
	body := `{"id":"c","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 +
		`","displayName":"` + displayName + `","sshAccess":[{"username":"ops","sshPublicKeys":["k"]}]}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	active := readClusterUntil(t, s, "active")
	if fmt.Sprint(active["nodeCount"]) == "0" {
		t.Fatalf("the active cluster has no nodes, so this can't tell a teardown apart: %v", active)
	}
	if code, out := call(t, s.deleteCluster, http.MethodDelete, "c", ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %v", code, out)
	}
	want := "deleting"
	if displayName == teardownFails {
		want = "failed"
	}
	got := readClusterUntil(t, s, want)
	if got["state"] != want || fmt.Sprint(got["nodePools"]) != fmt.Sprint(active["nodePools"]) ||
		fmt.Sprint(got["nodeCount"]) != fmt.Sprint(active["nodeCount"]) {
		t.Errorf("state %v, nodePools %v, nodeCount %v, want %s with the active cluster's %v and %v",
			got["state"], got["nodePools"], got["nodeCount"], want, active["nodePools"], active["nodeCount"])
	}
	if _, users := clusterSSHAccess(s); users != "[]" {
		t.Errorf("SSH users = %s, want [] once the delete started", users)
	}
}

func readClusterUntil(t *testing.T, s *state, want string) map[string]any {
	t.Helper()
	var got map[string]any
	for range 10 {
		if _, got = read(t, s); got["state"] == want {
			break
		}
	}
	return got
}

// A cluster marked to create and delete slowly stays `creating` for slowReads
// reads, then settles, and once deleted stays `deleting` as long, then goes,
// and a second DELETE meanwhile is the 409 the platform answers. A test can
// time out either wait and still watch the next run finish it.
func TestAClusterMarkedSlowOutlastsAShortWaitBothWays(t *testing.T) {
	s := newState()
	body := `{"id":"c","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 +
		`","displayName":"` + createsSlowly + " " + deletesSlowly + `"}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	for i := range slowReads - 1 {
		if _, out := read(t, s); out["state"] != "creating" {
			t.Fatalf("read %d: state %v, want creating", i+1, out["state"])
		}
	}
	if _, out := read(t, s); out["state"] != "active" {
		t.Fatalf("read %d: state %v, want active", slowReads, out["state"])
	}

	if code, out := call(t, s.deleteCluster, http.MethodDelete, "c", ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %v", code, out)
	}
	if code, _ := call(t, s.deleteCluster, http.MethodDelete, "c", ""); code != http.StatusConflict {
		t.Errorf("a second delete answered %d, want 409", code)
	}
	for i := range slowReads - 1 {
		if code, out := read(t, s); code != http.StatusOK || out["state"] != "deleting" {
			t.Fatalf("read %d: %d %v, want deleting", i+1, code, out["state"])
		}
	}
	if code, _ := read(t, s); code != http.StatusNotFound {
		t.Errorf("read %d answered %d, want the teardown finished", slowReads, code)
	}
}

// A teardown that fails settles the group `failed`, and the users the delete
// released stay released. The next DELETE tears it down.
func TestAGroupWhoseTeardownFailsReadsFailedWithNoUsersThenDeletes(t *testing.T) {
	s := newState()
	activeGroup(t, s, teardownFails)
	in(t, s.deleteInstanceGroup, http.MethodDelete, "r", "p", map[string]string{"id": "x"}, "")
	var got map[string]any
	for range 10 {
		if _, got = in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, ""); got["state"] != "deleting" {
			break
		}
	}
	for range 5 {
		if got["state"] != "failed" || fmt.Sprint(got["sshAccess"]) != "[]" {
			t.Fatalf("state %v, sshAccess %v, want it to stay failed with []", got["state"], got["sshAccess"])
		}
		_, got = in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, "")
	}
	if code, out := in(t, s.deleteInstanceGroup, http.MethodDelete, "r", "p", map[string]string{"id": "x"}, ""); code != http.StatusNoContent {
		t.Fatalf("second delete: %d %v", code, out)
	}
	for range 10 {
		if code, _ := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, ""); code == http.StatusNotFound {
			return
		}
	}
	t.Error("the second teardown never finished")
}

// A cluster marked createFails settles `failed` with RESERVATION_FAILED on the
// cluster and on its finished operation, stays `failed`, and a DELETE then
// tears it down.
func TestAClusterMarkedToFailItsCreateSettlesFailedAndDeletes(t *testing.T) {
	s := newState()
	body := `{"id":"c","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 +
		`","displayName":"` + createFails + `"}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	var out map[string]any
	for range 10 {
		if _, out = read(t, s); out["state"] != "creating" {
			break
		}
	}
	if out["state"] != "failed" || out["stateReason"] != "RESERVATION_FAILED" {
		t.Fatalf("state %v, stateReason %v, want failed and RESERVATION_FAILED", out["state"], out["stateReason"])
	}
	op := object(t, out["operation"])
	if op["status"] != "failed" || op["reason"] != "RESERVATION_FAILED" || op["completedAt"] == nil {
		t.Errorf("operation = %v, want finished failed with RESERVATION_FAILED", op)
	}
	if _, again := read(t, s); again["state"] != "failed" {
		t.Errorf("a later read answered %v, want it to stay failed", again["state"])
	}
	if code, out := call(t, s.deleteCluster, http.MethodDelete, "c", ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %v", code, out)
	}
	for range 10 {
		if code, _ := read(t, s); code == http.StatusNotFound {
			return
		}
	}
	t.Error("the failed cluster was never torn down")
}

// An instance group marked createFails settles `failed`, stays there, and a
// DELETE then tears it down.
func TestAGroupMarkedToFailItsCreateSettlesFailedAndDeletes(t *testing.T) {
	s := newState()
	body := `{"id":"x","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 +
		`","nodePools":[{"nodePool":"workers","size":1}],"displayName":"` + createFails + `"}`
	if code, out := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	get := func() (int, map[string]any) {
		return in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, "")
	}
	for range 10 {
		get()
	}
	if _, out := get(); out["state"] != "failed" {
		t.Fatalf("state = %v, want failed", out["state"])
	}
	if code, out := in(t, s.deleteInstanceGroup, http.MethodDelete, "r", "p", map[string]string{"id": "x"}, ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %v", code, out)
	}
	for range 10 {
		if code, _ := get(); code == http.StatusNotFound {
			return
		}
	}
	t.Error("the failed group was never torn down")
}

// A subnet marked to create slowly stays `creating` for slowReads reads, and a
// DELETE meanwhile is the CONFLICT_IN_USE 409 the platform answers: its
// StartSubnetDelete moves a subnet to `deleting` only from `active` or
// `failed`. Once it settles, the DELETE is taken.
func TestASubnetMarkedToCreateSlowlyRefusesADeleteUntilItSettles(t *testing.T) {
	s := newState()
	if code, out := in(t, s.createNetwork, http.MethodPost, "r", "p", nil,
		`{"id":"n","type":"evpn","evpn":{"type":"l3vpn"}}`); code != http.StatusCreated {
		t.Fatalf("network: %d %v", code, out)
	}
	path := map[string]string{"networkId": "n"}
	settleIn(t, s.getNetwork, "p", withID(map[string]string{}, "n"))
	body := `{"id":"s","addressPool":"/v1/regions/r/networking/address-pools/tenant","prefixLength":24,` +
		`"displayName":"` + createsSlowly + `"}`
	if code, out := in(t, s.createSubnet, http.MethodPost, "r", "p", path, body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	for i := range slowReads {
		if _, out := in(t, s.getSubnet, http.MethodGet, "r", "p", withID(path, "s"), ""); out["state"] != "creating" {
			t.Fatalf("read %d: state %v, want creating", i+1, out["state"])
		}
	}
	code, out := in(t, s.deleteSubnet, http.MethodDelete, "r", "p", withID(path, "s"), "")
	if code != http.StatusConflict || !strings.Contains(fmt.Sprint(out), "CONFLICT_IN_USE") {
		t.Fatalf("a delete while creating answered %d %v, want the CONFLICT_IN_USE 409", code, out)
	}
	if _, out := in(t, s.getSubnet, http.MethodGet, "r", "p", withID(path, "s"), ""); out["state"] != "active" {
		t.Fatalf("read %d: state %v, want active", slowReads+1, out["state"])
	}
	if code, out := in(t, s.deleteSubnet, http.MethodDelete, "r", "p", withID(path, "s"), ""); code != http.StatusNoContent {
		t.Errorf("a delete once active answered %d %v, want 204", code, out)
	}
}

const fakeProcessMode = "FAKEAPI_TEST_PROCESS_MODE"

func TestFakeProcess(_ *testing.T) {
	switch os.Getenv(fakeProcessMode) {
	case "stdin":
		os.Args = []string{"fakeapi", "-exit-with-stdin", "-secrets-file", os.Getenv("FAKEAPI_TEST_SECRETS")}
	case "help":
		os.Args = []string{"fakeapi", "-h"}
	default:
		return
	}
	RunCommand()
}

func TestStdinClosureDoesNotClaimParentDeath(t *testing.T) {
	out := runFakeProcess(t, "stdin")
	if !strings.Contains(out, "fakeapi: stdin closed") {
		t.Errorf("log = %q, want the observed stdin closure", out)
	}
	if strings.Contains(out, "process that started this one is gone") {
		t.Errorf("log claimed the still-running test process was gone: %q", out)
	}
}

func TestReviewStdinReadError(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	out := runFakeProcessWithInput(t, "stdin", dir)
	reportedReadError := strings.Contains(out, "fakeapi: reading stdin:")
	reportedClosure := strings.Contains(out, "fakeapi: stdin closed")
	if !reportedReadError || reportedClosure {
		t.Errorf("reported read error=%v, reported closure=%v; want only the read error: %s", reportedReadError, reportedClosure, out)
	}
}

func TestExitWithStdinHelpDescribesLauncherConvention(t *testing.T) {
	out := runFakeProcess(t, "help")
	if !strings.Contains(out, "launcher pipe convention") {
		t.Errorf("help = %q, want the launcher pipe convention", out)
	}
	if strings.Contains(out, "which it does when the process that started this one ends") {
		t.Errorf("help claims stdin EOF proves parent death: %q", out)
	}
}

func runFakeProcess(t *testing.T, mode string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestFakeProcess$")
	cmd.Env = append(os.Environ(), fakeProcessMode+"="+mode, "FAKEAPI_TEST_SECRETS="+t.TempDir()+"/secrets.txt")
	cmd.Stdin = strings.NewReader("")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper in %s mode: %v\n%s", mode, err, &out)
	}
	return out.String()
}

func runFakeProcessWithInput(t *testing.T, mode string, stdin io.Reader) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestFakeProcess$")
	cmd.Env = append(os.Environ(), fakeProcessMode+"="+mode, "FAKEAPI_TEST_SECRETS="+t.TempDir()+"/secrets.txt")
	cmd.Stdin = stdin
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper with directory stdin: %v\n%s", err, &out)
	}
	return out.String()
}
