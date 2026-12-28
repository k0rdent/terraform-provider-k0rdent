package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestClusterWaitsForQueuedTokenWrite(t *testing.T) {
	const oldToken, newToken = "old-token", "new-token"
	type reading struct {
		token, state, uid string
		status            int
	}
	old := reading{token: oldToken, state: settledState}
	active := reading{token: newToken, state: settledState}
	updating := reading{token: newToken, state: updatingState}
	for _, tc := range []struct {
		name        string
		reads       []reading
		interruptAt int
		timesOut    bool
		final       reading
		wantError   string
		wantToken   string
	}{
		{name: "token appears later", reads: []reading{old, old, active}, wantToken: newToken},
		{name: "token appears before settlement", reads: []reading{updating, active}, wantToken: newToken},
		{name: "already settled", reads: []reading{active}, wantToken: newToken},
		{name: "one unexplained forbidden read", reads: []reading{old, {status: http.StatusForbidden}, active}, wantToken: newToken},
		{name: "token never appears", reads: []reading{old}, timesOut: true, final: old,
			wantError: "The cluster doesn't show the new create token yet", wantToken: oldToken},
		{name: "token appears at the deadline", reads: []reading{old}, timesOut: true, final: active, wantToken: newToken},
		{name: "never settles", reads: []reading{updating}, timesOut: true, final: updating,
			wantError: "The cluster did not settle after the create token write", wantToken: newToken},
		{name: "interrupted read", reads: []reading{old, old}, interruptAt: 2, final: active, wantToken: newToken},
		{name: "different UID", reads: []reading{old, {token: newToken, state: settledState, uid: identityOther}},
			wantError: "Could not confirm the cluster's identity", wantToken: oldToken},
		{name: "gone", reads: []reading{old, {status: http.StatusNotFound}},
			wantError: "Could not confirm the cluster's identity", wantToken: oldToken},
		{name: "unreadable", reads: []reading{old, {status: http.StatusUnauthorized}},
			wantError: "Could not read the cluster claimed by the create token", wantToken: oldToken},
		{name: "failed with the token", reads: []reading{old, {token: newToken, state: failedState}}, wantToken: newToken},
		{name: "failed without the token", reads: []reading{old, {token: oldToken, state: failedState}},
			wantError: "The cluster doesn't show the new create token yet", wantToken: oldToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				timeout := "5s"
				if tc.timesOut {
					// Put the deadline between polls so the two timers never fire together.
					timeout = "101ms"
				}
				patches, reads, finalReads := 0, 0, 0
				wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					reply := old
					status := http.StatusOK
					switch {
					case req.URL.Path == identityPath && req.Method == http.MethodPatch:
						patches++
						raw, err := readRequestBody(req)
						if err != nil {
							t.Fatal(err)
						}
						body := preflightPatchTags(t, req.Method+" "+req.URL.Path+" "+string(raw))
						if body[createTokenTag()] != newToken {
							t.Error("PATCH did not send the new token")
						}
						status, reply = http.StatusAccepted, updating
					case req.URL.Path == identityPath && req.Method == http.MethodGet:
						if patches != 0 {
							reads++
							if reads == tc.interruptAt {
								cancel()
								return nil, req.Context().Err()
							}
							reply = tc.reads[min(reads, len(tc.reads))-1]
							if deadline, ok := req.Context().Deadline(); ok && time.Until(deadline) > 5*time.Second {
								finalReads++
								if tc.final != (reading{}) {
									reply = tc.final
								}
							}
						}
					case req.Method == http.MethodGet && patches == 0:
						writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}, "events": []any{}})
						return w.Result(), nil
					default:
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					if reply.status != 0 {
						if reply.status == http.StatusForbidden {
							w.WriteHeader(reply.status)
						} else {
							writeTestError(t, w, reply.status, "fixture: cluster read failed")
						}
						return w.Result(), nil
					}
					body := keptPlatformBody()
					body["tags"] = map[string]string{createTokenTag(): reply.token}
					body["state"] = reply.state
					if reply.uid != "" {
						body["uid"] = reply.uid
					}
					writeTestJSON(t, w, status, body)
					return w.Result(), nil
				})

				const endpoint = "https://api.example.test"
				const binding = "/v1/regions/test/compute/cluster-types/test"
				client, err := k0rdent.New(endpoint, k0rdent.WithTransport(wire))
				if err != nil {
					t.Fatal(err)
				}
				meta := &Meta{Client: client, Region: "test", Project: "test",
					Wait: waitConfig{Interval: 5 * time.Millisecond, Timeout: 5 * time.Second}}
				provider := inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta}
				run := newProtocolRunWithProvider(t, endpoint, clusterResourceSuffix, map[string]tftypes.Value{
					"id": str("c1"), nameClusterType: str(binding), nameDisplayName: str("old"),
					nameNodePool: workersValue(1), createTokenAttribute: str(newToken),
				}, map[string]string{"update": timeout}, provider)
				prior := legacyPoolRow(t, run, binding, 1)
				prior = withValues(t, prior, map[string]tftypes.Value{"timeouts": recoveryValue(t, run.config, "timeouts")})
				state, private := run.read(prior, legacyUID(t, identityHeld))
				checkClusterToken(t, state, private, oldToken)
				plan := run.plan(state, private)
				started := time.Now()
				got := run.apply(ctx, state, plan)

				errs := diagnosticErrors(got.diags)
				if tc.wantError == "" && len(errs) != 0 || tc.wantError != "" && !strings.Contains(strings.Join(errs, "\n"), tc.wantError) {
					t.Errorf("apply errors = %v, want %q", errs, tc.wantError)
				}
				if patches != 1 {
					t.Errorf("sent %d PATCH requests, want 1", patches)
				}
				if tc.timesOut {
					if elapsed := time.Since(started); elapsed != 101*time.Millisecond {
						t.Errorf("waited %v, want the 101ms update timeout", elapsed)
					}
					if polls := reads - finalReads; polls != 21 {
						t.Errorf("polled %d times, want 21 polls at 5ms intervals", polls)
					}
				} else if polls := reads - finalReads; polls != len(tc.reads) {
					t.Errorf("polled %d times after the PATCH, want %d", polls, len(tc.reads))
				}
				if want := tc.final != (reading{}); finalReads > 1 || (finalReads == 1) != want {
					t.Errorf("read %d times outside the update deadline, want final read %t", finalReads, want)
				}
				checkClusterToken(t, got.state, got.private, tc.wantToken)
				if lifecycle := recoveryValue(t, got.state, nameState); !lifecycle.Equal(str(settledState)) {
					t.Errorf("recorded cluster state = %v, want the state read before the token write", lifecycle)
				}
			})
		})
	}
}
