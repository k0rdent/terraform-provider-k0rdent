package realapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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

func sweepTestClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
}

// Terraform is killed while the platform still works on its create.
func TestSweepProxyRecordsACreateTerraformDidNotWaitFor(t *testing.T) {
	t.Parallel()
	arrived, answer := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(arrived)
		<-answer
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

const sweepForeignUID = "00000000-0000-4000-8000-000000000099"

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
