package realapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func TestHardwarePreflightRepeatsOneRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		recover bool
	}{
		{"busy then healthy", http.StatusServiceUnavailable, true},
		{"forbidden", http.StatusForbidden, false},
		{"never recovers", http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 || !tc.recover {
					w.WriteHeader(tc.status)
					return
				}
				fmt.Fprint(w, "ok")
			}))
			defer s.Close()
			hw := hwRun{preflightRetry: retryWindow{limit: 250 * time.Millisecond, pause: 30 * time.Millisecond}}
			start := time.Now()
			raw, err := hw.preflightGet(t.Context(), func(ctx context.Context) (*http.Response, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
				if err != nil {
					return nil, err
				}
				return s.Client().Do(req)
			})
			switch {
			case tc.recover:
				if err != nil || string(raw) != "ok" || calls.Load() != 2 {
					t.Errorf("recovering read = %q, %v after %d calls", raw, err, calls.Load())
				}
			case tc.status == http.StatusForbidden:
				if err == nil || calls.Load() != 1 {
					t.Errorf("forbidden read = %v after %d calls", err, calls.Load())
				}
			default:
				if err == nil || calls.Load() < 2 || time.Since(start) > 2*time.Second {
					t.Errorf("unavailable read = %v after %d calls and %s", err, calls.Load(), time.Since(start))
				}
			}
		})
	}
}

func TestHardwarePreflightRepeatsTransportFailures(t *testing.T) {
	for _, status := range []int{0, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway} {
		hw := hwRun{preflightRetry: retryWindow{limit: time.Second, pause: time.Millisecond}}
		calls := 0
		body, err := hw.preflightGet(t.Context(), func(context.Context) (*http.Response, error) {
			calls++
			if calls > 1 {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			}
			if status == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		if calls != 2 || err != nil || string(body) != "ok" {
			t.Errorf("status %d: got %q, %v after %d calls", status, body, err, calls)
		}
	}
}

const (
	pinnedRealVersion = "11111111-1111-1111-1111-111111111111"
	pinnedFakeVersion = "22222222-2222-2222-2222-222222222222"
)

func TestHardwarePinsEachSidesClusterType(t *testing.T) {
	t.Setenv("REAL_API_ORGANIZATION_ID", "org-demo")
	t.Setenv("REAL_API_NODE_BUDGET", "4")
	var calls []string
	var mu sync.Mutex
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		calls = append(calls, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case typePath("test-type"):
			fmt.Fprintf(w, `{"versionId":%q,"status":"available","nodePools":[]}`, pinnedRealVersion)
		case typePath("test-type") + "/versions/" + pinnedRealVersion:
			fmt.Fprintf(w, `{"versionId":%q,"status":"available","nodePools":[{"id":"cp","role":"control-plane","nodeCountDefault":1,"nodeCountMin":1,"nodeCountMax":1}]}`, pinnedRealVersion)
		case typePath(controlPlaneOnlyType), typePath(hardwareFakeType(PoolWalkthroughLayout{})):
			fmt.Fprintf(w, `{"versionId":%q,"status":"available","nodePools":[]}`, pinnedFakeVersion)
		default:
			fmt.Fprint(w, preflightLayoutReply(r.URL.Path, "", 4))
		}
	}))
	defer s.Close()
	hw := &hwRun{o: newOutput(io.Discard, io.Discard), region: "local", project: "demo",
		clusterType: "test-type", onSwitches: []string{"cluster"}, r: &tfRun{}}
	api, err := client(s.URL, k0rdent.NewServiceAccountCredential("id", "secret", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := hw.preflightWalkthrough(t.Context(), api); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	initialCalls := slices.Clone(calls)
	mu.Unlock()
	if len(hw.pools) != 1 || hw.pools[0].Id != "cp" || slices.Index(initialCalls, typePath("test-type")) == -1 ||
		slices.Index(initialCalls, typePath("test-type")+"/versions/"+pinnedRealVersion) == -1 {
		t.Fatalf("pools = %+v, requests = %v", hw.pools, initialCalls)
	}
	checkPinnedConfigs(t, hw, s.URL)
	var typeReads []string
	mu.Lock()
	defer mu.Unlock()
	for _, path := range calls {
		if strings.Contains(path, "cluster-types/") {
			typeReads = append(typeReads, path)
		}
	}
	wantReads := []string{typePath("test-type"), typePath("test-type") + "/versions/" + pinnedRealVersion,
		typePath(controlPlaneOnlyType), typePath(hardwareFakeType(PoolWalkthroughLayout{}))}
	if !reflect.DeepEqual(typeReads, wantReads) {
		t.Errorf("cluster type reads = %q, want %q", typeReads, wantReads)
	}
}

func checkPinnedConfigs(t *testing.T, hw *hwRun, endpoint string) {
	t.Helper()
	for _, tc := range []struct {
		mode side
		want string
	}{{hwReal, pinnedRealVersion}, {hwFake, pinnedFakeVersion}} {
		r := &tfRun{env: env(map[string]string{envVar("ENDPOINT"): endpoint, envVar("CLIENT_ID"): "id", envVar("CLIENT_SECRET"): "secret"})}
		job := walkthroughRun{runner: r, mode: tc.mode, hw: hw, pick: walkthrough.Picks{Region: "local", Filtered: "test-type"}}
		f := walkthrough.Reader(fullEverything, "test", "", job.pick)
		hw.baselineFallback = false
		if err := job.configureHardwareBaseline(t.TempDir(), &f); err != nil {
			t.Fatal(err)
		}
		if got := f.Settings["cluster_type_version"]; got != tc.want {
			t.Errorf("%s full pin = %q, want %s", tc.mode, got, tc.want)
		}
		f, _ = job.hardwarePoolConfig()
		if err := job.pinClusterType(t.Context(), &f); err != nil {
			t.Fatal(err)
		}
		if got := f.Settings["cluster_type_version"]; got != tc.want {
			t.Errorf("%s pool pin = %q, want %s", tc.mode, got, tc.want)
		}
	}
}

func typePath(typ string) string {
	return "/v1/regions/local/compute/cluster-types/" + typ
}
