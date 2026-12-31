package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	testMintSecret = "synthetic-client-secret"
	testMintToken  = "synthetic-access-token"
)

// mintAnswer answers one token request.
type mintAnswer func(*http.Request) (*http.Response, error)

func mintReply(status int, retryAfter, body string) mintAnswer {
	return func(req *http.Request) (*http.Response, error) {
		header := http.Header{"Content-Type": {"application/json"}}
		if retryAfter != "" {
			header.Set("Retry-After", retryAfter)
		}
		return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}

func mintRefusal(status int, retryAfter string) mintAnswer {
	return mintReply(status, retryAfter, fmt.Sprintf(`{"error":{"code":%d,"message":"fixture: no token"}}`, status))
}

func mintGood(lifetime int) mintAnswer {
	return mintReply(http.StatusOK, "", fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":%d}`, testMintToken, lifetime))
}

func mintError(err error) mintAnswer {
	return func(*http.Request) (*http.Response, error) { return nil, err }
}

func mintHang(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// mintHangsMidBody answers 200, then never finishes the body.
func mintHangsMidBody(req *http.Request) (*http.Response, error) {
	resp, err := mintGood(900)(req)
	resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"access_token":"`+testMintToken), readerFunc(func([]byte) (int, error) {
		<-req.Context().Done()
		return 0, req.Context().Err()
	})))
	return resp, err
}

func mintTruncated(req *http.Request) (*http.Response, error) {
	resp, err := mintGood(900)(req)
	resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"access_token":"`+testMintToken), readerFunc(func([]byte) (int, error) {
		return 0, io.ErrUnexpectedEOF
	})))
	return resp, err
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// mintScript answers each token request with the next answer, repeating the
// last, and any other request with an empty object.
type mintScript struct {
	mu      sync.Mutex
	answers []mintAnswer
	at      []time.Time
	bodies  []string
}

func (s *mintScript) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/auth/token") {
		return mintReply(http.StatusOK, "", `{}`)(req)
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.at, s.bodies = append(s.at, time.Now()), append(s.bodies, string(raw))
	answer := s.answers[min(len(s.at), len(s.answers))-1]
	s.mu.Unlock()
	return answer(req)
}

func (s *mintScript) client(t *testing.T) *k0rdent.ClientWithResponses {
	t.Helper()
	client, err := k0rdent.New("https://example.invalid", k0rdent.WithTransport(newRateLimitTransport(s)),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("sa", testMintSecret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func readWithToken(ctx context.Context, client *k0rdent.ClientWithResponses) error {
	resp, err := client.GetNetwork(ctx, "r", "p", "n")
	if err == nil {
		err = resp.Body.Close()
	}
	return err
}

// A token request changes nothing on the platform, so one that got no usable
// answer is sent again, as a GET is.
func TestATokenRequestWithoutAnAnswerIsSentAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		first mintAnswer
		wait  time.Duration
	}{
		"503":                      {first: mintRefusal(503, "")},
		"503 with Retry-After":     {first: mintRefusal(503, "7"), wait: 7 * time.Second},
		"502":                      {first: mintRefusal(502, "")},
		"504":                      {first: mintRefusal(504, "")},
		"connection closed":        {first: mintError(io.EOF)},
		"connection reset":         {first: mintError(syscall.ECONNRESET)},
		"no answer":                {first: mintHang, wait: mintAttemptTimeout},
		"no end to the body":       {first: mintHangsMidBody, wait: mintAttemptTimeout},
		"truncated body":           {first: mintTruncated},
		"body cut at a chunk":      {first: mintReply(200, "", `{"access_token":"`+testMintToken)},
		"a gateway's HTML":         {first: mintReply(200, "", `<html>Bad gateway</html>`)},
		"empty body":               {first: mintReply(200, "", ``)},
		"timeout below the client": {first: mintError(timeoutError{})},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				script := &mintScript{answers: []mintAnswer{tc.first, mintGood(900)}}
				ctx, cancel := context.WithTimeout(tflogtest.RootLogger(t.Context(), &log), time.Hour)
				defer cancel()
				if err := readWithToken(ctx, script.client(t)); err != nil {
					t.Fatalf("one bad answer to the token request failed the read: %v", err)
				}
				if len(script.at) != 2 || script.bodies[0] != script.bodies[1] {
					t.Fatalf("%d token requests, want the same one twice", len(script.at))
				}
				if got := script.at[1].Sub(script.at[0]); got < tc.wait || got > tc.wait+time.Second {
					t.Errorf("sent again after %s, want %s and at most a second of jitter", got, tc.wait)
				}
				if !strings.Contains(log.String(), "waiting before retrying") {
					t.Error("the wait wasn't logged")
				}
				assertNoMintCredential(t, "log", log.String())
			})
		})
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "TLS handshake timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func assertNoMintCredential(t *testing.T, what, text string) {
	t.Helper()
	for _, secret := range []string{testMintSecret, testMintToken} {
		if strings.Contains(text, secret) {
			t.Errorf("the %s contains the credential %q:\n%s", what, secret, text)
		}
	}
}

// A refused credential stays refused, and an answer the client can read but
// not use won't change, so neither is asked for twice.
func TestARefusedTokenRequestIsSentOnce(t *testing.T) {
	for name, answer := range map[string]mintAnswer{
		"400": mintRefusal(400, "1"), "401": mintRefusal(401, "1"), "403": mintRefusal(403, "1"), "500": mintRefusal(500, "1"),
		"no token":           mintReply(200, "", `{"token_type":"Bearer","expires_in":900}`),
		"connection refused": mintError(syscall.ECONNREFUSED),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				script := &mintScript{answers: []mintAnswer{answer}}
				err := readWithToken(t.Context(), script.client(t))
				if !errors.Is(err, k0rdent.ErrTokenMint) || len(script.at) != 1 {
					t.Errorf("%d token requests, error %v, want one and the mint error", len(script.at), err)
				}
			})
		})
	}
}

// Retries of a token request end with the retry budget or the operation's
// deadline, and the operations waiting on it share them.
func TestTokenRequestRetriesAreBounded(t *testing.T) {
	const waiting = 20
	for name, tc := range map[string]struct {
		answers  []mintAnswer
		deadline time.Duration
		mints    int
		wantErr  string
	}{
		"one blip":             {answers: []mintAnswer{mintRefusal(503, ""), mintGood(900)}, deadline: time.Hour, mints: 2},
		"503 for good":         {answers: []mintAnswer{mintRefusal(503, "")}, deadline: time.Hour, mints: 7, wantErr: "no token"},
		"dropped for good":     {answers: []mintAnswer{mintError(io.ErrUnexpectedEOF)}, deadline: time.Hour, mints: 7, wantErr: "unexpected EOF"},
		"truncated for good":   {answers: []mintAnswer{mintTruncated}, deadline: time.Hour, mints: 7, wantErr: "could not read the token response: unexpected EOF"},
		"HTML for good":        {answers: []mintAnswer{mintReply(200, "", "<html>"+testMintToken)}, deadline: time.Hour, mints: 7, wantErr: "invalid JSON at byte offset"},
		"no answer for good":   {answers: []mintAnswer{mintHang}, deadline: time.Hour, mints: 7, wantErr: "didn't answer within 30s"},
		"wait past deadline":   {answers: []mintAnswer{mintRefusal(503, "45")}, deadline: 10 * time.Second, mints: 1, wantErr: "asked for a wait of 45s, longer than the 10s left"},
		"no answer and expiry": {answers: []mintAnswer{mintHang}, deadline: 10 * time.Second, mints: 1, wantErr: "deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				script := &mintScript{answers: tc.answers}
				client := script.client(t)
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				start := time.Now()
				errs := make([]error, waiting)
				var wg sync.WaitGroup
				for i := range waiting {
					wg.Go(func() { errs[i] = readWithToken(ctx, client) })
				}
				wg.Wait()
				if len(script.at) != tc.mints {
					t.Errorf("%d operations sent %d token requests in %s, want %d", waiting, len(script.at), time.Since(start), tc.mints)
				}
				for _, err := range errs {
					if tc.wantErr == "" && err == nil {
						continue
					}
					if err == nil || tc.wantErr == "" || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("error %v, want %q", err, tc.wantErr)
					}
					assertNoMintCredential(t, "error", err.Error())
				}
			})
		})
	}
}

// renewalPlatform is a slowPlatform whose tokens live a second. Once an
// object was created, its token requests take the next failure.
type renewalPlatform struct {
	*slowPlatform
	mu       sync.Mutex
	failures []mintAnswer
	forever  bool
	failed   int
	// slowActive makes a read that shows the object active outlast the token,
	// so the create's final read needs a new one.
	slowActive, active bool
}

func (p *renewalPlatform) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/auth/token") {
		rec := httptest.NewRecorder()
		p.handler().ServeHTTP(rec, req)
		if p.slowActive && req.Method == http.MethodGet && strings.Contains(rec.Body.String(), `"state":"active"`) {
			<-time.After(2 * time.Second)
			p.mu.Lock()
			p.active = true
			p.mu.Unlock()
		}
		return rec.Result(), nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sent(http.MethodPost, "") == 0 || len(p.failures) == 0 || p.slowActive && !p.active {
		return mintGood(1)(req)
	}
	answer := p.failures[0]
	if !p.forever {
		p.failures = p.failures[1:]
		if len(p.failures) == 0 {
			p.settle()
		}
	}
	p.failed++
	return answer(req)
}

func (p *renewalPlatform) run(t *testing.T, kind, suffix string, extra map[string]tftypes.Value) *protocolRun {
	t.Helper()
	client, err := k0rdent.New("https://example.invalid", k0rdent.WithTransport(newRateLimitTransport(p)),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("sa", testMintSecret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	k := pendingKinds()[kind]
	set := k.plan(t, k.build(&Meta{}))
	for name, v := range extra {
		set[name] = v
	}
	return newProtocolRunWithProvider(t, "https://example.invalid", suffix, set, map[string]string{"create": "1h"},
		inProcessGroupProvider{aiProvider: &aiProvider{}, meta: &Meta{Client: client, Endpoint: "https://example.invalid",
			Region: "test", Project: "test", Wait: waitConfig{Interval: time.Second, Timeout: time.Hour}}})
}

// A long create renews its token while it waits. A blip in that renewal used
// to fail the create, taint a healthy object and plan its replacement.
func TestACreateOutlastsAFailedTokenRenewal(t *testing.T) {
	for kind := range hardwareKinds {
		for name, blip := range map[string]mintAnswer{
			"503": mintRefusal(503, "1"), "502": mintRefusal(502, ""), "504": mintRefusal(504, ""),
			"dropped": mintError(io.EOF), "no answer": mintHang, "truncated": mintTruncated,
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p := &renewalPlatform{slowPlatform: hardwarePlatform(t, kind), failures: []mintAnswer{blip}}
					run := p.run(t, kind, hardwareKinds[kind].suffix, nil)
					null := tftypes.NewValue(run.obj, nil)
					got := run.apply(t.Context(), null, run.plan(null, nil))
					if errs := diagnosticErrors(got.diags); len(errs) > 0 || p.failed != 1 {
						t.Fatalf("%d failed renewals, want 1 and no error: %v", p.failed, errs)
					}
					if state := stateOf(t, got.state); state != "active" {
						t.Errorf("state %q, want active", state)
					}
				})
			})
		}
	}
}

// When no token can be had, the accepted object may be healthy, so the error
// that taints its row has to say so and how to keep it.
func TestACreateThatLosesItsTokenSaysHowToKeepTheObject(t *testing.T) {
	suffixes := map[string]string{
		"cluster": clusterResourceSuffix, "instance group": instanceGroupResourceSuffix, "file store": fileStoreResourceSuffix,
		"network": networkResourceSuffix, "subnet": subnetResourceSuffix, "security group": securityGroupResourceSuffix,
		"VPC peering": vpcPeeringResourceSuffix, "VPC security group binding": vpcSecurityGroupsResourceSuffix,
	}
	for kind, suffix := range suffixes {
		for name, tc := range map[string]struct {
			answer    mintAnswer
			finalRead bool
		}{
			"refused": {answer: mintRefusal(401, "")}, "unavailable": {answer: mintRefusal(503, "")},
			"unavailable at the final read": {answer: mintRefusal(503, ""), finalRead: true},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					k := pendingKinds()[kind]
					p := &renewalPlatform{failures: []mintAnswer{tc.answer}, forever: true, slowActive: tc.finalRead,
						slowPlatform: &slowPlatform{t: t, id: idOf(t, k), body: k.body}}
					if tc.finalRead {
						p.createState = "active"
					}
					run := p.run(t, kind, suffix, nil)
					null := tftypes.NewValue(run.obj, nil)
					got := run.apply(t.Context(), null, run.plan(null, nil))
					errs := diagnosticErrors(got.diags)
					if len(errs) != 1 || got.state.IsNull() {
						t.Fatalf("state null %v, errors %q, want the row and one error", got.state.IsNull(), errs)
					}
					containsAll(t, "the create's error", errs[0], "fixture: no token", "marks it tainted",
						"Nothing was cancelled or deleted", "terraform untaint '<address>'\n    terraform apply")
					assertNoMintCredential(t, "error", errs[0])
				})
			})
		}
	}
}

func idOf(t *testing.T, k pendingKind) string {
	t.Helper()
	id, ok := k.body["id"].(string)
	if !ok {
		t.Fatal("the fixture has no id")
	}
	return id
}

// With `keep`, a cluster that lost its token stays untainted, as for any
// other read that failed after the create.
func TestAKeptClusterCreateThatLosesItsTokenStaysUntainted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &renewalPlatform{slowPlatform: hardwarePlatform(t, "cluster"), failures: []mintAnswer{mintRefusal(503, "")}, forever: true}
		run := p.run(t, "cluster", clusterResourceSuffix, map[string]tftypes.Value{onCreateTimeoutAttribute: str(createTimeoutKeeps)})
		null := tftypes.NewValue(run.obj, nil)
		got := run.apply(t.Context(), null, run.plan(null, nil))
		if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
			t.Fatalf("errors %q, state null %v, want the row kept with a warning", errs, got.state.IsNull())
		}
		if !slices.ContainsFunc(got.diags, func(d *tfprotov6.Diagnostic) bool { return strings.Contains(d.Detail, "fixture: no token") }) {
			t.Error("no warning carries the token failure")
		}
	})
}
