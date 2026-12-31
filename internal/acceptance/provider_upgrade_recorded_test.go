package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwaremint"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// applyRecorded applies the directory through a recorder that keeps the UIDs
// from create responses. A failed apply can leave objects outside state.
func (w walkthroughDir) applyRecorded() ([]byte, error) {
	w.t.Helper()
	endpointKey := provider.EnvVar("ENDPOINT")
	recorder := newPipelineRecorderWith(w.t, os.Getenv(endpointKey), w.destroyReceipts != nil || hardwareSweepPath() != "", nil, func(err error) { w.t.Error(err) })
	recorder.setResponseEdit(w.noteMade)
	return w.withRecorder(recorder).try("apply", "-auto-approve", "-input=false")
}

// paceUpgradeMints also routes the previous provider's reads and cleanup
// through the release schedule, which that binary predates.
func (w walkthroughDir) paceUpgradeMints() walkthroughDir {
	if os.Getenv(hardwaremint.FileEnv) == "" || os.Getenv(hardwaremint.HostEnv) == "" {
		return w
	}
	return w.withRecorder(newPipelineRecorder(w.t, os.Getenv(provider.EnvVar("ENDPOINT"))))
}

func (w walkthroughDir) withRecorder(recorder *pipelineRecorder) walkthroughDir {
	return w.withEndpoint(recorder.endpoint)
}

func (w walkthroughDir) withEndpoint(endpoint string) walkthroughDir {
	if w.env == nil {
		w.env = quietEnviron()
	}
	w.env = append(slices.Clip(w.env), provider.EnvVar("ENDPOINT")+"="+endpoint)
	return w
}

func (w walkthroughDir) noteMade(resp *http.Response) error {
	record := walkthroughCreateResponse(resp)
	made, err := realapi.CreatedObject(record)
	resp.Body = record.Body
	if err != nil {
		return err
	}
	if made.Kind == "cluster" && made.UID != "" {
		*w.madeUID = made.UID
	}
	if w.destroyReceipts != nil && made.ID != "" && realapi.ValidSweepUID(made.UID) {
		w.destroyReceipts.remember(resp.Request.URL, made)
	}
	return nil
}

// requireMade fails unless the cluster at path is the one that applyRecorded
// made.
func (w walkthroughDir) requireMade(path string) {
	w.t.Helper()
	if err := w.checkMade(path); err != nil {
		w.t.Fatal(err)
	}
}

func (w walkthroughDir) checkMade(path string) error {
	w.t.Helper()
	var row sweepRow
	if err := json.Unmarshal(landscapeRead(w.t, path, http.StatusOK), &row); err != nil {
		return err
	}
	if *w.madeUID == "" || row.UID != *w.madeUID {
		return fmt.Errorf("the cluster at %s has UID %q, and the platform answered the create with %q", path, row.UID, *w.madeUID)
	}
	return nil
}

// The apply ends before the cluster is active, and its state is lost.
func TestAFailedApplyStillTellsTheSweepItsCluster(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	fakeOnly(t, "the fixture supplies a local walkthrough")
	cli := newCLIRun(t)
	const id = "acc-recorded-create"
	const network = "acc-recorded-network"
	const subnet = "acc-recorded-subnet"
	const group = "acc-recorded-group"
	networking := recordedNetworking(network, subnet, group)
	t.Cleanup(func() {
		for _, resource := range slices.Backward(networking) {
			removeRecordedFake(t, resource.path)
		}
	})
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	names := startSweepList(t, endpoint)
	cli.write(subnetConfig(network, subnet) + securityGroupConfig(group, false) + fmt.Sprintf(`
resource %q "this" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool    = { %q = { node_count = 0 } }
  depends_on   = [%s, %s]
  timeouts { create = "1s" }
}
`, clusterType, id, clusterTypeRef, neverSettles, accWorkerPool, subnetAddr, securityGroupAddr))
	w := walkthroughDir{t: t, dir: cli.dir, madeUID: new(string), env: append(append(quietEnviron(), matrixTestEnv(t)...), "TF_CLI_CONFIG_FILE="+cli.rc,
		provider.EnvVar("ENDPOINT")+"="+endpoint)}
	if out, err := w.applyRecorded(); err == nil {
		t.Fatalf("the apply passed:\n%s", out)
	}
	uid := fakeUID(t, clusterAPIPath(id))
	w.requireMade(clusterAPIPath(id))
	raw, err := os.ReadFile(names)
	if want := "uid\tcluster\t" + id + "\t" + uid + "\t"; err != nil || !strings.Contains(string(raw), want) {
		t.Errorf("the sweep's list is %q, want a line with %q: %v", raw, want, err)
	}
	*w.madeUID = "00000000-0000-4000-8000-000000000001"
	if err := w.checkMade(clusterAPIPath(id)); err == nil || !strings.Contains(err.Error(), uid) {
		t.Errorf("a replacement passed for the cluster of the create: %v", err)
	}
	checkRecordedNetworking(t, names, networking, realapi.SweepObject{
		Kind: "cluster", ID: id, UID: uid, Region: accRegion, Project: accProject,
	})
}

type recordedObject struct {
	path   string
	object realapi.SweepObject
}

func recordedNetworking(network, subnet, group string) []recordedObject {
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/"
	return []recordedObject{
		{scope + "networks/" + network, realapi.SweepObject{Kind: "network", ID: network, Region: accRegion, Project: accProject}},
		{scope + "networks/" + network + "/subnets/" + subnet, realapi.SweepObject{Kind: "subnet", ID: subnet, Region: accRegion, Project: accProject, Parent: network}},
		{scope + "security-groups/" + group, realapi.SweepObject{Kind: "security group", ID: group, Region: accRegion, Project: accProject}},
	}
}

func checkRecordedNetworking(t *testing.T, names string, networking []recordedObject, cluster realapi.SweepObject) {
	t.Helper()
	list, err := realapi.ReadHardwareSweep(names, sweepFixtureRun, endpoint)
	want := map[realapi.SweepObject]bool{cluster: true}
	for i, resource := range networking {
		resource.object.UID = fakeUID(t, resource.path)
		networking[i] = resource
		want[resource.object] = true
	}
	if err != nil || len(list.Damaged) != 0 || !maps.Equal(list.Made, want) {
		t.Fatalf("the failed apply recorded %v, want %v: %v", list, want, err)
	}
	group := networking[len(networking)-1]
	removeRecordedFake(t, group.path)
	collection, _, _ := strings.Cut(group.path, "/"+group.object.ID)
	if err := postFake(collection, fmt.Sprintf(`{"id":%q,"displayName":"replacement"}`, group.object.ID)); err != nil {
		t.Fatal(err)
	}
	checkReplacementRead(t, group, names, want)
}

func checkReplacementRead(t *testing.T, old recordedObject, names string, want map[realapi.SweepObject]bool) {
	t.Helper()
	recorder := newPipelineRecorder(t, endpoint)
	api := currentAcceptanceAPI()
	api.endpoint = recorder.endpoint
	replacement, err := readFakeObjectWith(api, old.path)
	if err != nil || replacement.UID == "" || replacement.UID == old.object.UID {
		t.Fatalf("reading replacement at %s got %q: %v", old.path, replacement.UID, err)
	}
	list, err := realapi.ReadHardwareSweep(names, sweepFixtureRun, endpoint)
	if err != nil || len(list.Damaged) != 0 || !maps.Equal(list.Made, want) {
		t.Errorf("reading replacement UID %s changed the sweep list to %v: %v", replacement.UID, list, err)
	}
}

func removeRecordedFake(t *testing.T, path string) {
	t.Helper()
	var status int
	var body []byte
	var err error
	// The fake refuses a delete until enough reads have settled the create.
	testwait.Retry(context.WithoutCancel(t.Context()), 50, 0, func(int) (bool, time.Duration) {
		status, body, err = callFake(http.MethodDelete, path)
		if err != nil || status != http.StatusConflict {
			return true, 0
		}
		_, _, err = readFake(path)
		return err != nil, time.Millisecond
	})
	if err != nil || (status/100 != 2 && status != http.StatusNotFound) {
		t.Errorf("deleting %s returned %d: %s %v", path, status, body, err)
		return
	}
	awaitFakeGone(t, path)
}

// The previous release makes every kind through one recorder.
func TestTheRecorderTellsTheSweepOfEveryKind(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":%q,"uid":%q}`, sweptID, sweptUID)
	}))
	t.Cleanup(upstream.Close)
	names := startSweepList(t, upstream.URL)
	recorder := newPipelineRecorder(t, upstream.URL)
	want := map[realapi.SweepObject]bool{}
	for _, target := range sweepWireTargets {
		collection, _ := strings.CutSuffix(target.path, "/"+sweptID)
		resp, err := harnessHTTP.Post(recorder.endpoint+collection, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		for _, o := range sweptKinds {
			if o.Kind == target.kind {
				o.UID = sweptUID
				want[o] = true
			}
		}
	}
	list, err := realapi.ReadHardwareSweep(names, sweepFixtureRun, upstream.URL)
	if err != nil || len(want) != 8 || len(list.Damaged) != 0 || !maps.Equal(list.Made, want) {
		t.Errorf("the list has %v, want %v: %v", list, want, err)
	}
}

func TestTheRecorderReportsALostReceiptAndForwardsTheAnswer(t *testing.T) {
	names := filepath.Join(t.TempDir(), "names")
	savedNames := names + ".saved"
	body := fmt.Sprintf(`{"id":%q,"uid":%q}`, sweptID, sweptUID)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The pending receipt is on disk by the time the platform sees the create.
		// Move the list out of the way so recording the answer fails.
		if err := os.Rename(names, savedNames); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)
	if err := realapi.StartHardwareSweep(names, sweepFixtureRun, upstream.URL); err != nil {
		t.Fatal(err)
	}
	t.Setenv(realapi.HardwareSweepNames, names)
	t.Setenv(realapi.HardwareSweepRun, sweepFixtureRun)
	t.Setenv(provider.EnvVar("ENDPOINT"), upstream.URL)
	lost := make(chan error, 2)
	recorder := newPipelineRecorderWithReporter(t, upstream.URL, func(err error) { lost <- err })
	path := sweepTarget(t, "subnet").list
	resp, err := harnessHTTP.Post(recorder.endpoint+path, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got, readErr := io.ReadAll(resp.Body); readErr != nil || resp.StatusCode != http.StatusCreated || string(got) != body {
		t.Errorf("client received %d and %q, want 201 and %q: %v", resp.StatusCode, got, body, readErr)
	}
	want := fmt.Sprintf("subnet %q in region %q, project %q, parent %q with UID %q", sweptID, sweptRegion, sweptProject, sweptParent, sweptUID)
	if len(lost) != 1 {
		t.Fatalf("reported %d receipt errors, want one containing %q", len(lost), want)
	}
	if receiptErr := <-lost; !strings.Contains(receiptErr.Error(), want) {
		t.Errorf("reported %v, want an error containing %q", receiptErr, want)
	}
	pending, err := realapi.PendingSweepCreates(sweepFixtureBinding(savedNames))
	if err != nil || len(pending) != 1 || !slices.Contains(slices.Collect(maps.Values(pending)), path) {
		t.Errorf("pending receipts are %v, want one for POST %s: %v", pending, path, err)
	}
}
