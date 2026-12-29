package realapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

const sweepTestUID = "00000000-0000-4000-8000-0000000000ab"

const (
	sweepTestEndpoint = "https://api.example.test"
	sweepTestRun      = "Release-1"
	sweepTestScope    = "/v1/regions/east/projects/example"
	sweepCreateBody   = `{"id":"ours","uid":"` + sweepTestUID + `"}`
)

func sweepTestList(path, endpoint string) SweepList {
	return SweepList{Path: path, Run: sweepTestRun, Endpoint: endpoint}
}

func newSweepTestList(t *testing.T, endpoint string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "names")
	if err := StartHardwareSweep(path, sweepTestRun, endpoint); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkSweepCreates(t *testing.T, path, endpoint string, want ...SweepObject) {
	t.Helper()
	list, err := ReadHardwareSweep(path, sweepTestRun, endpoint)
	expected := make(map[SweepObject]bool)
	for _, o := range want {
		expected[o] = true
	}
	if err != nil || len(list.Damaged) != 0 || !maps.Equal(list.Made, expected) {
		t.Fatalf("read %#v, want creates %v: %v", list, want, err)
	}
}

func createTestResponse(method, path string, status int, body io.Reader) *http.Response {
	return &http.Response{Request: httptest.NewRequest(method, sweepTestEndpoint+path, nil),
		StatusCode: status, Body: io.NopCloser(body), Header: make(http.Header)}
}

func TestSweepWritersRejectWrongBinding(t *testing.T) {
	t.Parallel()
	o := SweepObject{Kind: "cluster", ID: "ours", UID: sweepTestUID, Region: "east", Project: "example"}
	writers := map[string]func(SweepList) error{
		"name":   func(list SweepList) error { return RecordHardwareName(list, o.Kind, o.ID) },
		"before": func(list SweepList) error { return RecordSweepBefore(list, o) },
		"UID":    func(list SweepList) error { return RecordSweepUID(list, o) },
		"create": func(list SweepList) error {
			resp := createTestResponse(http.MethodPost, sweepTestScope+"/compute/clusters", http.StatusCreated, strings.NewReader(sweepCreateBody))
			return RecordCreate(list, resp)
		},
	}
	const header = "run\t" + sweepTestRun + "\t" + sweepTestEndpoint
	for kind, write := range writers {
		for _, tc := range []struct{ name, run, endpoint, raw, problem string }{
			{"other run", "Other", sweepTestEndpoint, header + "\n", HardwareSweepRun},
			{"no run", "", sweepTestEndpoint, header + "\n", HardwareSweepRun},
			{"other endpoint", sweepTestRun, "https://other.example.test", header + "\n", "endpoint does not match"},
			{"torn header", sweepTestRun, sweepTestEndpoint, header, "missing or incomplete hardware sweep run line"},
			{"invalid header", sweepTestRun, sweepTestEndpoint, "broken\n", "invalid hardware sweep run line"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "names")
				if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := write(SweepList{path, tc.run, tc.endpoint}); err == nil || !strings.Contains(err.Error(), tc.problem) {
					t.Errorf("writer returned %v, want %q", err, tc.problem)
				}
				if raw, err := os.ReadFile(path); err != nil || string(raw) != tc.raw {
					t.Errorf("list changed to %q: %v", raw, err)
				}
			})
		}
	}
}

func TestRecordCreateCollections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ path, kind, region, project, parent string }{
		{sweepTestScope + "/compute/clusters", "cluster", "east", "example", ""},
		{sweepTestScope + "/compute/instance-groups", "instance group", "east", "example", ""},
		{sweepTestScope + "/storage/file-stores", "file store", "east", "example", ""},
		{"/v1/regions/%65ast/projects/example/networ%6bing/networks", "network", "east", "example", ""},
		{sweepTestScope + "/networking/networks/n%2Fchild/subnets", "subnet", "east", "example", "n/child"},
		{sweepTestScope + "/networking/security-groups", "security group", "east", "example", ""},
		{sweepTestScope + "/networking/vpcs/v/peerings", "VPC peering", "east", "example", "v"},
		{"/v1/regions/global/organizations/my-org/projects", "project", "", "", "my-org"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			names := newSweepTestList(t, sweepTestEndpoint)
			resp := createTestResponse(http.MethodPost, tc.path, http.StatusCreated, strings.NewReader(sweepCreateBody))
			if err := RecordCreate(sweepTestList(names, "HTTPS://API.EXAMPLE.TEST/"), resp); err != nil {
				t.Fatal(err)
			}
			checkSweepCreates(t, names, sweepTestEndpoint, SweepObject{
				Kind: tc.kind, ID: "ours", UID: sweepTestUID, Region: tc.region, Project: tc.project, Parent: tc.parent,
			})
		})
	}
}

func TestRecordCreateIgnoresOtherAnswers(t *testing.T) {
	t.Parallel()
	const collection = sweepTestScope + "/compute/clusters"
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPost, collection, http.StatusConflict},
		{http.MethodPost, collection, http.StatusBadGateway},
		{http.MethodGet, collection, http.StatusOK},
		{http.MethodPost, collection + "/ours/cancel", http.StatusOK},
		{http.MethodPost, collection + "/", http.StatusOK},
		{http.MethodPost, sweepTestScope + "/compute%2Fclusters", http.StatusOK},
	} {
		names := newSweepTestList(t, sweepTestEndpoint)
		resp := createTestResponse(tc.method, tc.path, tc.status, strings.NewReader(sweepCreateBody))
		original := resp.Body
		if err := RecordCreate(sweepTestList(names, sweepTestEndpoint), resp); err != nil || original != resp.Body {
			t.Errorf("%s %s with status %d touched the response: %v", tc.method, tc.path, tc.status, err)
		}
		checkSweepCreates(t, names, sweepTestEndpoint)
	}
}

func TestRecordCreatePreservesGzip(t *testing.T) {
	t.Parallel()
	names := newSweepTestList(t, sweepTestEndpoint)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte(sweepCreateBody)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	resp := createTestResponse(http.MethodPost, sweepTestScope+"/compute/clusters", http.StatusAccepted, bytes.NewReader(compressed.Bytes()))
	resp.Header.Set("Content-Encoding", "gzip")
	headers := resp.Header.Clone()
	if err := RecordCreate(sweepTestList(names, sweepTestEndpoint), resp); err != nil {
		t.Fatal(err)
	}
	if raw, err := io.ReadAll(resp.Body); err != nil || !bytes.Equal(raw, compressed.Bytes()) || !maps.EqualFunc(resp.Header, headers, slices.Equal) {
		t.Fatalf("gzip response changed: %v", err)
	}
	checkSweepCreates(t, names, sweepTestEndpoint, SweepObject{Kind: "cluster", ID: "ours", UID: sweepTestUID, Region: "east", Project: "example"})
}

func TestRecordCreateRejectsUnprovenUIDs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, endpoint, body, want string }{
		{"missing UID", sweepTestEndpoint, `{"id":"ours"}`, "invalid hardware sweep UID"},
		{"missing ID", sweepTestEndpoint, `{"uid":"` + sweepTestUID + `"}`, "missing hardware sweep ID"},
		{"wrong endpoint", "https://fake.example.test", sweepCreateBody, "hardware sweep endpoint does not match"},
		{"missing run line", sweepTestEndpoint, sweepCreateBody, "missing or incomplete hardware sweep run line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := newSweepTestList(t, sweepTestEndpoint)
			if tc.name == "missing run line" {
				if err := os.Truncate(names, 0); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(names)
			if err != nil {
				t.Fatal(err)
			}
			resp := createTestResponse(http.MethodPost, sweepTestScope+"/compute/clusters", http.StatusOK, strings.NewReader(tc.body))
			err = RecordCreate(sweepTestList(names, tc.endpoint), resp)
			uid := sweepTestUID
			if tc.name == "missing UID" {
				uid = "no UID"
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), uid) || !strings.Contains(err.Error(), "cluster") ||
				!strings.Contains(err.Error(), "east") || !strings.Contains(err.Error(), "example") {
				t.Errorf("expected a scoped error containing %q, got %v", tc.want, err)
			}
			if raw, err := io.ReadAll(resp.Body); err != nil || string(raw) != tc.body {
				t.Errorf("read %q: %v", raw, err)
			}
			if raw, err := os.ReadFile(names); err != nil || !bytes.Equal(raw, before) {
				t.Errorf("list changed to %q: %v", raw, err)
			}
		})
	}
}

func TestRecordCreateReplaysReadError(t *testing.T) {
	t.Parallel()
	names := newSweepTestList(t, sweepTestEndpoint)
	broken := errors.New("broken upstream body")
	resp := createTestResponse(http.MethodPost, sweepTestScope+"/compute/clusters", http.StatusOK,
		io.MultiReader(strings.NewReader(sweepCreateBody), iotest.ErrReader(broken)))
	if err := RecordCreate(sweepTestList(names, sweepTestEndpoint), resp); !errors.Is(err, broken) {
		t.Errorf("recording returned %v, want %v", err, broken)
	}
	if raw, err := io.ReadAll(resp.Body); string(raw) != sweepCreateBody || err != broken {
		t.Errorf("read %q: %v", raw, err)
	}
	checkSweepCreates(t, names, sweepTestEndpoint)
}

func TestSweepProxyRefusesBrowserRequestsAndWrongHosts(t *testing.T) {
	t.Parallel()
	const address = "127.0.0.1:1234"
	handler := sweepProxyHandler(address, &url.URL{Scheme: "invalid"}, SweepList{}, func(error) {})
	for _, tc := range []struct{ host, header string }{
		{"localhost:1234", ""},
		{address, "Origin"},
		{address, "Sec-Fetch-Dest"},
		{address, "Sec-Fetch-User"},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+sweepTestScope+"/compute/clusters", nil)
		if tc.header != "" {
			req.Header.Set(tc.header, "")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("request for host %q with header %q got %d", tc.host, tc.header, w.Code)
		}
	}
}

// Terraform is killed while the platform still works on its create.
func TestSweepProxyRecordsACreateTerraformDidNotWaitFor(t *testing.T) {
	t.Parallel()
	arrived, answer, gaveUp := make(chan struct{}), make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only a request that was read to its end shows that its sender has gone.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		close(arrived)
		select {
		case <-answer:
		case <-r.Context().Done():
			close(gaveUp)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, sweepCreateBody)
	}))
	defer upstream.Close()
	names := newSweepTestList(t, upstream.URL)
	cmd := exec.Command("unused")
	cmd.Env = []string{HardwareSweepNames + "=" + names, HardwareSweepRun + "=" + sweepTestRun, envVar("ENDPOINT") + "=" + upstream.URL}
	stop, err := startSweepProxy(cmd, tfAction{operation: tfApply}, upstream.URL, func(err error) { t.Error(err) }, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	ctx, kill := context.WithCancel(t.Context())
	sent := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			sweepEnvValue(cmd.Env, envVar("ENDPOINT"))+sweepTestScope+"/compute/clusters", strings.NewReader("{}"))
		if err == nil {
			var resp *http.Response
			if resp, err = sweepTestClient().Do(req); err == nil {
				err = resp.Body.Close()
			}
		}
		sent <- err
	}()
	<-arrived
	kill()
	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Fatalf("the killed create returned %v", err)
	}
	select {
	case <-gaveUp:
		t.Error("the recorder gave the create up together with Terraform")
	case <-time.After(2 * time.Second):
	}
	close(answer)
	stop()
	checkSweepCreates(t, names, upstream.URL, SweepObject{Kind: "cluster", ID: "ours", UID: sweepTestUID, Region: "east", Project: "example"})
}

func TestSweepProxyAbortsOnUpstreamError(t *testing.T) {
	t.Parallel()
	recorder := httptest.NewUnstartedServer(nil)
	recorder.Config.Handler = sweepProxyHandler(recorder.Listener.Addr().String(), &url.URL{Scheme: "invalid"}, SweepList{}, func(error) {})
	recorder.Start()
	defer recorder.Close()
	resp, err := recorder.Client().Post(recorder.URL+sweepTestScope+"/compute/clusters", "application/json", nil)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("the proxy answered %s, want a dropped connection", resp.Status)
	}
	if !errors.Is(err, io.EOF) {
		t.Errorf("the request failed with %v, want a dropped connection", err)
	}
}

func TestHardwareSweepRoundTrip(t *testing.T) {
	t.Parallel()
	const run = "Release-1"
	const endpoint = "https://api.example.test:8443/Case"
	path := filepath.Join(t.TempDir(), "names")
	if err := StartHardwareSweep(path, run, "HTTPS://API.Example.Test:8443/Case/"); err != nil {
		t.Fatal(err)
	}
	name := "cluster\tours"
	before := SweepObject{Kind: "project", ID: "existing", Parent: "org"}
	made := SweepObject{Kind: "cluster", ID: "ours", UID: strings.ToUpper(sweepTestUID), Region: "east", Project: "example"}
	if err := RecordHardwareName(SweepList{path, run, endpoint}, "cluster", "ours"); err != nil {
		t.Fatal(err)
	}
	if err := RecordSweepBefore(SweepList{path, run, endpoint}, before); err != nil {
		t.Fatal(err)
	}
	if err := RecordSweepUID(SweepList{path, run, endpoint}, made); err != nil {
		t.Fatal(err)
	}
	wantLine := "uid\t" + name + "\t" + sweepTestUID + "\teast\texample\t-\n"
	wantRaw := "run\t" + run + "\t" + endpoint + "\n" + name + "\nbefore\tproject\texisting\t-\t-\t-\torg\n" + wantLine
	if raw, err := os.ReadFile(path); err != nil || string(raw) != wantRaw {
		t.Fatalf("list is %q, want %q: %v", raw, wantRaw, err)
	}
	made.UID = sweepTestUID
	for _, endpoint := range []string{endpoint, "HTTPS://API.EXAMPLE.TEST:8443/Case/"} {
		list, err := ReadHardwareSweep(path, run, endpoint)
		if err != nil || len(list.Damaged) != 0 ||
			!maps.Equal(list.Names, map[string]bool{name: true}) ||
			!maps.Equal(list.Before, map[SweepObject]bool{before: true}) ||
			!maps.Equal(list.Made, map[SweepObject]bool{made: true}) {
			t.Errorf("read %#v: %v", list, err)
		}
	}
	upper := strings.Replace(strings.TrimSuffix(wantLine, "\n"), sweepTestUID, strings.ToUpper(sweepTestUID), 1)
	if got, err := ParseSweepObject(upper); got != made || err != nil {
		t.Errorf("parsed %#v, want %#v: %v", got, made, err)
	}
}

func TestStartHardwareSweepCreatesAPrivateListOnce(t *testing.T) {
	t.Parallel()
	const endpoint = "https://api.example.test"
	path := filepath.Join(t.TempDir(), "names")
	if err := StartHardwareSweep(path, "Release-1", endpoint); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected a private list, got %v: %v", info, err)
	}
	if err := StartHardwareSweep(path, "another", endpoint); !os.IsExist(err) {
		t.Fatalf("starting over an existing list returned %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "run\tRelease-1\t"+endpoint+"\n" {
		t.Errorf("the original list is %q: %v", raw, err)
	}
}

func TestStartHardwareSweepRejectsInvalidBinding(t *testing.T) {
	t.Parallel()
	const endpoint = "https://api.example.test"
	for _, tc := range []struct{ run, endpoint string }{
		{"", endpoint}, {"bad_run", endpoint}, {"bad\trun", endpoint}, {strings.Repeat("r", 65), endpoint},
		{"Release-1", "https:///missing-host"}, {"Release-1", "https://:8443"},
	} {
		path := filepath.Join(t.TempDir(), "names")
		if err := StartHardwareSweep(path, tc.run, tc.endpoint); err == nil {
			t.Errorf("started a list for %q at %q", tc.run, tc.endpoint)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("invalid binding left a list: %v", err)
		}
	}
}

func TestReadHardwareSweepRejectsInvalidBinding(t *testing.T) {
	t.Parallel()
	const endpoint = "https://api.example.test:8443"
	const run = "Release-1"
	const header = "run\t" + run + "\t" + endpoint + "\n"
	for _, tc := range []struct{ name, raw, run, endpoint string }{
		{"wrong run", header, "Release-2", endpoint},
		{"empty run", header, "", endpoint},
		{"wrong endpoint", header, run, "https://other.example.test:8443"},
		{"wrong port", header, run, "https://api.example.test:443"},
		{"wrong path", header, run, endpoint + "/other"},
		{"missing run line", "cluster\tours\n", run, endpoint},
		{"empty list", "", run, endpoint},
		{"torn run line", strings.TrimSuffix(header, "\n"), run, endpoint},
		{"sealed run line", strings.TrimSuffix(header, "\n") + "\t!torn\n", run, endpoint},
		{"invalid run", "run\tbad_run\t" + endpoint + "\n", "bad_run", endpoint},
		{"invalid endpoint", "run\t" + run + "\t/missing-host\n", run, "/missing-host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "names")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if list, err := ReadHardwareSweep(path, tc.run, tc.endpoint); err == nil {
				t.Errorf("read %#v from a list with an invalid binding", list)
			}
		})
	}
	if _, err := ReadHardwareSweep(filepath.Join(t.TempDir(), "absent"), run, endpoint); !os.IsNotExist(err) {
		t.Errorf("reading a missing list returned %v", err)
	}
}

func TestReadHardwareSweepKeepsDistinctBeforeObjects(t *testing.T) {
	t.Parallel()
	path := newSweepTestList(t, sweepTestEndpoint)
	const raw = "run\t" + sweepTestRun + "\t" + sweepTestEndpoint + "\n" +
		"before\tsubnet\tshared\t" + sweepTestUID + "\teast\texample\tnet\n" +
		"before\tsubnet\tshared\t" + sweepForeignUID + "\teast\texample\tnet\n" +
		"before\tsubnet\tshared\t-\teast\texample\tother-net\n" +
		"before\tsubnet\tshared\tbroken\teast\texample\tnet\n" +
		"before\tsubnet\tshared\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := ReadHardwareSweep(path, sweepTestRun, sweepTestEndpoint)
	want := map[SweepObject]bool{
		{Kind: "subnet", ID: "shared", UID: sweepTestUID, Region: "east", Project: "example", Parent: "net"}:    true,
		{Kind: "subnet", ID: "shared", UID: sweepForeignUID, Region: "east", Project: "example", Parent: "net"}: true,
		{Kind: "subnet", ID: "shared", Region: "east", Project: "example", Parent: "other-net"}:                 true,
	}
	if err != nil || !maps.Equal(list.Before, want) || len(list.Damaged) != 2 {
		t.Fatalf("read %#v, want %v and two damaged lines: %v", list, want, err)
	}
}

func TestReadHardwareSweepKeepsGoodRecordsBesideDamage(t *testing.T) {
	t.Parallel()
	const run = "Release-1"
	const endpoint = "https://api.example.test"
	path := filepath.Join(t.TempDir(), "names")
	raw := "run\t" + run + "\t" + endpoint + "\n" +
		"cluster\t\ncluster\textra\tfield\n\tmissing-kind\n" +
		"before\tcluster\t\nbefore\tcluster\nbefore\t\tmissing-kind\n" +
		"uid\tcluster\tbad-uid\t-\teast\texample\t-\n" +
		"uid\tcluster\tno-uid\t\teast\texample\t-\n" +
		"run\tOther\t" + endpoint + "\ncluster\tfragment"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(want map[string]bool) {
		t.Helper()
		list, err := ReadHardwareSweep(path, run, endpoint)
		if err != nil || !maps.Equal(list.Names, want) || len(list.Before) != 0 || len(list.Made) != 0 {
			t.Fatalf("read %#v: %v", list, err)
		}
		if len(list.Damaged) != 10 {
			t.Fatalf("expected ten damaged lines, got %v", list.Damaged)
		}
		for i, description := range list.Damaged {
			if want := fmt.Sprintf("line %d:", i+2); !strings.Contains(description, want) {
				t.Errorf("expected %q in %q", want, description)
			}
		}
	}
	check(nil)
	if err := RecordHardwareName(SweepList{path, run, endpoint}, "cluster", "later"); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"cluster\tlater": true})
}

func TestSweepUIDRecordsRejectInvalidUIDs(t *testing.T) {
	t.Parallel()
	path := newSweepTestList(t, sweepTestEndpoint)
	const header = "run\t" + sweepTestRun + "\t" + sweepTestEndpoint + "\n"
	for _, uid := range []string{"", "-", "cluster-uid", "00000000-0000-0000-0000-000000000000",
		"00000000-0000-4000-8000-0000000000az", strings.ReplaceAll(sweepTestUID, "-", ""), "{" + sweepTestUID + "}"} {
		if err := RecordSweepUID(sweepTestList(path, sweepTestEndpoint), SweepObject{Kind: "cluster", ID: "ours", UID: uid, Region: "east", Project: "example"}); err == nil {
			t.Errorf("recorded invalid UID %q", uid)
		}
		if _, err := ParseSweepObject("uid\tcluster\tours\t" + uid + "\teast\texample\t-"); err == nil {
			t.Errorf("parsed invalid UID %q", uid)
		}
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != header {
		t.Errorf("invalid UID records left %q: %v", raw, err)
	}
}

func TestParseSweepObjectRejectsInvalidScope(t *testing.T) {
	t.Parallel()
	for _, fields := range []string{
		"other\tours\t%s\teast\texample\t-",
		"cluster\t\t%s\teast\texample\t-",
		"cluster\tours\t%s\t-\texample\t-",
		"cluster\tours\t%s\teast\t\t-",
		"subnet\tours\t%s\teast\texample\t-",
		"VPC peering\tours\t%s\teast\texample\t-",
		"project\tours\t%s\t-\t-\t-",
		"cluster\tours\t%s\teast\texample",
	} {
		line := fmt.Sprintf("uid\t"+fields, sweepTestUID)
		if _, err := ParseSweepObject(line); err == nil {
			t.Errorf("parsed invalid record %q", line)
		}
	}
}

const sweepTerraformHelper = "TEST_SWEEP_TERRAFORM"
const sweepForeignUID = "00000000-0000-4000-8000-000000000099"
const sweepHelperState = `{"format_version":"1.0","values":{"root_module":{"resources":[
{"address":"k0rdent_kubernetes_cluster.this","mode":"managed","type":"k0rdent_kubernetes_cluster","values":{"id":"ours","uid":"` + sweepForeignUID + `","region":"east","project":"example"}}]}}}`
const sweepHelperDone = "the fake Terraform made its creates"

type sweepApplyCreate struct {
	collection string
	object     SweepObject
}

var sweepApplyCreates = []sweepApplyCreate{
	{sweepTestScope + "/compute/clusters", SweepObject{Kind: "cluster", ID: "ours", UID: sweepTestUID, Region: "east", Project: "example"}},
	{sweepTestScope + "/networking/security-groups", SweepObject{Kind: "security group", ID: "ours", UID: "00000000-0000-4000-8000-000000000002", Region: "east", Project: "example"}},
	{sweepTestScope + "/networking/networks/ours/subnets", SweepObject{Kind: "subnet", ID: "ours-nodes", UID: "00000000-0000-4000-8000-000000000003", Region: "east", Project: "example", Parent: "ours"}},
	{"/v1/regions/global/organizations/org/projects", SweepObject{Kind: "project", ID: "ours-scope", UID: "00000000-0000-4000-8000-000000000004", Parent: "org"}},
}

func sweepApplyUpstream(t *testing.T, onCreate func()) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		for _, create := range sweepApplyCreates {
			if req.Method == http.MethodPost && req.URL.Path == create.collection {
				onCreate()
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"id":%q,"uid":%q}`, create.object.ID, create.object.UID)
				return
			}
		}
		http.NotFound(w, req)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestAnApplyTellsTheSweepWhatItMade(t *testing.T) {
	t.Parallel()
	upstream := sweepApplyUpstream(t, func() {})
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{sweepTestEndpoint, ""} {
		t.Run("sweep="+endpoint, func(t *testing.T) {
			dir := t.TempDir()
			names := newSweepTestList(t, sweepTestEndpoint)
			r := tfRun{o: newOutput(io.Discard, io.Discard), bin: testTerraformCLI(t, bin), dir: dir, sweepEndpoint: endpoint,
				env: []string{sweepTerraformHelper + "=1", HardwareSweepNames + "=" + names, HardwareSweepRun + "=" + sweepTestRun, envVar("ENDPOINT") + "=" + upstream}}
			if err := r.step(t.Context(), "half", dir, tfAction{operation: tfApply}); err == nil {
				t.Fatal("the failed apply passed")
			}
			checkSweepHelperRan(t, dir, "half.log")
			var want []SweepObject
			if endpoint != "" {
				for _, create := range sweepApplyCreates {
					want = append(want, create.object)
				}
			}
			checkSweepCreates(t, names, sweepTestEndpoint, want...)
		})
	}
}

func TestStorageApplyTellsTheSweepWhatItMade(t *testing.T) {
	upstream := sweepApplyUpstream(t, func() {})
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(sweepTerraformHelper, "storage")
	t.Setenv(HardwareSweepRun, sweepTestRun)
	t.Setenv(envVar("ENDPOINT"), upstream)
	for _, recording := range []bool{true, false} {
		t.Run(fmt.Sprint(recording), func(t *testing.T) {
			dir := t.TempDir()
			names := newSweepTestList(t, upstream)
			var want []SweepObject
			if recording {
				t.Setenv(HardwareSweepNames, names)
				want = append(want, sweepApplyCreates[0].object)
			} else {
				t.Setenv(HardwareSweepNames, "")
			}
			s := storage{o: newOutput(io.Discard, io.Discard), bin: testTerraformCLI(t, bin), dir: dir, run: dir}
			if _, err := s.applyAndRecord(); err == nil {
				t.Fatal("the failed storage apply passed")
			}
			checkSweepHelperRan(t, dir, "apply.txt")
			checkSweepCreates(t, names, upstream, want...)
		})
	}
}

func TestLostSweepReceiptFailsApply(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Process.Signal does not send os.Interrupt on Windows")
	}
	// The list can't be written any more once Terraform's create arrives.
	var names string
	upstream := sweepApplyUpstream(t, func() {
		if err := os.Rename(names, names+".gone"); err != nil {
			t.Error(err)
		}
	})
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cli := testTerraformCLI(t, bin)
	for _, mode := range []string{"lost-step", "lost-busy-step", "lost-storage"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			names = newSweepTestList(t, upstream)
			t.Setenv(sweepTerraformHelper, mode)
			t.Setenv(HardwareSweepNames, names)
			t.Setenv(HardwareSweepRun, sweepTestRun)
			t.Setenv(envVar("ENDPOINT"), upstream)
			o := newOutput(io.Discard, io.Discard)
			if mode != "lost-storage" {
				// Neither the repeat of busy reads nor the deadline gets to it.
				r := tfRun{o: o, bin: cli, dir: dir, results: filepath.Join(dir, "results"), sweepEndpoint: upstream, ownGroup: true,
					hardware: true, readRetry: retryWindow{limit: time.Minute, pause: time.Millisecond}, until: time.Now().Add(time.Minute)}
				err := r.step(t.Context(), "apply", dir, tfAction{operation: tfApply})
				checkLostSweepApply(t, err, dir, "apply.log", "results", names, sweepApplyCreates[2].object)
				if got := readText(filepath.Join(dir, "steps")); got != "apply 1\n" {
					t.Errorf("steps contain %q, want a failed apply", got)
				}
				if _, statErr := os.Stat(filepath.Join(dir, "apply-try-1.log")); !os.IsNotExist(statErr) {
					t.Errorf("the apply was repeated: %v", statErr)
				}
			} else {
				s := storage{o: o, bin: cli, dir: dir, run: dir}
				_, err := s.applyAndRecord()
				checkLostSweepApply(t, err, dir, "apply.txt", storageResultsFile, names, sweepApplyCreates[0].object)
			}
		})
	}
}

func checkLostSweepApply(t *testing.T, err error, dir, log, results, names string, o SweepObject) {
	t.Helper()
	checkSweepHelperRan(t, dir, log)
	if got := readText(filepath.Join(dir, log)); !strings.Contains(got, "the fake Terraform got an interrupt") {
		t.Errorf("Terraform never received an interrupt: %s", got)
	}
	var pathErr *os.PathError
	if errors.Is(err, errStopped) || !errors.As(err, &pathErr) || pathErr.Path != names {
		t.Fatalf("apply returned %v, want the error opening %s", err, names)
	}
	want := fmt.Sprintf("%s %q in region %q, project %q, parent %q with UID %q", o.Kind, o.ID, o.Region, o.Project, o.Parent, o.UID)
	if got := readText(filepath.Join(dir, results)); !strings.HasPrefix(got, "FAIL") || !strings.Contains(got, err.Error()) || !strings.Contains(err.Error(), want) {
		t.Errorf("apply returned %v and recorded %q, want failure containing %q", err, got, want)
	}
}

func checkSweepHelperRan(t *testing.T, dir, log string) {
	t.Helper()
	if raw := readText(filepath.Join(dir, log)); !strings.Contains(raw, sweepHelperDone) {
		t.Fatalf("the helper did not finish its creates: %s", raw)
	}
	if state := readText(filepath.Join(dir, "terraform.tfstate")); state != sweepHelperState {
		t.Fatalf("the helper state is %q, want state with UID %s", state, sweepForeignUID)
	}
}

func TestSweepTerraformHelper(t *testing.T) {
	mode := os.Getenv(sweepTerraformHelper)
	if mode == "" {
		t.Skip("only run by the fake Terraform CLI")
	}
	switch flag.Arg(0) {
	case "apply":
		creates := sweepApplyCreates
		interrupted := make(chan os.Signal, 2)
		if strings.HasPrefix(mode, "lost-") {
			signal.Notify(interrupted, os.Interrupt)
		}
		switch mode {
		case "storage", "lost-storage":
			creates = creates[:1]
		case "lost-step", "lost-busy-step":
			creates = creates[2:3]
		}
		for _, create := range creates {
			postSweepHelperCreate(t, create)
		}
		if err := os.WriteFile("terraform.tfstate", []byte(sweepHelperState), 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Println(sweepHelperDone)
		if strings.HasPrefix(mode, "lost-") {
			select {
			case <-interrupted:
				fmt.Println("the fake Terraform got an interrupt")
				if mode == "lost-busy-step" {
					fmt.Print(quotaBusy)
					os.Exit(1)
				}
				os.Exit(0)
			case <-time.After(5 * time.Second):
				t.Fatal("the fake Terraform did not receive an interrupt")
			}
		}
		os.Exit(1)
	case "show":
		raw, err := os.ReadFile("terraform.tfstate")
		if err != nil {
			t.Fatal(err)
		}
		fmt.Print(string(raw))
		os.Exit(0)
	default:
		t.Fatalf("unexpected Terraform arguments %v", flag.Args())
	}
}

// sweepTestClient has a connection pool of its own.
func sweepTestClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
}

func postSweepHelperCreate(t *testing.T, create sweepApplyCreate) {
	t.Helper()
	client := sweepTestClient()
	resp, err := client.Post(os.Getenv(envVar("ENDPOINT"))+create.collection, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	want := fmt.Sprintf(`{"id":%q,"uid":%q}`, create.object.ID, create.object.UID)
	if err != nil || resp.StatusCode != http.StatusCreated || string(body) != want {
		t.Fatalf("POST %s returned %d and %q, want %q: %v", create.collection, resp.StatusCode, body, want, err)
	}
}

// Terraform doesn't start if its creates would go to another API than the one the
// list is for.
func TestSweepProxyRefusesAnotherAPI(t *testing.T) {
	t.Parallel()
	const other = "https://other.example.test"
	for _, tc := range []struct{ name, upstream, endpoint, header, run string }{
		{"upstream", other, sweepTestEndpoint, sweepTestEndpoint, sweepTestRun},
		{"list", other, other, sweepTestEndpoint, sweepTestRun},
		{"behind a local recorder", "http://127.0.0.1:1", other, sweepTestEndpoint, sweepTestRun},
		{"run", sweepTestEndpoint, sweepTestEndpoint, sweepTestEndpoint, "another-run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("unused")
			cmd.Env = []string{HardwareSweepNames + "=" + newSweepTestList(t, tc.header), HardwareSweepRun + "=" + tc.run, envVar("ENDPOINT") + "=" + tc.upstream}
			stop, err := startSweepProxy(cmd, tfAction{operation: tfApply}, tc.endpoint, func(error) {}, func(error) {})
			if err == nil {
				stop()
				t.Fatal("the recorder started")
			}
		})
	}
}
