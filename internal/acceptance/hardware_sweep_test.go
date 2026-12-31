package acceptance

import (
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestSweepRefusesRemoteEndpointWithoutNames(t *testing.T) {
	var dials atomic.Int32
	previous := http.DefaultTransport
	base, ok := previous.(*http.Transport)
	if !ok {
		t.Fatalf("default transport has type %T, want *http.Transport", previous)
	}
	transport := base.Clone()
	transport.Proxy = nil
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("unexpected sweep dial")
	}
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })

	t.Setenv(realapi.HardwareSweepNames, "")
	setListlessSweepEnv(t, "https://api.example.com")
	_, err := sweepRunFor(sweptRegion)
	checkSweepError(t, err, realapi.HardwareSweepNames, "only removes what a run recorded")
	if got := dials.Load(); got != 0 {
		t.Errorf("the refused sweep tried to dial %d times", got)
	}
}

func TestSweepAcceptsLoopbackWithoutNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case sweepWireToken:
			fmt.Fprint(w, `{"access_token":"sweep-access-token","expires_in":3600,"token_type":"Bearer"}`)
		case "/v1/regions/global/projects":
			fmt.Fprint(w, `{"projects":[]}`)
		default:
			t.Errorf("unexpected sweep request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv(realapi.HardwareSweepNames, "")
	setListlessSweepEnv(t, server.URL)
	if _, err := sweepRunFor(sweptRegion); err != nil {
		t.Fatal(err)
	}
}

func setListlessSweepEnv(t *testing.T, endpoint string) {
	t.Helper()
	forgetSweepRuns()
	t.Cleanup(forgetSweepRuns)
	target, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"K0RDENT_ENDPOINT": endpoint, "K0RDENT_CLIENT_ID": "sweep-client", "K0RDENT_CLIENT_SECRET": "sweep-client-secret",
		"K0RDENT_API_KEY": "", "K0RDENT_POLL_INTERVAL": "", sweepConfirm: target.Host,
	} {
		t.Setenv(k, v)
	}
}

func TestHardwareSweepNames(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	var names string
	uids := map[string]string{}
	for _, prefix := range []string{"acc-", "up-terraform-", "up-tofu-", "tf-live-storage-", "rapi-hw-"} {
		id := prefix + "ours"
		uids[id] = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(uids)+1)
		names += "cluster\t" + id + "\nuid\tcluster\t" + id + "\t" + uids[id] + "\ttest\texample\t-\n"
	}
	var lists int
	var deleted []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST":
			fmt.Fprint(w, `{"access_token":"sweep-access-token-1","expires_in":3600,"token_type":"Bearer"}`)
		case r.Method == "DELETE":
			deleted = append(deleted, filepath.Base(r.URL.Path))
			w.WriteHeader(404)
			fmt.Fprint(w, sweepNotFound)
		case strings.HasSuffix(r.URL.Path, "/clusters"):
			lists++
			fmt.Fprintf(w, `{"clusters":[{"id":"acc-foreign"},{"id":"up-tofu-ours-old"},{"id":"up-terraform-other"},{"id":"tf-live-storage-other"},{"id":"rapi-hw-other"},{"id":"keep"},{"id":"rapi-hw-ours","uid":%q}]}`, uids["rapi-hw-ours"])
		case strings.Contains(r.URL.Path, "/clusters/"):
			id := filepath.Base(r.URL.Path)
			if slices.Contains(deleted, id) {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, sweepNotFound)
				return
			}
			fmt.Fprintf(w, `{"uid":%q}`, uids[id])
		default:
			fmt.Fprint(w, emptySweepLists)
		}
	}))
	defer server.Close()
	appendSweepFixture(t, startSweepList(t, server.URL), names)
	forgetSweepRuns()
	t.Cleanup(forgetSweepRuns)
	for k, v := range map[string]string{"K0RDENT_ENDPOINT": server.URL, "K0RDENT_CLIENT_ID": "fake", "K0RDENT_CLIENT_SECRET": "sweep-client-secret-1", "K0RDENT_API_KEY": "", "K0RDENT_REGION": "test", "K0RDENT_PROJECT": "example", sweepConfirm: strings.TrimPrefix(server.URL, "http://")} {
		t.Setenv(k, v)
	}
	err := runSweepers("test")
	if got := strings.Join(deleted, " "); got != "acc-ours rapi-hw-ours tf-live-storage-ours up-terraform-ours up-tofu-ours" {
		t.Errorf("deleted %s, sweep %v", got, err)
	}
	for _, want := range []string{"acc-foreign", "up-tofu-ours-old", "up-terraform-other", "tf-live-storage-other", "rapi-hw-other", `project still lists cluster "rapi-hw-ours"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if lists != 1 {
		t.Errorf("cluster lists %d", lists)
	}
}

// TestHardwareSweepLeavesWhatTheRunDidNotCreate covers names already in use,
// names reused after deletion, and names taken before creation. It also checks
// a replacement returned by the first UID lookup and a listed cluster with no
// UID.
func TestHardwareSweepLeavesWhatTheRunDidNotCreate(t *testing.T) {
	clusters := `{"clusters":[{"id":"up-tofu-walkthrough","uid":"00000000-0000-4000-8000-000000000001"},{"id":"keep","uid":"00000000-0000-4000-8000-000000000009"}]}`
	var deleted []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST":
			fmt.Fprint(w, `{"access_token":"sweep-access-token-1","expires_in":3600,"token_type":"Bearer"}`)
		case r.Method == "DELETE":
			deleted = append(deleted, filepath.Base(r.URL.Path))
			w.WriteHeader(404)
			fmt.Fprint(w, sweepNotFound)
		case strings.HasSuffix(r.URL.Path, "/clusters"):
			fmt.Fprint(w, clusters)
		case strings.HasSuffix(r.URL.Path, "/clusters/acc-ours"):
			fmt.Fprint(w, `{"uid":"00000000-0000-4000-8000-000000000004"}`)
		case strings.HasSuffix(r.URL.Path, "/clusters/acc-replaced"):
			fmt.Fprint(w, `{"uid":"00000000-0000-4000-8000-000000000007"}`)
		default:
			fmt.Fprint(w, emptySweepLists)
		}
	}))
	defer server.Close()
	path := startSweepList(t, server.URL)
	forgetSweepRuns()
	t.Cleanup(forgetSweepRuns)
	for k, v := range map[string]string{"K0RDENT_ENDPOINT": server.URL, "K0RDENT_CLIENT_ID": "fake", "K0RDENT_CLIENT_SECRET": "sweep-client-secret-1", "K0RDENT_API_KEY": "", "K0RDENT_REGION": "test", "K0RDENT_PROJECT": "example", sweepConfirm: strings.TrimPrefix(server.URL, "http://")} {
		t.Setenv(k, v)
	}
	t.Setenv(realapi.HardwareSweepSnapshot, "1")
	if err := runSweepers("test"); err != nil || len(deleted) != 0 {
		t.Fatalf("the snapshot deleted %v: %v", deleted, err)
	}
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	forgetSweepRuns()
	for _, id := range []string{"up-tofu-walkthrough", "acc-reused", "acc-ours", "acc-refused", "acc-replaced", "acc-nameless"} {
		if err := realapi.RecordHardwareName(sweepFixtureBinding(path), "cluster", id); err != nil {
			t.Fatal(err)
		}
	}
	for id, uid := range map[string]string{"acc-reused": "00000000-0000-4000-8000-000000000003", "acc-ours": "00000000-0000-4000-8000-000000000004",
		"acc-replaced": "00000000-0000-4000-8000-000000000006", "acc-nameless": "00000000-0000-4000-8000-000000000008"} {
		if err := realapi.RecordSweepUID(sweepFixtureBinding(path), realapi.SweepObject{Kind: "cluster", ID: id, UID: uid, Region: "test", Project: "example"}); err != nil {
			t.Fatal(err)
		}
	}
	clusters = `{"clusters":[{"id":"up-tofu-walkthrough","uid":"00000000-0000-4000-8000-000000000001"},{"id":"acc-reused","uid":"00000000-0000-4000-8000-000000000002"},{"id":"acc-refused","uid":"00000000-0000-4000-8000-000000000005"},{"id":"acc-replaced","uid":"00000000-0000-4000-8000-000000000007"},{"id":"acc-nameless"}]}`
	err := runSweepers("test")
	if got := strings.Join(deleted, " "); got != "acc-ours" {
		t.Errorf("deleted %q, want only this run's cluster", got)
	}
	checkSweepError(t, err, `"up-tofu-walkthrough" was there before this run`, `"acc-reused" has UID`,
		`"acc-refused" has UID`, `"acc-replaced" has UID "00000000-0000-4000-8000-000000000007"`, `"acc-nameless" has UID`)
}

// emptySweepLists answers any list with no rows.
const emptySweepLists = `{"fileStores":[],"vpcs":[],"peerings":[],"clusters":[],"instanceGroups":[],"networks":[],"subnets":[],"securityGroups":[],"projects":[],"subscriptions":[]}`

const (
	sweptID      = "acc-taken"
	sweptUID     = "00000000-0000-4000-8000-000000000001"
	foreignUID   = "00000000-0000-4000-8000-000000000002"
	sweptHook    = "00000000-0000-4000-8000-0000000000aa"
	sweptParent  = "parent-listed"
	sweptOrg     = "org-listed"
	sweptRegion  = "test"
	sweptProject = "example"
)

// sweptKinds are all nine kinds, as the platform of sweepAgainst lists them.
var sweptKinds = []realapi.SweepObject{
	{Kind: "file store", ID: sweptID, Region: sweptRegion, Project: sweptProject},
	{Kind: "VPC peering", ID: sweptID, Region: sweptRegion, Project: sweptProject, Parent: sweptParent},
	{Kind: "cluster", ID: sweptID, Region: sweptRegion, Project: sweptProject},
	{Kind: "instance group", ID: sweptID, Region: sweptRegion, Project: sweptProject},
	{Kind: "subnet", ID: sweptID, Region: sweptRegion, Project: sweptProject, Parent: sweptParent},
	{Kind: "network", ID: sweptID, Region: sweptRegion, Project: sweptProject},
	{Kind: "security group", ID: sweptID, Region: sweptRegion, Project: sweptProject},
	{Kind: "project", ID: sweptID, Parent: sweptOrg},
	{Kind: "webhook subscription", ID: sweptID + ".example.com/" + sweptHook},
}

const sweepFixtureRun = "sweep-test"

func startSweepList(t *testing.T, endpoint string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "names")
	if err := realapi.StartHardwareSweep(path, sweepFixtureRun, endpoint); err != nil {
		t.Fatal(err)
	}
	t.Setenv(realapi.HardwareSweepNames, path)
	t.Setenv(realapi.HardwareSweepRun, sweepFixtureRun)
	t.Setenv(provider.EnvVar("ENDPOINT"), endpoint)
	return path
}

func sweepFixtureBinding(path string) realapi.SweepList {
	return realapi.SweepList{Path: path, Run: sweepFixtureRun, Endpoint: os.Getenv(provider.EnvVar("ENDPOINT"))}
}

func appendSweepFixture(t *testing.T, path, records string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(records)
	if err = errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
}

// sweepAgainst runs a sweep with one object of each kind. List responses use
// the UID in listed. For each individual read, the test calls now with the
// number of writes so far. sweepAgainst returns the writes and the sweep error.
func sweepAgainst(t *testing.T, records func(path string), listed string, now func(writes int) string, answer int) ([]string, error) {
	t.Helper()
	var mu sync.Mutex
	var writes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			fmt.Fprint(w, `{"access_token":"sweep-access-token-2","expires_in":3600,"token_type":"Bearer"}`)
		case r.Method != http.MethodGet:
			writes = append(writes, r.Method+" "+r.URL.Path)
			w.WriteHeader(answer)
			fmt.Fprint(w, sweepWriteAnswer(answer))
		case strings.Contains(r.URL.Path, "/projects/"+sweptID+"/"):
			fmt.Fprint(w, emptySweepLists)
		case slices.ContainsFunc(sweepWireTargets, func(target sweepWireTarget) bool { return target.path == r.URL.Path }):
			consumers := "[{}]"
			if answer != http.StatusConflict && slices.ContainsFunc(writes, func(write string) bool { return strings.HasPrefix(write, "PATCH ") }) {
				consumers = "[]"
			}
			fmt.Fprintf(w, `{"id":%q,"uid":%q,"consumers":%s,"state":"active","etag":"current","operation":{"executionId":"running"}}`, sweptID, now(len(writes)), consumers)
		case strings.HasSuffix(r.URL.Path, "/"+sweptID):
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, sweepNotFound)
		default:
			row := fmt.Sprintf(`{"id":%q,"uid":%q,"organizationId":%q}`, sweptID, listed, sweptOrg)
			parent := fmt.Sprintf(`{"id":%q,"uid":"00000000-0000-4000-8000-000000000003"}`, sweptParent)
			fmt.Fprintf(w, `{"fileStores":[%[1]s],"vpcs":[%[2]s],"peerings":[%[1]s],"clusters":[%[1]s],"instanceGroups":[%[1]s],"networks":[%[2]s,%[1]s],"subnets":[%[1]s],
				"securityGroups":[%[1]s],"projects":[%[1]s],"regions":[{"id":"test","type":"regional"}],
				"subscriptions":[{"id":%[3]q,"url":"https://%[4]s.example.com/hook"}]}`, row, parent, sweptHook, sweptID)
		}
	}))
	defer server.Close()
	path := startSweepList(t, server.URL)
	recordSweepFixtureNames(t, path)
	records(path)
	forgetSweepRuns()
	t.Cleanup(forgetSweepRuns)
	for k, v := range map[string]string{"K0RDENT_ENDPOINT": server.URL, "K0RDENT_CLIENT_ID": "sweep-client-2", "K0RDENT_CLIENT_SECRET": "sweep-client-secret-2", "K0RDENT_API_KEY": "",
		"K0RDENT_REGION": sweptRegion, "K0RDENT_PROJECT": sweptProject, "K0RDENT_POLL_INTERVAL": "1ms", "K0RDENT_OPERATION_TIMEOUT": "1s", sweepConfirm: strings.TrimPrefix(server.URL, "http://")} {
		t.Setenv(k, v)
	}
	err := runSweepers(sweptRegion)
	return writes, err
}

func recordSweepFixtureNames(t *testing.T, path string) {
	t.Helper()
	for _, o := range sweptKinds {
		if o.Kind == "webhook subscription" {
			appendSweepFixture(t, path, o.Kind+"\t"+o.ID+"\n")
			continue
		}
		if err := realapi.RecordHardwareName(sweepFixtureBinding(path), o.Kind, o.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// TestHardwareSweepNeverWritesToAForeignObject checks that the sweep skips
// objects when the record lacks a UID, has a different UID, or belongs to a
// different scope.
func TestHardwareSweepNeverWritesToAForeignObject(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	record := func(edit func(*realapi.SweepObject)) func(string) {
		return func(path string) {
			for _, o := range sweptKinds {
				o.UID = foreignUID
				edit(&o)
				if err := realapi.RecordSweepUID(sweepFixtureBinding(path), o); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for name, records := range map[string]func(string){
		"no UID":          func(string) {},
		"another UID":     record(func(o *realapi.SweepObject) { o.UID = sweptUID }),
		"another region":  record(func(o *realapi.SweepObject) { o.Region = "elsewhere" }),
		"another project": record(func(o *realapi.SweepObject) { o.Project = "other" }),
		"another parent":  record(func(o *realapi.SweepObject) { o.Parent = "ours" }),
	} {
		t.Run(name, func(t *testing.T) {
			writes, err := sweepAgainst(t, records, foreignUID, func(int) string { return foreignUID }, http.StatusNoContent)
			if len(writes) != 0 {
				t.Errorf("the sweep sent %v", writes)
			}
			for _, o := range sweptKinds {
				want := o.Kind + " " + strconv.Quote(o.ID) + " has UID"
				if o.Kind == "project" {
					want = "unexpected project " + strconv.Quote(o.ID)
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("the sweep doesn't report the %s: %v", o.Kind, err)
				}
			}
		})
	}
}

func recordSwept(t *testing.T, kinds ...string) func(string) {
	return func(path string) {
		for _, o := range sweptKinds {
			o.UID = sweptUID
			if len(kinds) != 0 && !slices.Contains(kinds, o.Kind) {
				continue
			}
			if err := realapi.RecordSweepUID(sweepFixtureBinding(path), o); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestHardwareSweepReadsTheUIDAgainBeforeADelete replaces each listed object
// with another of the same name before the sweep tries to delete it.
func TestHardwareSweepReadsTheUIDAgainBeforeADelete(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	writes, err := sweepAgainst(t, recordSwept(t), sweptUID, func(int) string { return foreignUID }, http.StatusNoContent)
	if len(writes) != 0 || err == nil {
		t.Errorf("the sweep sent %v and returned %v", writes, err)
	}
}

// TestHardwareSweepReadsTheUIDAgainBeforeEveryLaterWrite replaces a busy object
// before the sweep can cancel its operation, clear its consumers, or retry a
// write.
func TestHardwareSweepReadsTheUIDAgainBeforeEveryLaterWrite(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	const (
		cluster = "/v1/regions/test/projects/example/compute/clusters/" + sweptID
		store   = "/v1/regions/test/projects/example/storage/file-stores/" + sweptID
	)
	for _, tc := range []struct {
		name, kind string
		want       []string // writes to the run's object before replacement
	}{
		{"before the cancel", "cluster", []string{"DELETE " + cluster}},
		{"before the second delete", "cluster", []string{"DELETE " + cluster, "POST " + cluster + "/cancel"}},
		{"before the consumers go", "file store", nil},
		{"before the consumers go again", "file store", []string{"PATCH " + store}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes, err := sweepAgainst(t, recordSwept(t, tc.kind), foreignUID, func(writes int) string {
				if writes < len(tc.want) {
					return sweptUID
				}
				return foreignUID
			}, http.StatusConflict)
			if !slices.Equal(writes, tc.want) {
				t.Errorf("the sweep sent %v, want only %v", writes, tc.want)
			}
			if err == nil || !strings.Contains(err.Error(), foreignUID) {
				t.Errorf("the sweep returned %v", err)
			}
		})
	}
}

func TestHardwareSweepDeletesWhatTheRunMade(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	for _, target := range sweepWireTargets {
		t.Run(target.kind, func(t *testing.T) {
			requests, err := sweepOnWire(t, target, sweepWire{replies: []sweepReply{{status: http.StatusNotFound}}})
			checkSweepWrites(t, target, requests, http.MethodDelete)
			checkSweepReads(t, target, requests, http.StatusOK, http.StatusNotFound)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

const (
	sweepWireProject = "/v1/regions/" + sweptRegion + "/projects/" + sweptProject
	sweepWireVPCs    = sweepWireProject + "/networking/vpcs"
	sweepWireNets    = sweepWireProject + "/networking/networks"
	sweepWireToken   = "/v1/regions/global/auth/token"
	sweepNotFound    = `{"error":{"code":404,"message":"not found","requestId":"sweep-request"}}`
)

type sweepWireTarget struct {
	kind, key, list, path string
}

var sweepWireTargets = []sweepWireTarget{
	{"file store", "fileStores", sweepWireProject + "/storage/file-stores", sweepWireProject + "/storage/file-stores/" + sweptID},
	{"VPC peering", "peerings", sweepWireVPCs + "/" + sweptParent + "/peerings", sweepWireVPCs + "/" + sweptParent + "/peerings/" + sweptID},
	{"cluster", "clusters", sweepWireProject + "/compute/clusters", sweepWireProject + "/compute/clusters/" + sweptID},
	{"instance group", "instanceGroups", sweepWireProject + "/compute/instance-groups", sweepWireProject + "/compute/instance-groups/" + sweptID},
	{"subnet", "subnets", sweepWireNets + "/" + sweptParent + "/subnets", sweepWireNets + "/" + sweptParent + "/subnets/" + sweptID},
	{"network", "networks", sweepWireNets, sweepWireNets + "/" + sweptID},
	{"security group", "securityGroups", sweepWireProject + "/networking/security-groups", sweepWireProject + "/networking/security-groups/" + sweptID},
	{"project", "projects", "/v1/regions/global/projects", "/v1/regions/global/organizations/" + sweptOrg + "/projects/" + sweptID},
}

type sweepWireRequest struct {
	method, path, body, etag, remote, operation, uid, state string
	status                                                  int
}

type sweepReply struct {
	status            int
	replace, deleting bool
	operation         string
	nextRead          int
}

// A scripted read with an empty state returns 404.
type sweepReadStep struct {
	state, uid               string
	reconciling, missingETag bool
}

type sweepWire struct {
	replies               []sweepReply
	readSteps             []sweepReadStep
	requests              []sweepWireRequest
	reads, nextRead       int
	uid, operation        string
	state                 string
	missingUID, consumers bool
	fresh, gone, deleting bool
}

func sweepOnWire(t *testing.T, target sweepWireTarget, wire sweepWire) ([]sweepWireRequest, error) {
	t.Helper()
	wire.uid = sweptUID
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		wire.serve(t, target, w, r)
	}))
	defer server.Close()
	path := startSweepList(t, server.URL)
	if err := realapi.RecordHardwareName(sweepFixtureBinding(path), target.kind, sweptID); err != nil {
		t.Fatal(err)
	}
	recordSwept(t, target.kind)(path)
	setSweepWireEnv(t, server.URL)
	err := runSweepers(sweptRegion)
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(wire.requests), err
}

func setSweepWireEnv(t *testing.T, endpoint string) {
	t.Helper()
	for k, v := range map[string]string{
		"K0RDENT_ENDPOINT": endpoint, "K0RDENT_CLIENT_ID": "sweep-client-3", "K0RDENT_CLIENT_SECRET": "sweep-client-secret-3",
		"K0RDENT_API_KEY": "", "K0RDENT_REGION": sweptRegion, "K0RDENT_PROJECT": sweptProject,
		"K0RDENT_POLL_INTERVAL": "1ms", "K0RDENT_OPERATION_TIMEOUT": "3s",
		sweepConfirm: strings.TrimPrefix(endpoint, "http://"),
	} {
		t.Setenv(k, v)
	}
}

func (s *sweepWire) serve(t *testing.T, target sweepWireTarget, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	request := sweepWireRequest{method: r.Method, path: r.URL.Path, remote: r.RemoteAddr}
	defer func() { s.requests = append(s.requests, request) }()
	switch {
	case request.path == sweepWireToken:
		fmt.Fprint(w, `{"access_token":"sweep-access-token-3","expires_in":3600,"token_type":"Bearer"}`)
	case r.Method != http.MethodGet:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading %s %s: %v", r.Method, r.URL.Path, err)
		}
		request.body = string(body)
		request.status = s.write(r.Method)
		s.answerWrite(t, w, request.status)
	case request.path == target.path:
		request.status = s.read(t, target, w, &request)
	default:
		s.list(target, w, request.path)
	}
}

func (s *sweepWire) write(method string) int {
	reply := sweepReply{status: http.StatusNoContent}
	if len(s.replies) != 0 {
		reply, s.replies = s.replies[0], s.replies[1:]
	}
	if reply.status >= 200 && reply.status < 300 || reply.status == http.StatusNotFound {
		switch method {
		case http.MethodDelete:
			s.gone = true
		case http.MethodPatch:
			s.consumers = false
		}
	}
	if reply.replace {
		s.uid, s.gone = foreignUID, false
	}
	if reply.operation != "" {
		s.operation = reply.operation
	}
	s.deleting = reply.deleting
	s.nextRead = reply.nextRead
	return reply.status
}

func (*sweepWire) answerWrite(t *testing.T, w http.ResponseWriter, status int) {
	if status == 0 {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			err = conn.Close()
		}
		if err != nil {
			t.Errorf("dropping connection: %v", err)
		}
		return
	}
	w.WriteHeader(status)
	if status != http.StatusNoContent {
		fmt.Fprint(w, sweepWriteAnswer(status))
	}
}

func sweepWriteAnswer(status int) string {
	if status == http.StatusNotFound {
		return sweepNotFound
	}
	return "{}"
}

func (s *sweepWire) applyReadStep() sweepReadStep {
	if len(s.readSteps) == 0 {
		return sweepReadStep{}
	}
	step := s.readSteps[min(s.reads, len(s.readSteps)-1)]
	s.state, s.uid = step.state, cmp.Or(step.uid, sweptUID)
	s.gone, s.deleting = step.state == "", false
	return step
}

func (s *sweepWire) read(t *testing.T, target sweepWireTarget, w http.ResponseWriter, request *sweepWireRequest) int {
	step := s.applyReadStep()
	s.reads++
	if s.fresh {
		w.Header().Set("Connection", "close")
	}
	code := http.StatusOK
	if s.nextRead != 0 {
		code, s.nextRead = s.nextRead, 0
		w.Header().Set("Retry-After", "60")
	} else if s.gone {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, sweepNotFound)
		return http.StatusNotFound
	}
	state, stateKey := cmp.Or(s.state, "active"), "state"
	if target.kind == "project" {
		stateKey = "status"
	}
	if s.deleting {
		state, s.gone = "deleting", true
	}
	request.state, request.operation = state, s.operation
	row := map[string]any{"id": sweptID, stateKey: state, "reconciling": step.reconciling}
	if !step.missingETag {
		request.etag = fmt.Sprintf("etag-%d", s.reads)
		row["etag"] = request.etag
	}
	if !s.missingUID {
		request.uid = s.uid
		row["uid"] = s.uid
	}
	if s.consumers {
		row["consumers"] = []any{struct{}{}}
	}
	if s.operation != "" {
		row["operation"] = map[string]string{"executionId": s.operation}
	}
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(row); err != nil {
		t.Errorf("writing %s read response: %v", target.kind, err)
	}
	return code
}

func (s *sweepWire) list(target sweepWireTarget, w http.ResponseWriter, path string) {
	switch {
	case path == target.list && !s.gone:
		fmt.Fprintf(w, `{%q:[{"id":%q,"uid":%q,"organizationId":%q}]}`, target.key, sweptID, s.uid, sweptOrg)
	case path == sweepWireVPCs:
		fmt.Fprintf(w, `{"vpcs":[{"id":%q}]}`, sweptParent)
	case path == sweepWireNets && target.kind == "subnet":
		fmt.Fprintf(w, `{"networks":[{"id":%q}]}`, sweptParent)
	case path == "/v1/regions":
		fmt.Fprintf(w, `{"regions":[{"id":%q,"type":"regional"}]}`, sweptRegion)
	default:
		fmt.Fprint(w, emptySweepLists)
	}
}

func checkSweepWrites(t *testing.T, target sweepWireTarget, requests []sweepWireRequest, methods ...string) {
	t.Helper()
	var got, want []string
	for _, method := range methods {
		path := target.path
		if method == http.MethodPost {
			path += "/cancel"
		}
		want = append(want, method+" "+path)
	}
	for i, request := range requests {
		if request.method == http.MethodGet || request.path == sweepWireToken {
			continue
		}
		got = append(got, request.method+" "+request.path)
		if i == 0 {
			t.Errorf("%s %s had no preceding request", request.method, request.path)
			continue
		}
		read := requests[i-1]
		if read.method != http.MethodGet || read.path != target.path || read.status != http.StatusOK {
			t.Errorf("%s %s followed %s %s (%d), want GET %s (200)", request.method, request.path, read.method, read.path, read.status, target.path)
		}
		if read.uid != sweptUID {
			t.Errorf("%s %s followed a read with UID %q", request.method, request.path, read.uid)
		}
		checkSweepWriteBody(t, request, read)
	}
	if !slices.Equal(got, want) {
		t.Errorf("writes %v, want %v", got, want)
	}
}

func checkSweepWriteBody(t *testing.T, request, read sweepWireRequest) {
	t.Helper()
	switch request.method {
	case http.MethodDelete:
		if request.body != "" {
			t.Errorf("DELETE sent %q", request.body)
		}
	case http.MethodPatch:
		var body struct {
			Consumers []json.RawMessage
			Etag      string
		}
		if err := json.Unmarshal([]byte(request.body), &body); err != nil || body.Consumers == nil || len(body.Consumers) != 0 || body.Etag != read.etag {
			t.Errorf("PATCH sent %s, want empty consumers and etag %q", request.body, read.etag)
		}
	case http.MethodPost:
		if want := fmt.Sprintf(`{"executionId":%q}`, read.operation); request.body != want || read.operation == "" {
			t.Errorf("cancel sent %s, want %s", request.body, want)
		}
	}
}

var sweepUnansweredReplies = []struct {
	name   string
	status int
	fresh  bool
}{
	{"504", http.StatusGatewayTimeout, false},
	{"502", http.StatusBadGateway, false},
	{"503", http.StatusServiceUnavailable, false},
	{"429", http.StatusTooManyRequests, false},
	{"401", http.StatusUnauthorized, false},
	{"drop on a fresh connection", 0, true},
	{"drop on a reused connection", 0, false},
}

func TestHardwareSweepWritesOnWire(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	t.Run("delete meets a replacement", sweepDeleteMeetsReplacement)
	t.Run("change meets a replacement", sweepChangeMeetsReplacement)
	t.Run("replacement after patch", sweepReplacementAfterPatch)
	t.Run("delete retry", sweepDeleteRetry)
	t.Run("unanswered delete worked", sweepUnansweredDeleteWorked)
	t.Run("change retry", sweepChangeRetry)
	t.Run("patch refusal and conflict", sweepPatchRefusalAndConflict)
	t.Run("read refusal", sweepReadRefusal)
	t.Run("wait after acceptance", sweepWaitAfterAcceptance)
	t.Run("cluster delete conflict", sweepClusterDeleteConflict)
}

func TestHardwareSweepWaitsForInstanceGroup(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	target := sweepTarget(t, "instance group")
	t.Run("updating", func(t *testing.T) {
		wire := sweepWire{readSteps: []sweepReadStep{{state: "updating"}, {state: "updating"}, {state: "active"}, {}}}
		checkScriptedSweep(t, target, wire, "GET updating, GET updating, GET active, DELETE 204, GET 404", "")
	})
	t.Run("delete conflict", func(t *testing.T) {
		wire := sweepWire{replies: []sweepReply{{status: http.StatusConflict}, {status: http.StatusConflict}}}
		checkScriptedSweep(t, target, wire, "GET active, DELETE 409, GET active, DELETE 409, GET active, DELETE 204, GET 404", "")
	})
}

func TestHardwareSweepRetriesFailedTeardown(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	target := sweepTarget(t, "instance group")
	active, deleting, failed := sweepReadStep{state: "active"}, sweepReadStep{state: "deleting"}, sweepReadStep{state: "failed"}
	accepted, conflict := sweepReply{status: http.StatusNoContent}, sweepReply{status: http.StatusConflict}
	for _, tc := range []struct {
		name, want, problem string
		reads               []sweepReadStep
		replies             []sweepReply
	}{
		{
			name: "accepted then failed", reads: []sweepReadStep{active, failed, {}},
			want: "GET active, DELETE 204, GET failed, DELETE 204, GET 404",
		},
		{
			name: "already deleting", reads: []sweepReadStep{deleting, failed, {}},
			want: "GET deleting, GET failed, DELETE 204, GET 404",
		},
		{
			name: "failed twice", reads: []sweepReadStep{active, deleting, failed, deleting, failed},
			want:    "GET active, DELETE 204, GET deleting, GET failed, DELETE 204, GET deleting, GET failed",
			problem: "teardown failed, and so did a second one",
		},
		{
			name: "first failure still shown", reads: []sweepReadStep{active, failed, failed, failed, failed, failed, failed, deleting, {}},
			want: "GET active, DELETE 204, GET failed, DELETE 204, GET failed, GET failed, GET failed, GET failed, GET failed, GET deleting, GET 404",
		},
		{
			name: "foreign UID at failure", reads: []sweepReadStep{active, deleting, {state: "failed", uid: foreignUID}},
			want: "GET active, DELETE 204, GET deleting, GET failed", problem: foreignUID,
		},
		{
			name: "teardown retry conflict", reads: []sweepReadStep{active, failed, failed, {}}, replies: []sweepReply{accepted, conflict},
			want: "GET active, DELETE 204, GET failed, DELETE 409, GET failed, DELETE 204, GET 404",
		},
		{
			name: "first teardown resumes after retry conflict", reads: []sweepReadStep{active, failed, deleting, failed, {}},
			replies: []sweepReply{accepted, conflict},
			want:    "GET active, DELETE 204, GET failed, DELETE 409, GET deleting, GET failed, DELETE 204, GET 404",
		},
		{
			name: "cancelled create", reads: []sweepReadStep{{state: "creating"}, {state: "creating"}, failed, deleting, {}},
			replies: []sweepReply{accepted, conflict},
			want:    "GET creating, DELETE 204, GET creating, GET failed, DELETE 409, GET deleting, GET 404",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkScriptedSweep(t, target, sweepWire{readSteps: tc.reads, replies: tc.replies}, tc.want, tc.problem)
		})
	}
}

func TestHardwareSweepFileStoreStates(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	target := sweepTarget(t, "file store")
	for _, tc := range []struct {
		name, want, problem string
		wire                sweepWire
	}{
		{
			name: "failed with consumers", wire: sweepWire{consumers: true, readSteps: []sweepReadStep{{state: "failed"}, {}}},
			want: "GET failed, DELETE 204, GET 404",
		},
		{
			name: "failed during cooldown", wire: sweepWire{readSteps: []sweepReadStep{{state: "failed"}, {state: "failed"}, {}},
				replies: []sweepReply{{status: http.StatusConflict}}},
			want: "GET failed, DELETE 409, GET failed, DELETE 204, GET 404",
		},
		{
			name: "active with consumers but no ETag", wire: sweepWire{consumers: true, readSteps: []sweepReadStep{{state: "active", missingETag: true}}},
			want: "GET active", problem: "has consumers but no ETag",
		},
		{
			name: "creating with consumers", wire: sweepWire{consumers: true, readSteps: []sweepReadStep{{state: "creating"}, {state: "active"}, {state: "active"}, {}}},
			want: "GET creating, GET active, PATCH 204, GET active, DELETE 204, GET 404",
		},
		{
			name: "reconciling with consumers", wire: sweepWire{consumers: true, readSteps: []sweepReadStep{{state: "active", reconciling: true}, {state: "active"}, {state: "active"}, {}}},
			want: "GET active, GET active, PATCH 204, GET active, DELETE 204, GET 404",
		},
		{
			name: "active and reconciling", wire: sweepWire{readSteps: []sweepReadStep{{state: "active", reconciling: true}, {state: "active"}, {}}},
			want: "GET active, GET active, DELETE 204, GET 404",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkScriptedSweep(t, target, tc.wire, tc.want, tc.problem)
		})
	}
}

func checkScriptedSweep(t *testing.T, target sweepWireTarget, wire sweepWire, want, problem string) {
	t.Helper()
	requests, err := sweepOnWire(t, target, wire)
	if problem != "" {
		checkSweepError(t, err, target.kind, sweptID, problem)
	} else if err != nil {
		t.Error(err)
	}
	var writes []string
	for step := range strings.SplitSeq(want, ", ") {
		method, _, _ := strings.Cut(step, " ")
		if method != http.MethodGet {
			writes = append(writes, method)
		}
	}
	checkSweepWrites(t, target, requests, writes...)
	checkSweepTrace(t, target, requests, want)
}

func checkSweepTrace(t *testing.T, target sweepWireTarget, requests []sweepWireRequest, want string) {
	t.Helper()
	var steps []string
	lists := 0
	for _, request := range requests {
		if request.method == http.MethodGet && request.path == target.list {
			lists++
		}
		if lists == 0 && request.path == target.path {
			steps = append(steps, request.method+" "+cmp.Or(request.state, strconv.Itoa(request.status)))
		}
	}
	if got := strings.Join(steps, ", "); got != want || lists != 1 {
		t.Errorf("before the final list, got %q, want %q, saw %d lists", got, want, lists)
	}
}

func sweepDeleteMeetsReplacement(t *testing.T) {
	for _, target := range sweepWireTargets {
		t.Run(target.kind, func(t *testing.T) {
			for _, reply := range sweepUnansweredReplies {
				t.Run(reply.name, func(t *testing.T) {
					requests, err := sweepOnWire(t, target, sweepWire{fresh: reply.fresh,
						replies: []sweepReply{{status: reply.status, replace: true}}})
					checkSweepWrites(t, target, requests, http.MethodDelete)
					checkSweepReplacement(t, target, requests, err)
					if reply.status == 0 {
						checkSweepDroppedConnection(t, requests, reply.fresh)
					}
				})
			}
		})
	}
}

func checkSweepReplacement(t *testing.T, target sweepWireTarget, requests []sweepWireRequest, err error) {
	t.Helper()
	if target.kind == "project" {
		checkSweepError(t, err, "unexpected project "+strconv.Quote(sweptID))
	} else {
		checkSweepError(t, err, target.kind, sweptID, foreignUID)
	}
	for i := len(requests) - 1; i >= 0; i-- {
		write := requests[i]
		if write.method == http.MethodGet || write.path == sweepWireToken {
			continue
		}
		if i+1 == len(requests) {
			t.Errorf("no read after %s %s", write.method, write.path)
			return
		}
		// A project's contents are read again before the project itself.
		next := slices.IndexFunc(requests[i+1:], func(r sweepWireRequest) bool { return r.path == target.path })
		if next < 0 {
			t.Errorf("no read of %s after %s %s", target.path, write.method, write.path)
			return
		}
		read := requests[i+1+next]
		if read.method != http.MethodGet || read.path != target.path || read.status != http.StatusOK || read.uid != foreignUID {
			t.Errorf("%s %s followed by %+v, want GET %s with UID %q", write.method, write.path, read, target.path, foreignUID)
		}
		return
	}
	t.Error("no write to the original object")
}

func checkSweepError(t *testing.T, err error, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("sweep returned %v, want %q", err, part)
		}
	}
}

func checkSweepReads(t *testing.T, target sweepWireTarget, requests []sweepWireRequest, want ...int) {
	t.Helper()
	var got []int
	for _, request := range requests {
		if request.method == http.MethodGet && request.path == target.path {
			got = append(got, request.status)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("reads of %s answered %v, want %v", target.path, got, want)
	}
}

func TestEmptyPoolCleanupUsesTheCreateUID(t *testing.T) {
	t.Setenv(realapi.HardwareSweepNames, "")
	conflict := sweepReply{status: http.StatusConflict}
	timeout := sweepReply{status: http.StatusGatewayTimeout}
	cancel := sweepReply{status: http.StatusOK}
	for _, tc := range []struct {
		name                                 string
		createConflict, replaced, missingUID bool
		replies                              []sweepReply
		writes                               []string
		reads                                []int
		lastUID                              string
		wantError                            string
	}{
		{name: "name taken before apply", createConflict: true},
		{name: "replaced after create", replaced: true, reads: []int{200}, lastUID: foreignUID},
		{name: "replaced after cancel", replies: []sweepReply{conflict, {status: 200, replace: true}},
			writes: []string{"DELETE", "POST"}, reads: []int{200, 200, 200}, lastUID: foreignUID},
		{name: "replaced after delete conflict", replies: []sweepReply{{status: 409, replace: true}},
			writes: []string{"DELETE"}, reads: []int{200, 200}, lastUID: foreignUID},
		{name: "replaced after delete timeout", replies: []sweepReply{{status: 504, replace: true}},
			writes: []string{"DELETE"}, reads: []int{200, 200}, lastUID: foreignUID},
		{name: "cancel and delete", replies: []sweepReply{conflict, cancel},
			writes: []string{"DELETE", "POST", "DELETE"}, reads: []int{200, 200, 200, 404}},
		{name: "cancel and delete after timeout", replies: []sweepReply{timeout, conflict, cancel},
			writes: []string{"DELETE", "DELETE", "POST", "DELETE"}, reads: []int{200, 200, 200, 200, 404}},
		{name: "delete refused", replies: []sweepReply{{status: 403}},
			writes: []string{"DELETE"}, reads: []int{200}, wantError: "DELETE answered 403"},
		{name: "ownership could not be verified", missingUID: true, reads: []int{200}, wantError: `has UID ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := sweepTarget(t, "cluster")
			wire := sweepWire{uid: sweptUID, state: "creating", operation: "running", replies: tc.replies, missingUID: tc.missingUID}
			requests, err := emptyPoolCleanupOnWire(t, target, wire, tc.createConflict, tc.replaced)
			if tc.wantError != "" {
				checkSweepError(t, err, tc.wantError)
			} else if err != nil {
				t.Error(err)
			}
			checkSweepWrites(t, target, requests, tc.writes...)
			checkSweepReads(t, target, requests, tc.reads...)
			if tc.createConflict && len(requests) != 0 {
				t.Errorf("cleanup sent requests without a recorded UID: %v", requests)
			}
			if tc.lastUID != "" && (len(requests) == 0 || requests[len(requests)-1].uid != tc.lastUID) {
				t.Errorf("cleanup did not stop at the read of UID %q: %v", tc.lastUID, requests)
			}
		})
	}
}

func TestEmptyPoolRecordsOnlyItsOwnCreateResponse(t *testing.T) {
	t.Setenv(realapi.HardwareSweepNames, "")
	target := sweepTarget(t, "cluster")
	cluster := realapi.SweepObject{Kind: "cluster", ID: sweptID, Region: sweptRegion, Project: sweptProject}
	for _, tc := range []struct {
		name, method, path, id string
		status                 int
		matched                bool
	}{
		{"read", "GET", target.path, sweptID, 200, false},
		{"cancel", "POST", target.path + "/cancel", sweptID, 200, false},
		{"conflict", "POST", target.list, sweptID, 409, false},
		{"different name", "POST", target.list, "acc-other", 201, false},
		{"different project", "POST", strings.Replace(target.list, "/projects/"+sweptProject, "/projects/other", 1), sweptID, 201, false},
		{"different region", "POST", strings.Replace(target.list, "/regions/"+sweptRegion, "/regions/other", 1), sweptID, 201, false},
		{"this cluster", "POST", target.list, sweptID, 202, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &pipelineRecorder{}
			noted := recordEmptyPoolCreate(recorder, cluster)
			body := fmt.Sprintf(`{"id":%q,"uid":%q}`, tc.id, sweptUID)
			resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(body)),
				Request: &http.Request{Method: tc.method, URL: &url.URL{Path: tc.path}}}
			defer resp.Body.Close()
			if err := recorder.recordResponse(resp); err != nil {
				t.Fatal(err)
			}
			got := noted.Load()
			if tc.matched {
				want := cluster
				want.UID = sweptUID
				if got == nil || *got != want {
					t.Errorf("recorded %+v, want %+v", got, want)
				}
			} else if got != nil {
				t.Errorf("recorded %+v from another response", got)
			}
			if raw, err := io.ReadAll(resp.Body); err != nil || string(raw) != body {
				t.Errorf("response body is %q, want %q: %v", raw, body, err)
			}
		})
	}
}

func emptyPoolCleanupOnWire(t *testing.T, target sweepWireTarget, wire sweepWire, createConflict, replaced bool) ([]sweepWireRequest, error) {
	t.Helper()
	if createConflict {
		wire.uid = foreignUID
	}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path == target.list {
			if createConflict {
				answerEmptyPoolCreate(t, w, http.StatusConflict, wire.uid)
				return
			}
			answerEmptyPoolCreate(t, w, http.StatusCreated, sweptUID)
			if replaced {
				wire.uid = foreignUID
			}
			return
		}
		wire.serve(t, target, w, r)
	}))
	t.Cleanup(server.Close)
	setSweepWireEnv(t, server.URL)
	recorder := newPipelineRecorder(t, server.URL)
	cluster := realapi.SweepObject{Kind: "cluster", ID: sweptID, Region: sweptRegion, Project: sweptProject}
	noted := recordEmptyPoolCreate(recorder, cluster)
	status, uid := sendEmptyPoolCreate(t, recorder.endpoint+target.list)
	wantStatus, wantUID := http.StatusCreated, sweptUID
	if createConflict {
		wantStatus, wantUID = http.StatusConflict, foreignUID
	}
	if status != wantStatus || uid != wantUID {
		t.Fatalf("create returned %d with UID %q, want %d with UID %q", status, uid, wantStatus, wantUID)
	}
	err := cleanupEmptyPoolCluster(t, sweptID, noted.Load())
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(wire.requests), err
}

func answerEmptyPoolCreate(t *testing.T, w http.ResponseWriter, status int, uid string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(status)
	body := gzip.NewWriter(w)
	_, err := fmt.Fprintf(body, `{"id":%q,"uid":%q}`, sweptID, uid)
	if err = errors.Join(err, body.Close()); err != nil {
		t.Error(err)
	}
}

func sendEmptyPoolCreate(t *testing.T, collection string) (int, string) {
	t.Helper()
	client := &http.Client{Transport: provider.NewPlatformTransport()}
	resp, err := client.Post(collection, "application/json", strings.NewReader(fmt.Sprintf(`{"id":%q}`, sweptID)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var row sweepRow
	if err := json.NewDecoder(resp.Body).Decode(&row); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, row.UID
}

func checkSweepDroppedConnection(t *testing.T, requests []sweepWireRequest, fresh bool) {
	t.Helper()
	for i := 1; i < len(requests); i++ {
		write := requests[i]
		if write.method != http.MethodGet && write.path != sweepWireToken && write.status == 0 {
			if gotFresh := write.remote != requests[i-1].remote; gotFresh != fresh {
				t.Errorf("%s %s after %s used fresh connection %v, want %v", write.method, write.path, requests[i-1].remote, gotFresh, fresh)
			}
			return
		}
	}
	t.Error("the server did not drop a write")
}

func sweepTarget(t *testing.T, kind string) sweepWireTarget {
	t.Helper()
	for _, target := range sweepWireTargets {
		if target.kind == kind {
			return target
		}
	}
	t.Fatalf("unknown sweep test kind %q", kind)
	return sweepWireTarget{}
}

type sweepWireChange struct{ kind, method string }

var sweepWireChanges = []sweepWireChange{{"cluster", http.MethodPost}, {"file store", http.MethodPatch}}

func (change sweepWireChange) fixture() (sweepWire, []string) {
	if change.method == http.MethodPost {
		return sweepWire{operation: "before-conflict",
			replies: []sweepReply{{status: http.StatusConflict, operation: "running"}}}, []string{http.MethodDelete}
	}
	return sweepWire{consumers: true}, nil
}

func sweepChangeMeetsReplacement(t *testing.T) {
	for _, change := range sweepWireChanges {
		target := sweepTarget(t, change.kind)
		t.Run(change.kind, func(t *testing.T) {
			for _, reply := range sweepUnansweredReplies {
				t.Run(reply.name, func(t *testing.T) {
					wire, writes := change.fixture()
					wire.fresh = reply.fresh
					wire.replies = append(wire.replies, sweepReply{status: reply.status, replace: true})
					requests, err := sweepOnWire(t, target, wire)
					checkSweepWrites(t, target, requests, append(writes, change.method)...)
					checkSweepReplacement(t, target, requests, err)
					if reply.status == 0 {
						checkSweepDroppedConnection(t, requests, reply.fresh)
					}
				})
			}
		})
	}
}

func sweepReplacementAfterPatch(t *testing.T) {
	target := sweepTarget(t, "file store")
	requests, err := sweepOnWire(t, target, sweepWire{consumers: true,
		replies: []sweepReply{{status: http.StatusOK, replace: true}}})
	checkSweepWrites(t, target, requests, http.MethodPatch)
	checkSweepReplacement(t, target, requests, err)
}

func sweepDeleteRetry(t *testing.T) {
	for _, target := range sweepWireTargets {
		t.Run(target.kind, func(t *testing.T) {
			for _, code := range []int{http.StatusGatewayTimeout, http.StatusTooManyRequests, http.StatusUnauthorized, 0} {
				t.Run(strconv.Itoa(code), func(t *testing.T) {
					requests, err := sweepOnWire(t, target, sweepWire{replies: []sweepReply{{status: code}}})
					checkSweepWrites(t, target, requests, http.MethodDelete, http.MethodDelete)
					checkSweepReads(t, target, requests, http.StatusOK, http.StatusOK, http.StatusNotFound, http.StatusNotFound)
					if err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

func sweepUnansweredDeleteWorked(t *testing.T) {
	for _, target := range sweepWireTargets {
		t.Run(target.kind, func(t *testing.T) {
			requests, err := sweepOnWire(t, target, sweepWire{
				operation: "deleting-operation", replies: []sweepReply{{status: http.StatusGatewayTimeout, deleting: true}},
			})
			checkSweepWrites(t, target, requests, http.MethodDelete)
			checkSweepReads(t, target, requests, http.StatusOK, http.StatusOK, http.StatusNotFound, http.StatusNotFound)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func sweepChangeRetry(t *testing.T) {
	for _, change := range sweepWireChanges {
		t.Run(change.kind, func(t *testing.T) {
			target := sweepTarget(t, change.kind)
			wire, writes := change.fixture()
			wire.replies = append(wire.replies, sweepReply{status: http.StatusGatewayTimeout}, sweepReply{status: http.StatusOK})
			requests, err := sweepOnWire(t, target, wire)
			checkSweepWrites(t, target, requests, append(writes, change.method, change.method, http.MethodDelete)...)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func sweepPatchRefusalAndConflict(t *testing.T) {
	target := sweepTarget(t, "file store")
	t.Run("403", func(t *testing.T) {
		requests, err := sweepOnWire(t, target, sweepWire{consumers: true, replies: []sweepReply{{status: http.StatusForbidden}}})
		checkSweepWrites(t, target, requests, http.MethodPatch)
		checkSweepReads(t, target, requests, http.StatusOK, http.StatusOK)
		checkSweepError(t, err, target.kind, sweptID, "PATCH", "403")
		if err != nil && strings.Contains(err.Error(), "gave up waiting") {
			t.Errorf("sweep timed out: %v", err)
		}
	})
	t.Run("409 twice", func(t *testing.T) {
		requests, err := sweepOnWire(t, target, sweepWire{consumers: true, replies: []sweepReply{
			{status: http.StatusConflict}, {status: http.StatusConflict}, {status: http.StatusOK},
		}})
		checkSweepWrites(t, target, requests, http.MethodPatch, http.MethodPatch, http.MethodPatch, http.MethodDelete)
		if err != nil {
			t.Fatal(err)
		}
	})
}

func sweepReadRefusal(t *testing.T) {
	target := sweepTarget(t, "cluster")
	for _, code := range []int{http.StatusOK, http.StatusInternalServerError, http.StatusForbidden} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			requests, err := sweepOnWire(t, target, sweepWire{nextRead: code, missingUID: code == http.StatusOK})
			checkSweepWrites(t, target, requests)
			checkSweepReads(t, target, requests, code, http.StatusOK)
			if code == http.StatusOK {
				checkSweepError(t, err, sweptID, `has UID ""`)
			} else {
				checkSweepError(t, err, sweptID, "GET", strconv.Itoa(code))
			}
		})
	}
}

func sweepWaitAfterAcceptance(t *testing.T) {
	target := sweepTarget(t, "cluster")
	t.Run("replacement", func(t *testing.T) {
		requests, err := sweepOnWire(t, target, sweepWire{replies: []sweepReply{{status: http.StatusNoContent, replace: true}}})
		checkSweepWrites(t, target, requests, http.MethodDelete)
		checkSweepReplacement(t, target, requests, err)
	})
	t.Run("temporary read failure", func(t *testing.T) {
		requests, err := sweepOnWire(t, target, sweepWire{replies: []sweepReply{{status: http.StatusNoContent, nextRead: http.StatusTooManyRequests}}})
		checkSweepWrites(t, target, requests, http.MethodDelete)
		checkSweepReads(t, target, requests, http.StatusOK, http.StatusTooManyRequests, http.StatusNotFound, http.StatusNotFound)
		if err != nil {
			t.Fatal(err)
		}
	})
}

func sweepClusterDeleteConflict(t *testing.T) {
	target := sweepTarget(t, "cluster")
	t.Run("already deleting", func(t *testing.T) {
		requests, err := sweepOnWire(t, target, sweepWire{operation: "running", replies: []sweepReply{
			{status: http.StatusConflict, deleting: true},
		}})
		checkSweepWrites(t, target, requests, http.MethodDelete)
		checkSweepReads(t, target, requests, http.StatusOK, http.StatusOK, http.StatusNotFound, http.StatusNotFound)
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no operation", func(t *testing.T) {
		requests, err := sweepOnWire(t, target, sweepWire{replies: []sweepReply{
			{status: http.StatusConflict}, {status: http.StatusConflict},
		}})
		checkSweepWrites(t, target, requests, http.MethodDelete, http.MethodDelete)
		checkSweepError(t, err, sweptID, "names no operation to cancel", "409")
	})
	for _, cancelCode := range []int{http.StatusOK, http.StatusNotFound, http.StatusConflict} {
		t.Run(strconv.Itoa(cancelCode), func(t *testing.T) {
			requests, err := sweepOnWire(t, target, sweepWire{operation: "running", replies: []sweepReply{
				{status: http.StatusConflict}, {status: cancelCode}, {status: http.StatusConflict}, {status: http.StatusConflict},
			}})
			checkSweepWrites(t, target, requests, http.MethodDelete, http.MethodPost, http.MethodDelete, http.MethodDelete, http.MethodDelete)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSweepSendOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, want string
		body               io.Reader
	}{
		{name: "nil body", method: http.MethodDelete},
		{name: "NoBody", method: http.MethodDelete, body: strings.NewReader("")},
		{name: "JSON body", method: http.MethodPatch, body: strings.NewReader(`{"consumers":[]}`), want: `{"consumers":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, "https://sweep.example.test", tc.body)
			if err != nil {
				t.Fatal(err)
			}
			original := req.Body
			if editErr := sendOnce(t.Context(), req); editErr != nil {
				t.Fatal(editErr)
			}
			if req.GetBody != nil || req.Body == nil || req.Body == http.NoBody {
				t.Fatal("the request can be replayed")
			}
			if len(tc.want) != 0 && req.Body != original {
				t.Error("the JSON body changed")
			}
			defer req.Body.Close()
			body, err := io.ReadAll(req.Body)
			if err != nil || string(body) != tc.want || req.ContentLength != int64(len(tc.want)) {
				t.Errorf("read %q with length %d and error %v, want %q", body, req.ContentLength, err, tc.want)
			}
		})
	}
}

func TestSweepWriteUsesTheReadBearer(t *testing.T) {
	t.Parallel()
	const bearer = "Bearer sweep-token-from-read"
	var methods []string
	client, err := k0rdent.New("https://sweep.example.test", k0rdent.WithTransport(capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
		methods = append(methods, req.Method)
		if req.Method == http.MethodGet {
			read := req.Clone(req.Context())
			read.Header.Set("Authorization", bearer)
			body := fmt.Sprintf(`{"uid":%q}`, sweptUID)
			return &http.Response{StatusCode: http.StatusOK, Request: read, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if req.Header.Get("Authorization") != bearer {
			t.Error("the write did not use the read's bearer")
		}
		if req.GetBody != nil || req.Body == nil || req.Body == http.NoBody {
			t.Error("the write can be replayed")
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(sweepNotFound))}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	o := realapi.SweepObject{Kind: "network", Region: sweptRegion, Project: sweptProject, ID: sweptID, UID: sweptUID}
	run := &sweepRun{meta: &provider.Meta{Client: client}, made: map[realapi.SweepObject]bool{o: true},
		names: map[string]bool{"network\t" + sweptID: true}}
	run.meta.Wait.Timeout = time.Second
	if err := run.sweepOne(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(methods, []string{http.MethodGet, http.MethodDelete}) {
		t.Errorf("requests %v, want GET and DELETE", methods)
	}
}

func TestHardwareSweepReportsATornLineAfterCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, snapshot string
		want           []string
	}{
		{"final sweep", "", []string{"DELETE /v1/regions/test/projects/example/compute/clusters/" + sweptID}},
		{"snapshot", "1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(realapi.HardwareSweepSnapshot, tc.snapshot)
			writes, err := sweepAgainst(t, func(path string) {
				recordSwept(t, "cluster")(path)
				appendSweepFixture(t, path, "cluster\tacc-fragment")
			}, sweptUID, func(int) string { return sweptUID }, http.StatusNotFound)
			if !slices.Equal(writes, tc.want) {
				t.Errorf("the sweep sent %v, want %v", writes, tc.want)
			}
			want := fmt.Sprintf("line %d: torn hardware sweep record", len(sweptKinds)+3)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("the sweep returned %v, want %q", err, want)
			}
		})
	}
}

func TestHardwareSweepRejectsWrongListBinding(t *testing.T) {
	for _, mismatch := range []string{"run", "endpoint"} {
		t.Run(mismatch, func(t *testing.T) {
			writes, err := sweepAgainst(t, func(path string) {
				if mismatch == "endpoint" {
					path = startSweepList(t, "https://other.example.test")
					recordSweepFixtureNames(t, path)
				}
				recordSwept(t, "cluster")(path)
				if mismatch == "run" {
					t.Setenv(realapi.HardwareSweepRun, "another-run")
				}
			}, sweptUID, func(int) string { return sweptUID }, http.StatusNotFound)
			if len(writes) != 0 || err == nil || !strings.Contains(err.Error(), mismatch+" does not match") {
				t.Errorf("the sweep sent %v and returned %v", writes, err)
			}
		})
	}
}

func TestHardwareSweepRejectsMissingUIDs(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	for _, uid := range []string{"-", ""} {
		t.Run(strconv.Quote(uid), func(t *testing.T) {
			writes, err := sweepAgainst(t, func(path string) {
				appendSweepFixture(t, path, "uid\tcluster\t"+sweptID+"\t"+uid+"\t"+sweptRegion+"\t"+sweptProject+"\t-\n")
			}, "", func(int) string { return "" }, http.StatusNotFound)
			want := fmt.Sprintf("line %d: invalid hardware sweep UID", len(sweptKinds)+2)
			if len(writes) != 0 || err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("the sweep sent %v and returned %v, want %q", writes, err, want)
			}
		})
	}
}

type finalSweepReply struct {
	status int
	body   string
}

func finalSweepFixture(t *testing.T, replies map[string][]finalSweepReply, deletes ...string) (string, func() []sweepWireRequest) {
	t.Helper()
	var mu sync.Mutex
	var requests []sweepWireRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		if r.Method == http.MethodPost && path == sweepWireToken {
			fmt.Fprint(w, `{"access_token":"sweep-access-token-final","expires_in":3600,"token_type":"Bearer"}`)
			return
		}
		answers := replies[path]
		if r.Method == http.MethodDelete && slices.Contains(deletes, path) && len(answers) > 0 && answers[0].status == http.StatusOK {
			replies[path] = []finalSweepReply{{http.StatusNotFound, sweepNotFound}}
			requests = append(requests, sweepWireRequest{method: r.Method, path: path, status: http.StatusNoContent})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("sweep sent %s %s", r.Method, path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if len(answers) == 0 {
			requests = append(requests, sweepWireRequest{method: r.Method, path: path, status: http.StatusOK})
			fmt.Fprint(w, emptySweepLists)
			return
		}
		answer := answers[0]
		if len(answers) > 1 {
			replies[path] = answers[1:]
		}
		// Some test responses contain invalid JSON or use the wrong type for the UID.
		uid := ""
		var view sweepView
		if json.Unmarshal([]byte(answer.body), &view) == nil {
			if text, ok := view.UID.(string); ok {
				uid = text
			}
		}
		requests = append(requests, sweepWireRequest{method: r.Method, path: path, status: answer.status, uid: uid})
		w.WriteHeader(answer.status)
		fmt.Fprint(w, answer.body)
	}))
	t.Cleanup(server.Close)
	for k, v := range map[string]string{
		"K0RDENT_ENDPOINT": server.URL, "K0RDENT_CLIENT_ID": "sweep-client-final", "K0RDENT_CLIENT_SECRET": "sweep-client-secret-final",
		"K0RDENT_API_KEY": "", "K0RDENT_REGION": sweptRegion, "K0RDENT_PROJECT": sweptProject,
		"K0RDENT_POLL_INTERVAL": "1ms", "K0RDENT_OPERATION_TIMEOUT": "1s",
		sweepConfirm: strings.TrimPrefix(server.URL, "http://"),
	} {
		t.Setenv(k, v)
	}
	return startSweepList(t, server.URL), func() []sweepWireRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
}

func TestHardwareSweepDeletesRecordsInKindOrder(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	objects := slices.Clone(sweptKinds[:8])
	objects[2].Project = "second"
	objects[2].ID = "acc-second-project"
	objects[3].Project = sweptID
	objects[5].Region = "other"
	paths := []string{
		sweepTarget(t, "file store").path, sweepTarget(t, "VPC peering").path,
		"/v1/regions/test/projects/second/compute/clusters/acc-second-project",
		sweepWireProject + "/compute/clusters/unprefixed",
		"/v1/regions/test/projects/" + sweptID + "/compute/instance-groups/" + sweptID, sweepTarget(t, "subnet").path,
		"/v1/regions/other/projects/example/networking/networks/" + sweptID,
		sweepTarget(t, "security group").path, sweepTarget(t, "project").path,
	}
	objects = slices.Insert(objects, 3, realapi.SweepObject{Kind: "cluster", ID: "unprefixed", Region: sweptRegion, Project: sweptProject})
	replies := map[string][]finalSweepReply{
		"/v1/regions": {{http.StatusOK, `{"regions":[{"id":"test","type":"regional"},{"id":"other","type":"regional"}]}`}},
	}
	for _, path := range paths {
		replies[path] = []finalSweepReply{{http.StatusOK, fmt.Sprintf(`{"uid":%q,"state":"active"}`, foreignUID)}}
	}
	list, requests := finalSweepFixture(t, replies, paths...)
	for _, object := range slices.Backward(objects) {
		object.UID = foreignUID
		if err := realapi.RecordSweepUID(sweepFixtureBinding(list), object); err != nil {
			t.Fatal(err)
		}
	}
	recordFinalSweepObjects(t, list, objects[2])
	if err := runSweepers(sweptRegion + ",other"); err != nil {
		t.Fatal(err)
	}
	first := requests()
	checkRecordedDeletes(t, first, foreignUID, paths...)
	checkSweepReads(t, sweepWireTarget{path: paths[2]}, first, http.StatusOK, http.StatusOK, http.StatusNotFound, http.StatusNotFound, http.StatusNotFound)
	if err := runSweepers(sweptRegion + ",other"); err != nil {
		t.Fatal(err)
	}
	checkRecordedDeletes(t, requests()[len(first):], foreignUID)
}

func TestHardwareSweepReportsOnlyListedReplacements(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	for _, visible := range []bool{false, true} {
		t.Run(fmt.Sprintf("listed=%t", visible), func(t *testing.T) {
			network := realapi.SweepObject{Kind: "network", ID: sweptID, Region: "other", Project: sweptProject}
			cluster := realapi.SweepObject{Kind: "cluster", ID: sweptID, Region: sweptRegion, Project: "second"}
			unprefixed := realapi.SweepObject{Kind: "cluster", ID: "unprefixed", Region: sweptRegion, Project: sweptProject}
			peering, subnet := sweptKinds[1], sweptKinds[4]
			paths := []string{
				"/v1/regions/other/projects/example/networking/networks/" + sweptID,
				"/v1/regions/test/projects/second/compute/clusters/" + sweptID,
				sweepWireProject + "/compute/clusters/unprefixed",
				sweepTarget(t, peering.Kind).path, sweepTarget(t, subnet.Kind).path,
			}
			replies := replacementSweepReplies(t, paths, visible)
			list, requests := finalSweepFixture(t, replies)
			recordFinalSweepObjects(t, list, network, cluster, unprefixed, peering, subnet)
			for _, o := range []realapi.SweepObject{peering, subnet} {
				if err := realapi.RecordHardwareName(sweepFixtureBinding(list), o.Kind, o.ID); err != nil {
					t.Fatal(err)
				}
			}
			err := runSweepers(sweptRegion + ",other")
			if visible {
				checkSweepError(t, err, fmt.Sprintf("VPC peering %q has UID %q", sweptID, foreignUID), fmt.Sprintf("subnet %q has UID %q", sweptID, foreignUID))
				if err != nil && strings.Count(err.Error(), "\n") != 1 {
					t.Errorf("want only the two listed replacements, got %v", err)
				}
			} else if err != nil {
				t.Error(err)
			}
			for _, path := range paths {
				checkSweepReads(t, sweepWireTarget{path: path}, requests(), http.StatusOK, http.StatusOK)
			}
		})
	}
}

func replacementSweepReplies(t *testing.T, paths []string, visible bool) map[string][]finalSweepReply {
	t.Helper()
	replies := map[string][]finalSweepReply{}
	for _, path := range paths {
		replies[path] = []finalSweepReply{{http.StatusOK, fmt.Sprintf(`{"uid":%q}`, foreignUID)}}
	}
	if visible {
		replies[sweepWireNets] = []finalSweepReply{{http.StatusOK, fmt.Sprintf(`{"networks":[{"id":%q}]}`, sweptParent)}}
		replies[sweepWireVPCs] = []finalSweepReply{{http.StatusOK, fmt.Sprintf(`{"vpcs":[{"id":%q}]}`, sweptParent)}}
		for _, kind := range []string{"VPC peering", "subnet"} {
			target := sweepTarget(t, kind)
			replies[target.list] = []finalSweepReply{{http.StatusOK, fmt.Sprintf(`{%q:[{"id":%q,"uid":%q}]}`, target.key, sweptID, foreignUID)}}
		}
	}
	return replies
}

func TestHardwareSweepKeepsAnOccupiedProject(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	project := sweepTarget(t, "project")
	const networkList = "/v1/regions/other/projects/" + sweptID + "/networking/networks"
	path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
		project.path:  {{http.StatusOK, fmt.Sprintf(`{"uid":%q}`, sweptUID)}},
		"/v1/regions": {{http.StatusOK, `{"regions":[{"id":"test","type":"regional"},{"id":"other","type":"regional"}]}`}},
		networkList:   {{http.StatusOK, `{"networks":[{"id":"keep-unrecorded"}]}`}},
	})
	recordFinalSweepObjects(t, path, realapi.SweepObject{Kind: "project", ID: sweptID, Parent: sweptOrg})
	checkSweepError(t, runSweepers(sweptRegion), "refusing to delete project", "it still holds network keep-unrecorded in other")
	checkSweepReads(t, project, requests(), http.StatusOK, http.StatusOK)
}

func checkRecordedDeletes(t *testing.T, requests []sweepWireRequest, uid string, paths ...string) {
	t.Helper()
	var got []string
	for i, request := range requests {
		if request.method != http.MethodDelete {
			continue
		}
		got = append(got, request.path)
		if i == 0 {
			t.Fatalf("delete of %s had no preceding request", request.path)
		}
		read := requests[i-1]
		if read.method != http.MethodGet || read.path != request.path || read.status != http.StatusOK || read.uid != uid {
			t.Errorf("delete of %s followed %+v, want GET of that path with UID %s", request.path, read, uid)
		}
	}
	if !slices.Equal(got, paths) {
		t.Errorf("deleted %v, want %v", got, paths)
	}
}

func recordFinalSweepObjects(t *testing.T, path string, objects ...realapi.SweepObject) {
	t.Helper()
	for _, o := range objects {
		o.UID = sweptUID
		if err := realapi.RecordSweepUID(sweepFixtureBinding(path), o); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHardwareSweepChecksEveryRecordedScope(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	targets := []struct {
		object realapi.SweepObject
		path   string
	}{
		{realapi.SweepObject{Kind: "VPC peering", ID: sweptID, Region: sweptRegion, Project: sweptProject, Parent: sweptParent}, sweepTarget(t, "VPC peering").path},
		{realapi.SweepObject{Kind: "cluster", ID: "acc-hidden", Region: sweptRegion, Project: sweptProject}, sweepWireProject + "/compute/clusters/acc-hidden"},
		{realapi.SweepObject{Kind: "cluster", ID: "acc-second-project", Region: sweptRegion, Project: "second"}, "/v1/regions/test/projects/second/compute/clusters/acc-second-project"},
		{realapi.SweepObject{Kind: "cluster", ID: "unprefixed", Region: sweptRegion, Project: sweptProject}, sweepWireProject + "/compute/clusters/unprefixed"},
		{realapi.SweepObject{Kind: "network", ID: sweptID, Region: "other", Project: sweptProject}, "/v1/regions/other/projects/example/networking/networks/" + sweptID},
		{realapi.SweepObject{Kind: "subnet", ID: sweptID, Region: sweptRegion, Project: sweptProject, Parent: sweptParent}, sweepTarget(t, "subnet").path},
	}
	replies := map[string][]finalSweepReply{}
	var want []string
	for _, target := range targets {
		replies[target.path] = []finalSweepReply{{http.StatusNotFound, sweepNotFound}, {http.StatusOK, fmt.Sprintf(`{"uid":%q}`, sweptUID)}}
		want = append(want, target.path)
	}
	path, requests := finalSweepFixture(t, replies)
	for i := len(targets) - 1; i >= 0; i-- {
		recordFinalSweepObjects(t, path, targets[i].object)
	}
	err := runSweepers(sweptRegion + ",other")
	for _, target := range targets {
		o := target.object
		checkSweepError(t, err, fmt.Sprintf("%s %q in region %q, project %q and parent %q is still there", o.Kind, o.ID, o.Region, o.Project, o.Parent))
	}
	checkFinalSweepOrder(t, requests(), want)
}

func checkFinalSweepOrder(t *testing.T, requests []sweepWireRequest, want []string) {
	t.Helper()
	var got []string
	var lists int
	for _, read := range requests {
		if read.path == sweepTarget(t, "cluster").list {
			lists++
		}
		if slices.Contains(want, read.path) {
			if lists == 1 {
				got = append(got, read.path)
			}
		}
	}
	if !slices.Equal(got, want) || lists != 1 {
		t.Errorf("final reads %v after %d cluster lists, want %v after one list", got, lists, want)
	}
}

func TestHardwareSweepCannotProveAnUnreadableObjectGone(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	const clusterPath = "/v1/regions/test/projects/" + sweptID + "/compute/clusters/" + sweptID
	for _, tc := range []struct {
		name  string
		reply finalSweepReply
	}{
		{"gone", finalSweepReply{http.StatusNotFound, sweepNotFound}},
		{"replaced", finalSweepReply{http.StatusOK, fmt.Sprintf(`{"uid":%q}`, foreignUID)}},
		{"still there", finalSweepReply{http.StatusOK, fmt.Sprintf(`{"uid":%q}`, sweptUID)}},
		{"no UID", finalSweepReply{http.StatusOK, "{}"}},
		{"unrecorded", finalSweepReply{http.StatusNotFound, sweepNotFound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := sweepTarget(t, "project")
			path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
				clusterPath:  {{http.StatusNotFound, sweepNotFound}, {http.StatusForbidden, "{}"}},
				project.path: {{http.StatusNotFound, sweepNotFound}, tc.reply},
			})
			recordFinalSweepObjects(t, path, realapi.SweepObject{Kind: "cluster", ID: sweptID, Region: sweptRegion, Project: sweptID})
			want := []string{clusterPath}
			if tc.name != "unrecorded" {
				recordFinalSweepObjects(t, path, realapi.SweepObject{Kind: "project", ID: sweptID, Parent: sweptOrg})
				want = append(want, project.path)
			} else {
				t.Cleanup(func() { checkSweepReads(t, project, requests()) })
			}
			err := runSweepers(sweptRegion)
			checkSweepError(t, err, fmt.Sprintf(`cluster %q in region %q, project %q and parent "" couldn't be proven gone`, sweptID, sweptRegion, sweptID), "GET answered 403")
			checkFinalSweepOrder(t, requests(), want)
		})
	}
}

func TestHardwareSweepContinuesAfterAForbiddenRead(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	cluster, network := sweepTarget(t, "cluster"), sweepTarget(t, "network")
	path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
		cluster.path: {{http.StatusForbidden, "{}"}, {http.StatusNotFound, sweepNotFound}},
		network.path: {{http.StatusOK, fmt.Sprintf(`{"uid":%q}`, sweptUID)}},
	}, network.path)
	recordSwept(t, cluster.kind, network.kind)(path)
	err := runSweepers(sweptRegion)
	checkSweepError(t, err, fmt.Sprintf("cluster %q GET answered 403", sweptID))
	checkSweepReads(t, cluster, requests(), http.StatusForbidden, http.StatusNotFound)
	checkRecordedDeletes(t, requests(), sweptUID, network.path)
}

func TestHardwareSweepRetriesFinalReads(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	target := sweepTarget(t, "cluster")
	timeout := finalSweepReply{http.StatusGatewayTimeout, "{}"}
	t.Run("eventually gone", func(t *testing.T) {
		path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
			target.path: {{http.StatusNotFound, sweepNotFound}, timeout, timeout, timeout, {http.StatusNotFound, sweepNotFound}},
		})
		recordSwept(t, target.kind)(path)
		if err := runSweepers(sweptRegion); err != nil {
			t.Fatal(err)
		}
		checkSweepReads(t, target, requests(), http.StatusNotFound, http.StatusGatewayTimeout, http.StatusGatewayTimeout, http.StatusGatewayTimeout, http.StatusNotFound)
	})
	t.Run("keeps timing out", func(t *testing.T) {
		path, requests := finalSweepFixture(t, map[string][]finalSweepReply{target.path: {{http.StatusNotFound, sweepNotFound}, timeout}})
		t.Setenv("K0RDENT_OPERATION_TIMEOUT", "100ms")
		recordSwept(t, target.kind)(path)
		err := runSweepers(sweptRegion)
		checkSweepError(t, err, "cluster "+strconv.Quote(sweptID), "couldn't be proven gone", "504")
		var attempts int
		for _, read := range requests() {
			if read.path == target.path && read.status == http.StatusGatewayTimeout {
				attempts++
			}
		}
		if attempts < 2 {
			t.Errorf("read %s %d times, want retries", target.path, attempts)
		}
	})
}

func TestHardwareSweepFinalReadNeedsProof(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	target := sweepTarget(t, "cluster")
	for _, tc := range []struct {
		name    string
		replies []finalSweepReply
		problem string
	}{
		{"replacement", []finalSweepReply{{http.StatusOK, fmt.Sprintf(`{"uid":%q}`, foreignUID)}}, ""},
		{"unreadable then gone", []finalSweepReply{{http.StatusOK, "{"}, {http.StatusNotFound, sweepNotFound}}, ""},
		{"invalid UID", []finalSweepReply{{http.StatusOK, `{"uid":0}`}}, "200 without a valid UID"},
		{"expired token then gone", []finalSweepReply{{http.StatusUnauthorized, "{}"}, {http.StatusNotFound, sweepNotFound}}, ""},
		{"unexpected status", []finalSweepReply{{http.StatusInternalServerError, "{}"}}, "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
				target.path: append([]finalSweepReply{{http.StatusNotFound, sweepNotFound}}, tc.replies...),
			})
			recordSwept(t, target.kind)(path)
			err := runSweepers(sweptRegion)
			if tc.problem != "" {
				checkSweepError(t, err, "cluster "+strconv.Quote(sweptID), "couldn't be proven gone", tc.problem)
			} else if err != nil {
				t.Error(err)
			}
			statuses := []int{http.StatusNotFound}
			for _, reply := range tc.replies {
				statuses = append(statuses, reply.status)
			}
			checkSweepReads(t, target, requests(), statuses...)
		})
	}
	t.Run("no exact read", func(t *testing.T) {
		path, _ := finalSweepFixture(t, nil)
		recordSwept(t, "webhook subscription")(path)
		checkSweepError(t, runSweepers(sweptRegion), "webhook subscription", sweptHook, "couldn't be proven gone", "no exact GET")
	})
}

func TestHardwareSweepBeforeMatchesScopeAndUID(t *testing.T) {
	t.Parallel()
	o := realapi.SweepObject{Kind: "subnet", ID: sweptID, UID: sweptUID, Region: sweptRegion, Project: sweptProject, Parent: sweptParent}
	for _, tc := range []struct {
		name      string
		edit      func(*realapi.SweepObject)
		protected bool
	}{
		{"same object", func(_ *realapi.SweepObject) {}, true},
		{"no before UID", func(before *realapi.SweepObject) { before.UID = "" }, true},
		{"another UID", func(before *realapi.SweepObject) { before.UID = foreignUID }, false},
		{"another kind", func(before *realapi.SweepObject) { before.Kind = "VPC peering" }, false},
		{"another ID", func(before *realapi.SweepObject) { before.ID = "acc-other" }, false},
		{"another region", func(before *realapi.SweepObject) { before.Region = "other" }, false},
		{"another project", func(before *realapi.SweepObject) { before.Project = "other" }, false},
		{"another parent", func(before *realapi.SweepObject) { before.Parent = "other" }, false},
		{"unknown UID in another scope", func(before *realapi.SweepObject) { before.UID, before.Parent = "", "other" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := o
			tc.edit(&before)
			r := &sweepRun{
				names:  map[string]bool{o.Kind + "\t" + o.ID: true},
				before: map[realapi.SweepObject]bool{before: true},
				listed: map[string]string{o.ID: strings.ToUpper(o.UID)},
			}
			listed := o
			listed.UID = ""
			err := r.recorded(listed)
			if tc.protected {
				checkSweepError(t, err, "was there before this run")
			} else if err != nil {
				t.Fatalf("before object %+v blocked %+v: %v", before, o, err)
			}
		})
	}
}

func TestHardwareSweepSnapshotRecordsListedScopeAndUID(t *testing.T) {
	const endpoint = "https://api.example.test"
	t.Setenv(realapi.HardwareSweepSnapshot, "1")
	startSweepList(t, endpoint)
	r := &sweepRun{snapshot: os.Getenv(realapi.HardwareSweepSnapshot) == "1", meta: &provider.Meta{Endpoint: endpoint}}
	o := realapi.SweepObject{Kind: "subnet", ID: sweptID, Region: sweptRegion, Project: sweptProject, Parent: sweptParent}
	if err := r.sweepEach([]sweepRow{{ID: o.ID, UID: sweptUID}}, func(id string) error {
		o.ID = id
		return r.sweepOne(t.Context(), o)
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.loadNames(); err != nil {
		t.Fatal(err)
	}
	o.UID = sweptUID
	if len(r.before) != 1 || !r.before[o] || len(r.damaged) != 0 {
		t.Fatalf("snapshot recorded %v and damage %v, want %+v", r.before, r.damaged, o)
	}
}

func TestHardwareSweepProjectBeforeMatchesOrganizationAndUID(t *testing.T) {
	t.Parallel()
	o := realapi.SweepObject{Kind: "project", ID: sweptID, Parent: sweptOrg, UID: sweptUID}
	r := &sweepRun{
		names:       map[string]bool{},
		before:      map[realapi.SweepObject]bool{o: true},
		orgOf:       map[string]string{o.ID: sweptOrg},
		projectUIDs: map[string]string{o.ID: sweptUID},
	}
	if err := r.sweepProject(t.Context(), o.ID); err != nil {
		t.Fatalf("project recorded before the run was reported: %v", err)
	}
	r.projectUIDs[o.ID] = foreignUID
	checkSweepError(t, r.sweepProject(t.Context(), o.ID), "unexpected project")
	r.projectUIDs[o.ID], r.orgOf[o.ID] = sweptUID, "other-org"
	checkSweepError(t, r.sweepProject(t.Context(), o.ID), "unexpected project")
}

func TestHardwareSweepSnapshotsForeignProjects(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "1")
	const existing = `{"projects":[{"id":"acc-foreign","uid":"` + foreignUID + `","organizationId":"org-foreign"},{"id":"acc-without-org"}]}`
	const withNew = `{"projects":[{"id":"acc-foreign","uid":"` + foreignUID + `","organizationId":"org-foreign"},{"id":"acc-new","organizationId":"org-foreign"}]}`
	projectList := sweepTarget(t, "project").list
	path, _ := finalSweepFixture(t, map[string][]finalSweepReply{
		projectList: {{http.StatusOK, existing}, {http.StatusOK, existing}, {http.StatusOK, withNew}},
	})
	if err := runSweepers(sweptRegion); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	list, err := realapi.ReadHardwareSweep(path, sweepFixtureRun, os.Getenv(provider.EnvVar("ENDPOINT")))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []realapi.SweepObject{
		{Kind: "project", ID: "acc-foreign", Parent: "org-foreign", UID: foreignUID},
		{Kind: "project", ID: "acc-without-org"},
	} {
		if !list.Before[o] {
			t.Errorf("snapshot did not record %+v", o)
		}
	}
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	if err := runSweepers(sweptRegion); err != nil {
		t.Fatalf("sweep with foreign projects: %v", err)
	}
	if err := realapi.RecordHardwareName(sweepFixtureBinding(path), "project", "acc-foreign"); err != nil {
		t.Fatal(err)
	}
	checkSweepError(t, runSweepers(sweptRegion), `"acc-foreign" was there before this run`, `unexpected project "acc-new"`)
}

func TestSweepRefusesAListWithoutItsKey(t *testing.T) {
	t.Parallel()
	page := func(body string) pageFetch {
		return func(int32, *string, int32) (int, []byte, error) { return http.StatusOK, []byte(body), nil }
	}
	run := &sweepRun{}
	if rows, err := run.rows("clusters", byToken, page(`{"clusters":[]}`)); err != nil || len(rows) != 0 {
		t.Errorf("an empty list gave %v, %v", rows, err)
	}
	if _, err := run.rows("clusters", byToken, page(`{"totalCount":0}`)); err == nil {
		t.Error("a list without its key read as empty")
	}
}

// TestHardwareSweepNeedsTheAPIsOwnNotFound checks that a gateway 404 doesn't
// establish deletion. A gateway without a route to the API can return 404 for
// every request.
func TestHardwareSweepNeedsTheAPIsOwnNotFound(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	ours := finalSweepReply{http.StatusOK, fmt.Sprintf(`{"uid":%q,"state":"active"}`, sweptUID)}
	gone := finalSweepReply{http.StatusNotFound, sweepNotFound}
	for _, body := range []string{"{}", "404 page not found", `{"message":"no Route matched with those values"}`} {
		gateway := finalSweepReply{http.StatusNotFound, body}
		for _, target := range sweepWireTargets {
			for _, tc := range []struct {
				name    string
				replies []finalSweepReply
				deleted bool
				fails   bool
			}{
				{"still there behind it", []finalSweepReply{gateway, gateway, ours}, true, false},
				{"gone behind it", []finalSweepReply{gateway, gone, gateway, gone}, false, false},
				{"only in the last pass", []finalSweepReply{gone, gateway}, false, true},
				{"all the time", []finalSweepReply{gateway}, false, true},
			} {
				t.Run(tc.name+" "+target.kind+" "+body, func(t *testing.T) {
					path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
						target.path:   tc.replies,
						"/v1/regions": {{http.StatusOK, `{"regions":[{"id":"global","type":"global","hostsProjects":true}]}`}},
					}, target.path)
					if tc.fails {
						t.Setenv("K0RDENT_OPERATION_TIMEOUT", "50ms")
					}
					recordSwept(t, target.kind)(path)
					err := runSweepers(sweptRegion)
					if tc.fails {
						checkSweepError(t, err, target.kind+" "+strconv.Quote(sweptID), "couldn't be proven gone", "not from the API itself")
					} else if err != nil {
						t.Error(err)
					}
					var want []string
					if tc.deleted {
						want = []string{target.path}
					}
					checkRecordedDeletes(t, requests(), sweptUID, want...)
				})
			}
		}
	}
}

// A gateway's 404 to a delete doesn't say that the delete arrived.
func TestSweepReadsAgainAfterAGatewayAnswersADelete(t *testing.T) {
	t.Parallel()
	deletes := 0
	client, err := k0rdent.New("https://sweep.example.test", k0rdent.WithTransport(capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, fmt.Sprintf(`{"uid":%q}`, sweptUID)
		switch {
		case req.Method == http.MethodDelete:
			deletes++
			status, body = http.StatusNotFound, "no route"
		case deletes == 2:
			status, body = http.StatusNotFound, sweepNotFound
		}
		return &http.Response{StatusCode: status, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	o := realapi.SweepObject{Kind: "network", Region: sweptRegion, Project: sweptProject, ID: sweptID, UID: sweptUID}
	run := &sweepRun{meta: &provider.Meta{Client: client}, made: map[realapi.SweepObject]bool{o: true},
		names: map[string]bool{"network\t" + sweptID: true}}
	run.meta.Wait.Timeout, run.meta.Wait.Interval = 5*time.Second, time.Millisecond
	if err := run.sweepOne(t.Context(), o); err != nil || deletes != 2 {
		t.Errorf("the sweep sent %d deletes, want 2: %v", deletes, err)
	}
}

func TestSweepChecksProjectBeforeEveryDelete(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		regions string
		deletes int
	}{
		{`{"regions":[{"id":"test","type":"regional"}]}`, 1},
		{`{"regions":[]}`, 0},
		{`{"regions":[{"id":"global","type":"global"}]}`, 0},
		{`{"regions":[{"id":"global","type":"global","hostsProjects":true}]}`, 1},
		{`{"regions":[{"id":"test","type":"regional","hostsProjects":false}]}`, 0},
		{`{"regions":[{"id":"test","type":"regional"},{"id":"other"}]}`, 0},
		{`{"regions":[{"type":"regional"}]}`, 0},
	} {
		deletes := 0
		o := sweptKinds[7]
		o.UID = sweptUID
		client, err := k0rdent.New("https://sweep.example.test", k0rdent.WithTransport(capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
			code, body := http.StatusOK, emptySweepLists
			switch {
			case req.Method == http.MethodDelete:
				deletes++
				code = http.StatusServiceUnavailable
				if deletes > 1 {
					code = http.StatusForbidden
				}
			case req.URL.Path == "/v1/regions":
				body = tc.regions
			case req.URL.Path == sweepTarget(t, "project").path:
				body = fmt.Sprintf(`{"uid":%q}`, sweptUID)
			case deletes > 0 && strings.HasSuffix(req.URL.Path, "/networks"):
				body = `{"networks":[{"id":"keep-me"}]}`
			}
			return &http.Response{StatusCode: code, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		run := &sweepRun{meta: &provider.Meta{Client: client}, made: map[realapi.SweepObject]bool{o: true}, names: map[string]bool{}}
		run.meta.Wait.Timeout, run.meta.Wait.Interval = time.Second, time.Millisecond
		err = run.sweepMade(t.Context())
		if err == nil || !strings.Contains(err.Error(), "refusing to delete project") || deletes != tc.deletes ||
			tc.deletes == 1 && !strings.Contains(err.Error(), "keep-me") {
			t.Errorf("with %s the sweep sent %d deletes, want %d and an inventory refusal, got %v", tc.regions, deletes, tc.deletes, err)
		}
	}
}

func TestSweepMadeRefusesBefore(t *testing.T) {
	t.Parallel()
	o := sweptKinds[5]
	o.UID = sweptUID
	requests := 0
	client, err := k0rdent.New("https://sweep.example.test", k0rdent.WithTransport(capacityRoundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"uid":%q}`, sweptUID)))}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	objects := map[realapi.SweepObject]bool{o: true}
	run := &sweepRun{meta: &provider.Meta{Client: client}, made: objects, before: objects, names: map[string]bool{}}
	run.meta.Wait.Timeout = time.Second
	checkSweepError(t, run.sweepMade(t.Context()), o.ID, "was there before")
	if requests != 0 {
		t.Errorf("sent %d requests for a preexisting network", requests)
	}
}

func TestRecordedSweepRegions(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	const endpoint = "https://sweep.example.test"
	path := startSweepList(t, endpoint)
	network, cluster, project := sweptKinds[5], sweptKinds[2], sweptKinds[7]
	network.Region = "other"
	recordFinalSweepObjects(t, path, network, cluster, project)
	for _, regions := range []string{"test", "test,other"} {
		run := &sweepRun{meta: &provider.Meta{Endpoint: endpoint}, region: regions}
		if err := run.loadNames(); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, o := range run.sortedMade() {
			got = append(got, o.Kind)
		}
		want := []string{"cluster", "project"}
		if regions == "test,other" {
			want = []string{"cluster", "network", "project"}
		}
		if !slices.Equal(got, want) {
			t.Errorf("-sweep=%s selected %v, want %v", regions, got, want)
		}
	}
}

func TestRecordedSweepRefusesSweepRunBeforeConfiguration(t *testing.T) {
	t.Setenv(realapi.HardwareSweepNames, filepath.Join(t.TempDir(), "list"))
	t.Setenv(provider.EnvVar("ENDPOINT"), "")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-sweep=test", "-sweep-run=network")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "-sweep-run") {
		t.Errorf("with a recorded list and -sweep-run got %v and %s", err, out)
	}
}
