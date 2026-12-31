package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A shape names every field and its JSON type and never a value, so a token
// or a key in a body never reaches a recording.
func TestAShapeHoldsFieldsAndTypesButNoValues(t *testing.T) {
	body := `{"token":"s3cret-value","count":3,"ok":true,"gone":null,"keys":[{"id":"k1"},{"id":"k2","extra":1}]}`
	got := shapeOf([]byte(body))
	want := []string{
		"$ object", "$.count number", "$.gone null", "$.keys array",
		"$.keys[] object", "$.keys[].extra number", "$.keys[].id string",
		"$.ok bool", "$.token string",
	}
	if !slices.Equal(got, want) {
		t.Errorf("shapeOf = %q, want %q", got, want)
	}
	for _, s := range got {
		for _, value := range []string{"s3cret-value", "k1", "k2", "true", "3"} {
			if strings.Contains(s, value) {
				t.Errorf("shape %q carries the value %q", s, value)
			}
		}
	}
	if got := shapeOf([]byte("not json")); got != nil {
		t.Errorf("shapeOf(not json) = %q, want none", got)
	}
}

// The recorder answers the client exactly as the upstream did, and writes the
// request's shape beside the answer's.
func TestTheRecorderPassesAnswersThroughAndRecordsBothShapes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"echo":` + string(sent) + `}`)); err != nil {
			t.Errorf("the upstream's write: %v", err)
		}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []exchange
	rec := httptest.NewServer(recorder(target, func(e exchange) error { mu.Lock(); got = append(got, e); mu.Unlock(); return nil }))
	defer rec.Close()

	// The server's own client, not http.Post: the shared default transport is
	// one another test's CloseIdleConnections can break a request on.
	resp, err := rec.Client().Post(rec.URL+"/v1/things", "application/json", strings.NewReader(`{"name":"n"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || string(body) != `{"echo":{"name":"n"}}` {
		t.Errorf("the client got %d %s, want the upstream's 201 and body", resp.StatusCode, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("recorded %d exchanges, want 1", len(got))
	}
	e := got[0]
	if e.Method != http.MethodPost || e.Path != "/v1/things" || e.Status != http.StatusCreated {
		t.Errorf("recorded %s %s %d", e.Method, e.Path, e.Status)
	}
	if !slices.Equal(e.Request, []string{"$ object", "$.name string"}) {
		t.Errorf("request shape = %q", e.Request)
	}
	if !slices.Contains(e.Response, "$.echo.name string") {
		t.Errorf("response shape = %q", e.Response)
	}
}

func TestTheRecorderDropsTheConnectionWhenItCannotDialUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewServer(recorder(target, func(e exchange) error {
		t.Errorf("recorded an exchange without an upstream response: %+v", e)
		return nil
	}))
	defer rec.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rec.URL+"/v1/things", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rec.Client().Do(req)
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatalf("recorder returned HTTP %d for a refused connection, want EOF", resp.StatusCode)
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("recorder returned %v for a refused connection, want EOF", err)
	}
}

func TestRecorderOnlyAcceptsLoopbackHosts(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	forwarded := 0
	handler := recorder(target, func(exchange) error { forwarded++; return nil })
	for _, tc := range []struct {
		host string
		want int
	}{
		{"localhost", http.StatusNoContent},
		{"LOCALHOST:8080", http.StatusNoContent},
		{"127.0.0.2:8080", http.StatusNoContent},
		{"[::1]", http.StatusNoContent},
		{"[::1]:8080", http.StatusNoContent},
		{"localhost.example.invalid", http.StatusForbidden},
		{"192.0.2.1:8080", http.StatusForbidden},
		{"localhost:invalid", http.StatusForbidden},
		{"", http.StatusForbidden},
	} {
		t.Run(tc.host, func(t *testing.T) {
			before := forwarded
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			req.Host = tc.host
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.want || (forwarded > before) != (tc.want == http.StatusNoContent) {
				t.Errorf("Host %q returned %d, forwarded = %t, want %d", tc.host, w.Code, forwarded > before, tc.want)
			}
		})
	}
}

func TestRecordRefusesExistingOutput(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "existing.ndjson")
	if err := os.WriteFile(regular, []byte("existing data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "missing.ndjson")
	link := filepath.Join(dir, "link.ndjson")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{regular, link} {
		err := record([]string{"-upstream", "http://127.0.0.1", "-out", path, "-listen", "127.0.0.1:invalid"})
		if !errors.Is(err, os.ErrExist) {
			t.Errorf("record with %s returned %v, want existing output error", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("symlink target should remain absent, stat returned %v", err)
	}
}

const testSpec = `
paths:
  /v1/clusters/{id}:
    get: {}
  /v1/clusters/{id}/cancel:
    post: {}
  /v1/clusters/default:
    get: {}
`

// compareFiles writes the spec, both recordings and the accepted list, and
// runs compare on them.
func compareFiles(t *testing.T, fake, api []exchange, accepted []acceptedDiff, flags ...string) (bool, string, error) {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	recording := func(es []exchange) []byte {
		var b bytes.Buffer
		for _, e := range es {
			line, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(append(line, '\n'))
		}
		return b.Bytes()
	}
	args := []string{
		"-spec", write("spec.yaml", []byte(testSpec)),
		"-fake", write("fake.ndjson", recording(fake)),
		"-real", write("real.ndjson", recording(api)),
	}
	if accepted != nil {
		raw, err := json.Marshal(accepted)
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, "-accepted", write("accepted.json", raw))
	}
	args = append(args, flags...)
	var out bytes.Buffer
	clean, err := compare(args, &out)
	return clean, out.String(), err
}

func get(path string, response ...string) exchange {
	return exchange{Method: "GET", Path: path, Status: 200, Response: response}
}

const getCluster = "GET /v1/clusters/{id} 200"

// An answer the recorder can't write fails the request, so the step that
// sent it fails, and no run compares a recording with holes in it.
func TestAnAnswerTheRecorderCannotWriteFailsTheRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewServer(recorder(target, func(exchange) error { return errors.New("disk full") }))
	defer rec.Close()
	resp, err := rec.Client().Get(rec.URL + "/v1/things")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("the client got %d, want 502 when the answer can't be recorded", resp.StatusCode)
	}
}

func TestCompareNamesEachDifferenceAndItsSide(t *testing.T) {
	fake := []exchange{get("/v1/clusters/a", "$ object", "$.id string", "$.message string", "$.count string")}
	api := []exchange{get("/v1/clusters/b", "$ object", "$.id string", "$.uid string", "$.count number")}
	clean, out, err := compareFiles(t, fake, api, nil)
	if err != nil {
		t.Fatal(err)
	}
	if clean {
		t.Errorf("compare passed with three differences:\n%s", out)
	}
	for _, want := range []string{
		"response $.message: the fake answers it, the real API never did",
		"response $.uid: the real API answers it, the fake never did",
		"response $.count: the fake answers string, the real API number",
		"1 operations compared, 3 unexcused differences",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

func TestCompareEscapesKeysInDiagnostics(t *testing.T) {
	body := []byte(`{"first\nsecond\u001b":true}`)
	fake := []exchange{get("/v1/clusters/a", "$ object")}
	api := []exchange{get("/v1/clusters/a", shapeOf(body)...)}
	clean, out, err := compareFiles(t, fake, api, nil)
	if err != nil {
		t.Fatal(err)
	}
	if clean || strings.ContainsRune(out, '\x1b') || strings.Contains(out, "first\nsecond") ||
		!strings.Contains(out, `response $.first\nsecond\x1b: the real API answers it`) {
		t.Errorf("compare should report the key with its control characters escaped, got %q", out)
	}
}

func TestAnAcceptedLineExcusesItsDifferenceAndASubtree(t *testing.T) {
	fake := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	api := []exchange{get("/v1/clusters/a", "$ object", "$.id string", "$.uid string", "$.health object", "$.health.reason string")}
	accepted := []acceptedDiff{
		{Operation: getCluster, Field: "response $.uid", Side: "real", Reason: "not read"},
		{Operation: getCluster, Field: "response $.health*", Side: "real", Reason: "landscape data"},
	}
	clean, out, err := compareFiles(t, fake, api, accepted)
	if err != nil {
		t.Fatal(err)
	}
	if !clean || !strings.Contains(out, "0 unexcused differences, 3 accepted, 0 stale") {
		t.Errorf("the accepted lines didn't excuse every difference:\n%s", out)
	}

	// The same line on the wrong side excuses nothing, and goes stale.
	accepted[0].Side = "fake"
	clean, out, err = compareFiles(t, fake, api, accepted)
	if err != nil {
		t.Fatal(err)
	}
	if clean || !strings.Contains(out, "accepted, but no longer differs: "+getCluster+" response $.uid (fake)") {
		t.Errorf("a line for the wrong side passed:\n%s", out)
	}
}

func TestAStaleAcceptedLineFails(t *testing.T) {
	same := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	accepted := []acceptedDiff{{Operation: getCluster, Field: "response $.uid", Side: "real", Reason: "was a difference once"}}
	clean, out, err := compareFiles(t, same, same, accepted)
	if err != nil {
		t.Fatal(err)
	}
	if clean || !strings.Contains(out, "1 stale accepted lines") {
		t.Errorf("a line that excuses nothing passed:\n%s", out)
	}
}

func TestAnInFlightLineMayMatchNothingAndExcusesOnlyItsField(t *testing.T) {
	settled := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	inFlight := []exchange{get("/v1/clusters/a", "$ object", "$.id string", "$.progress object", "$.progress.total number")}
	accepted := []acceptedDiff{
		{Operation: getCluster, Field: "response $.progress", Side: "real", InFlight: true, Reason: "only while an operation runs"},
		{Operation: getCluster, Field: "response $.progress.*", Side: "real", InFlight: true, Reason: "only while an operation runs"},
	}
	for _, tc := range []struct {
		name         string
		fake, actual []exchange
		want         bool
	}{
		{"the read missed it", settled, settled, true},
		{"the read caught it", settled, inFlight, true},
		{"only the fake answers it", inFlight, settled, false},
		{"another field came with it", settled, append([]exchange{get("/v1/clusters/a", "$ object", "$.id string", "$.progressNote string")}, inFlight...), false},
	} {
		clean, out, err := compareFiles(t, tc.fake, tc.actual, accepted)
		if err != nil {
			t.Fatal(err)
		}
		if clean != tc.want {
			t.Errorf("%s: clean = %t, want %t:\n%s", tc.name, clean, tc.want, out)
		}
	}
	accepted[0].Side = "fake"
	if _, _, err := compareFiles(t, settled, settled, accepted); err == nil || !strings.Contains(err.Error(), "is in_flight, which is for a field that the real API answers") {
		t.Errorf("an in_flight line for the fake returned %v, want a refusal", err)
	}
}

func TestAPartialRunWithNoSharedOperationsFails(t *testing.T) {
	fake := get("/v1/clusters/a", "$ object")
	actual := get("/v1/clusters/a", "$ object")
	actual.Status = http.StatusInternalServerError
	clean, out, err := compareFiles(t, []exchange{fake}, []exchange{actual}, nil, "-partial")
	if err != nil {
		t.Fatal(err)
	}
	if clean {
		t.Errorf("partial comparison passed without a shared operation:\n%s", out)
	}
	if !strings.Contains(out, "0 operations compared") {
		t.Errorf("output does not establish the zero-comparison fixture:\n%s", out)
	}
}

// A run that covers only some operations, such as hardware mode's, lists the
// accepted lines it didn't see without failing on them: the full run on kind
// is what keeps the list from going stale. A difference still fails it.
func TestAPartialRunListsAcceptedLinesItDidNotSeeAndPasses(t *testing.T) {
	same := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	accepted := []acceptedDiff{{Operation: getCluster, Field: "response $.uid", Side: "real", Reason: "was a difference once"}}
	clean, out, err := compareFiles(t, same, same, accepted, "-partial")
	if err != nil {
		t.Fatal(err)
	}
	if !clean || !strings.Contains(out, "not seen in this partial run: "+getCluster+" response $.uid (real)") ||
		!strings.Contains(out, "0 stale accepted lines, 1 not seen") {
		t.Errorf("a partial run failed on, or didn't list, a line it didn't see:\n%s", out)
	}

	differs := []exchange{get("/v1/clusters/a", "$ object", "$.id string", "$.extra string")}
	clean, out, err = compareFiles(t, same, differs, accepted, "-partial")
	if err != nil {
		t.Fatal(err)
	}
	if clean || !strings.Contains(out, "1 unexcused differences") {
		t.Errorf("a partial run passed with a difference:\n%s", out)
	}
}

func TestAnAcceptedLineNeedsAReason(t *testing.T) {
	same := []exchange{get("/v1/clusters/a", "$ object")}
	_, _, err := compareFiles(t, same, same, []acceptedDiff{{Operation: getCluster, Field: "response $.uid", Side: "real"}})
	if err == nil || !strings.Contains(err.Error(), "has no reason") {
		t.Errorf("err = %v, want one naming the missing reason", err)
	}
}

// An entry for another landscape neither excuses a difference in this one
// nor fails as stale: the other landscape's run keeps it current.
func TestAnEntryForAnotherLandscapeIsNeitherMatchedNorStale(t *testing.T) {
	fake := []exchange{get("/v1/clusters/a", "$ object", "$.id string", "$.region string")}
	api := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	accepted := []acceptedDiff{{Operation: getCluster, Field: "response $.region", Side: "fake", Landscape: "hardware", Reason: "the landscape's project predates regions"}}

	clean, out, err := compareFiles(t, fake, api, accepted, "-landscape", "kind")
	if err != nil {
		t.Fatal(err)
	}
	if clean || !strings.Contains(out, "1 unexcused differences") {
		t.Errorf("an entry for the hardware landscape excused a difference the kind run found:\n%s", out)
	}
	if strings.Contains(out, "no longer differs") || !strings.Contains(out, "0 stale accepted lines") {
		t.Errorf("the kind run counted the hardware entry as stale:\n%s", out)
	}

	clean, out, err = compareFiles(t, fake, api, accepted, "-landscape", "hardware")
	if err != nil {
		t.Fatal(err)
	}
	if !clean || !strings.Contains(out, "0 unexcused differences, 1 accepted, 0 stale") {
		t.Errorf("the hardware run didn't excuse its own landscape's difference:\n%s", out)
	}
}

// An entry for the landscape being judged that matches nothing is stale, as
// one without a landscape is.
func TestAnEntryForItsLandscapeThatMatchesNothingIsStale(t *testing.T) {
	same := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	accepted := []acceptedDiff{{Operation: getCluster, Field: "response $.region", Side: "fake", Landscape: "kind", Reason: "was a difference once"}}

	clean, out, err := compareFiles(t, same, same, accepted, "-landscape", "kind")
	if err != nil {
		t.Fatal(err)
	}
	if clean || !strings.Contains(out, "accepted, but no longer differs: "+getCluster+" response $.region (fake)") ||
		!strings.Contains(out, "1 stale accepted lines") {
		t.Errorf("a stale line for this landscape passed:\n%s", out)
	}

	// The same line under -partial for the other landscape is not even listed
	// as not seen: this run can't show it.
	clean, out, err = compareFiles(t, same, same, accepted, "-landscape", "hardware", "-partial")
	if err != nil {
		t.Fatal(err)
	}
	if !clean || strings.Contains(out, "$.region") || !strings.Contains(out, "0 stale accepted lines, 0 not seen") {
		t.Errorf("a partial run for another landscape listed the kind entry:\n%s", out)
	}
}

// An entry without a landscape applies to every landscape.
func TestAnEntryWithoutALandscapeAppliesToEveryLandscape(t *testing.T) {
	fake := []exchange{get("/v1/clusters/a", "$ object", "$.id string", "$.region string")}
	api := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	accepted := []acceptedDiff{{Operation: getCluster, Field: "response $.region", Side: "fake", Reason: "landscape data"}}
	for _, landscape := range []string{"kind", "hardware"} {
		clean, out, err := compareFiles(t, fake, api, accepted, "-landscape", landscape)
		if err != nil {
			t.Fatal(err)
		}
		if !clean || !strings.Contains(out, "0 unexcused differences, 1 accepted, 0 stale") {
			t.Errorf("an entry without a landscape didn't excuse the difference for %s:\n%s", landscape, out)
		}
	}
	// And it still goes stale in both once the difference is gone.
	same := []exchange{get("/v1/clusters/a", "$ object", "$.id string")}
	for _, landscape := range []string{"kind", "hardware"} {
		clean, out, err := compareFiles(t, same, same, accepted, "-landscape", landscape)
		if err != nil {
			t.Fatal(err)
		}
		if clean || !strings.Contains(out, "1 stale accepted lines") {
			t.Errorf("an entry without a landscape stopped being stale for %s once nothing matched:\n%s", landscape, out)
		}
	}
}

// A landscape is kind or hardware, both on the flag and on an entry, and an
// entry that names one needs the flag.
func TestTheLandscapeIsKindOrHardwareAndNamedEntriesNeedTheFlag(t *testing.T) {
	fake := []exchange{get("/v1/clusters/a", "$ object")}
	api := []exchange{get("/v1/clusters/a", "$ object")}
	_, _, err := compareFiles(t, fake, api, nil, "-landscape", "elsewhere")
	if err == nil || !strings.Contains(err.Error(), "-landscape is \"elsewhere\", want kind or hardware") {
		t.Errorf("err = %v, want one naming the bad landscape", err)
	}
	_, _, err = compareFiles(t, fake, api, []acceptedDiff{{Operation: getCluster, Field: "response $.uid", Side: "real", Landscape: "fake", Reason: "not a real-side landscape"}})
	if err == nil || !strings.Contains(err.Error(), "names landscape \"fake\", and the landscapes are kind and hardware") {
		t.Errorf("err = %v, want one naming the bad entry landscape", err)
	}
	_, _, err = compareFiles(t, fake, api, []acceptedDiff{{Operation: getCluster, Field: "response $.uid", Side: "real", Landscape: "hardware", Reason: "the hardware run's alone"}})
	if err == nil || !strings.Contains(err.Error(), "is for the hardware landscape, so compare needs -landscape") {
		t.Errorf("err = %v, want one asking for the landscape", err)
	}
}

// A path is named by the most literal template that matches it, so
// /clusters/default isn't read as a cluster called "default", and a path no
// template matches, such as the fake's own harness calls, is left out.
func TestOperationsAreNamedByTheMostLiteralTemplate(t *testing.T) {
	// The fake's default answers one shape and a cluster another, so if
	// both were read as GET /v1/clusters/{id}, compare would find drift.
	fakeDefault := get("/v1/clusters/default", "$ object", "$.only string")
	realCluster := get("/v1/clusters/a", "$ object", "$.id string")
	harness := exchange{Method: "POST", Path: "/_harness/refuse-reads", Status: 200, Response: []string{"$ object"}}
	clean, out, err := compareFiles(t, []exchange{fakeDefault, harness}, []exchange{realCluster}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if clean || !strings.Contains(out, "0 operations compared") || strings.Contains(out, "_harness") {
		t.Errorf("want GET /v1/clusters/default and GET /v1/clusters/{id} kept apart, and the harness call left out:\n%s", out)
	}
}
