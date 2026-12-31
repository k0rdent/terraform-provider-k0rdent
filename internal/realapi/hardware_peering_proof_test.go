package realapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func checkPeeringProbeRuleCount(t *testing.T, log string) {
	t.Helper()
	counts := regexp.MustCompile(`"security group on the cluster"\s*=\s*".*rules: (\d+) sent, (\d+) on the platform"`).FindAllStringSubmatch(log, -1)
	if len(counts) == 0 {
		t.Fatal("the walkthrough did not report the security group rule count")
	}
	for _, count := range counts {
		if count[1] != count[2] {
			t.Errorf("the walkthrough sent %s rules and the platform reported %s", count[1], count[2])
		}
	}
	t.Log(counts[len(counts)-1][0])
}

func TestHardwarePeeringPodWaitsForSuccessAndCleansUp(t *testing.T) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is needed to exercise the workload request")
	}
	for _, phase := range []string{"Succeeded", "Failed"} {
		t.Run(phase, func(t *testing.T) {
			calls := make(chan string, 4)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- r.Method + " " + r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodPost:
					var body attrs
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || object(body["spec"])["hostNetwork"] != true {
						t.Errorf("wanted a probe on an existing node's network: %v, %v", body, err)
					}
					_, _ = fmt.Fprint(w, `{"kind":"Pod","apiVersion":"v1"}`)
				case http.MethodGet:
					_, _ = fmt.Fprintf(w, `{"kind":"Pod","apiVersion":"v1","status":{"phase":%q}}`, phase)
				case http.MethodDelete:
					_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
				}
			}))
			defer s.Close()
			config := peeringTestKubeconfig(t, s.URL)
			err := runPeeringPod(t.Context(), config, "10.80.11.1")
			for i, want := range []string{"POST " + peeringProbePods, "GET " + peeringProbePods + "/" + peeringProbeName, "DELETE " + peeringProbePods + "/" + peeringProbeName} {
				select {
				case got := <-calls:
					t.Log(got)
					if got != want {
						t.Errorf("request %d = %q, want %q", i, got, want)
					}
				default:
					t.Fatalf("missing request %q, probe result %v", want, err)
				}
			}
			if phase == "Succeeded" && err != nil || phase == "Failed" && (err == nil || !strings.Contains(err.Error(), "not proven")) {
				t.Fatalf("phase %s, probe result %v", phase, err)
			}
		})
	}
}

func TestHardwarePeeringPodReportsWhyItCannotStart(t *testing.T) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is needed to exercise the workload request")
	}
	const unschedulable = `{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable"}]}`
	const pulling = `{"phase":"Pending","containerStatuses":[{"name":"probe","state":{"waiting":{"reason":"ImagePullBackOff"}}}]}`
	const noBanner = `{"phase":"Failed","reason":"DeadlineExceeded","containerStatuses":[{"name":"probe","state":{"terminated":{"startedAt":"2026-01-01T00:00:00Z"}}}]}`
	for _, tc := range []struct {
		name, pending, next, want string
	}{
		{"unschedulable", unschedulable, "", "could not be scheduled (Unschedulable)"},
		{"image pull", pulling, "", "could not pull its image (ImagePullBackOff)"},
		{"image pull reaches pod deadline", pulling, `{"phase":"Failed","reason":"DeadlineExceeded"}`, "could not pull its image (ImagePullBackOff)"},
		{"image pull recovers but SSH is late", pulling, noBanner, "The host did not return an SSH banner"},
		{"scheduling recovers", unschedulable, `{"phase":"Succeeded"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var reads atomic.Int32
			var exists atomic.Bool
			path := peeringProbePods + "/" + peeringProbeName
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == peeringProbePods && !exists.Swap(true):
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"kind":"Pod","apiVersion":"v1"}`)
				case r.Method == http.MethodGet && r.URL.Path == path && exists.Load():
					status := tc.pending
					if reads.Add(1) > 1 && tc.next != "" {
						status = tc.next
					}
					fmt.Fprintf(w, `{"kind":"Pod","apiVersion":"v1","status":%s}`, status)
				case r.Method == http.MethodDelete && r.URL.Path == path && exists.Swap(false):
					fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
				default:
					t.Errorf("unexpected probe request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer s.Close()
			config := peeringTestKubeconfig(t, s.URL)
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := runPeeringPod(ctx, config, "10.80.11.1")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("probe returned %v, want %q", err, tc.want)
			}
			if exists.Load() || reads.Load() < 2 {
				t.Errorf("probe used %d status reads and still exists = %t", reads.Load(), exists.Load())
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second || tc.next == "" && ctx.Err() != context.DeadlineExceeded {
				t.Errorf("probe stopped after %s with context error %v", elapsed, ctx.Err())
			}
		})
	}
}

func peeringTestKubeconfig(t *testing.T, url string) string {
	t.Helper()
	config := filepath.Join(t.TempDir(), "kubeconfig")
	write(t, config, fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: mock
  cluster: {server: %s}
contexts:
- name: mock
  context: {cluster: mock, user: mock}
current-context: mock
users:
- name: mock
  user: {}
`, url))
	return config
}
