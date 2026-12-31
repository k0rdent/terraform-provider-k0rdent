package provider

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// tokenWaitAPI makes every request wait for a new token, and replaces the
// object while it answers one of those token requests.
type tokenWaitAPI struct {
	*deleteUIDAPI
	swapAt int
	// slow is how long the platform takes to answer a read.
	slow time.Duration

	mu       sync.Mutex
	tokens   int
	swapped  bool
	reached  bool
	accepted bool
}

func (a *tokenWaitAPI) handler() http.Handler {
	next := a.deleteUIDAPI.handler()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodPost:
			a.mu.Lock()
			a.tokens++
			a.swapped = a.swapped || a.tokens == a.swapAt
			a.mu.Unlock()
			writeJSON(w, map[string]any{"access_token": "t" + strconv.Itoa(a.tokens), "token_type": "Bearer", "expires_in": 1})
			return
		case http.MethodGet:
			select {
			case <-req.Context().Done():
				return
			case <-time.After(a.slow):
			}
		case http.MethodDelete:
			a.mu.Lock()
			a.reached = a.reached || a.swapped
			a.accepted = true
			a.mu.Unlock()
		}
		next.ServeHTTP(w, req)
	})
}

func (a *tokenWaitAPI) view(int, int) deleteView {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.swapped:
		return deleteView{uid: otherDeleteUID, state: "active"}
	case a.accepted:
		return goneView
	}
	return deleteView{uid: heldDeleteUID, state: "active"}
}

// signedInClient builds the client the way newMeta does, with the sign-in
// outside the retry layer.
func signedInClient(t *testing.T, handler http.Handler) *k0rdent.ClientWithResponses {
	t.Helper()
	next := new(rateLimitTransport)
	client, err := k0rdent.New("http://127.0.0.1",
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("client", "secret", nil)),
		k0rdent.WithTransport(retryTransportFunc(func(req *http.Request) (*http.Response, error) { return next.RoundTrip(req) })))
	if err != nil {
		t.Fatal(err)
	}
	*next = newRateLimitTransport(retryTransportFunc(answerInProcess(handler)))
	next.stampWith(client)
	return client
}

func (c deleteUIDCase) destroySignedIn(t *testing.T, api *deleteUIDAPI, handler http.Handler) deleteRun {
	t.Helper()
	configured := &protocolHandlerProvider{t: t, handler: handler, signsIn: true,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	server, schemas := configuredDeleteServer(t, configured, "http://127.0.0.1", "5m")
	return c.destroyThrough(t, api, server, schemas)
}

func clusterDeleteCase() deleteUIDCase {
	return deleteUIDCase{name: "cluster", suffix: clusterResourceSuffix,
		path:  "/v1/regions/us-texas-1/projects/demo/compute/clusters/object",
		write: http.MethodDelete, identity: map[string]string{"id": "object"}}
}

func uidDeleteCases() []deleteUIDCase {
	cases := []deleteUIDCase{clusterDeleteCase()}
	for _, c := range deleteUIDCases() {
		if c.write == http.MethodDelete {
			cases = append(cases, c)
		}
	}
	return cases
}

func TestADestroyChecksTheUIDAfterTheTokenWait(t *testing.T) {
	for _, c := range uidDeleteCases() {
		t.Run(c.name, func(t *testing.T) { c.replaceDuringEachToken(t, time.Second) })
	}
}

// A check that takes 20 seconds can outlive the DELETE's token. The DELETE then
// gets a new one, and an object replaced during that wait is left alone too.
func TestADestroyChecksTheUIDAgainAfterASlowCheck(t *testing.T) {
	for _, c := range uidDeleteCases() {
		t.Run(c.name, func(t *testing.T) {
			quick := c.replaceDuringEachToken(t, time.Second)
			if slow := c.replaceDuringEachToken(t, slowDeleteCheck); slow != quick+1 {
				t.Errorf("a slow destroy asked for %d tokens and a quick one for %d, want one more", slow, quick)
			}
		})
	}
}

// replaceDuringEachToken destroys the object once per token request, and
// replaces it while the platform answers that request. It returns how many
// tokens a destroy without a replacement asks for.
func (c deleteUIDCase) replaceDuringEachToken(t *testing.T, slow time.Duration) int {
	t.Helper()
	stopped, tokens, finished := 0, 0, false
	for swapAt := 1; !finished; swapAt++ {
		var api *tokenWaitAPI
		var run deleteRun
		synctest.Test(t, func(t *testing.T) {
			api = &tokenWaitAPI{swapAt: swapAt, slow: slow, deleteUIDAPI: &deleteUIDAPI{t: t, c: c, answer: always(http.StatusAccepted)}}
			api.read = api.view
			run = c.destroySignedIn(t, api.deleteUIDAPI, api.handler())
		})
		if api.reached {
			t.Errorf("replaced during token request %d: the DELETE reached the other object", swapAt)
		}
		if errs := diagnosticErrors(run.resp.Diagnostics); len(errs) != 0 || run.kept {
			t.Errorf("replaced during token request %d: errors %v, kept %v", swapAt, errs, run.kept)
		}
		if api.swapped && !api.accepted {
			stopped++
		}
		// The destroy needed fewer tokens, so every request was tried.
		tokens, finished = api.tokens, !api.swapped
	}
	if stopped < 2 {
		t.Errorf("only %d replacements came before the DELETE, want one per token", stopped)
	}
	return tokens
}

// The check's read must answer like any other read of the destroy, whichever
// read it is.
func TestAnAnswerToAnyReadOfADestroyDoesNotBlockIt(t *testing.T) {
	for _, c := range uidDeleteCases() {
		for _, status := range []int{http.StatusNotFound, http.StatusUnauthorized, http.StatusTooManyRequests,
			http.StatusInternalServerError, http.StatusServiceUnavailable} {
			t.Run(c.name+" "+strconv.Itoa(status), func(t *testing.T) {
				for at, used := 1, true; used; at++ {
					used = false
					var api *deleteUIDAPI
					var run deleteRun
					synctest.Test(t, func(t *testing.T) {
						reads := 0
						api = &deleteUIDAPI{t: t, c: c, read: heldUntilWritten(goneView), answer: always(http.StatusAccepted)}
						next := api.handler()
						run = c.destroySignedIn(t, api, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
							if writes, _ := api.counts(); req.Method == http.MethodGet && req.URL.Path == c.path && writes == 0 {
								reads++
								if reads == at || reads > at && status == http.StatusNotFound {
									used = true
									writeTestError(t, w, status, "this read is refused")
									return
								}
							}
							next.ServeHTTP(w, req)
						}))
					})
					writes, _ := api.counts()
					t.Logf("read %d: %d deletes, kept %v, errors %q", at, writes, run.kept, diagnosticErrors(run.resp.Diagnostics))
					if !used {
						continue
					}
					switch {
					case status == http.StatusNotFound && (writes != 0 || run.kept):
						t.Errorf("read %d answered 404: %d deletes, kept %v", at, writes, run.kept)
					case status != http.StatusNotFound && status != http.StatusInternalServerError && (writes != 1 || run.kept):
						t.Errorf("read %d answered %d once: %d deletes, kept %v", at, status, writes, run.kept)
					}
				}
			})
		}
	}
}

// A replacement between the check and the platform's own handling can't be
// prevented. The destroy has to say so, and running it again must end.
func TestADestroySaysWhenItsDeleteMayHaveReachedAnotherObject(t *testing.T) {
	for _, c := range uidDeleteCases() {
		for _, tc := range []struct {
			state  string
			errors bool
		}{{state: "deleting", errors: true}, {state: "active"}} {
			t.Run(c.name+" "+tc.state, func(t *testing.T) {
				after := heldUntilWritten(deleteView{uid: otherDeleteUID, state: tc.state})
				run := c.destroy(t, after, always(http.StatusAccepted))
				var said string
				for _, d := range run.resp.Diagnostics {
					said += d.Summary + ": " + d.Detail
				}
				if strings.Contains(said, "sent nothing to it") {
					t.Errorf("a DELETE was accepted, but the destroy says it sent nothing:\n%s", said)
				}
				if !strings.Contains(said, heldDeleteUID) || !strings.Contains(said, otherDeleteUID) {
					t.Errorf("the destroy must name both UIDs, got:\n%s", said)
				}
				if failed := len(diagnosticErrors(run.resp.Diagnostics)) != 0; failed != tc.errors || run.kept != tc.errors {
					t.Errorf("failed %v, kept %v, want both %v:\n%s", failed, run.kept, tc.errors, said)
				}
				server, schemas := deleteUIDServer(t, run.api.serve().URL, "3s")
				c.destroyThrough(t, run.api, server, schemas).checkLeftForAnother(t, 1)
			})
		}
	}
}
