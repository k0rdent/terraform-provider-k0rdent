package acceptance

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const readOutageCase = "K0RDENT_TEST_READ_OUTAGE_CASE"

// outageRun answers a run's requests in process. A status of 0 drops the
// connection, and -1 drops it in the middle of the body.
func outageRun(t *testing.T, status func(*http.Request) int) *pipelineRun {
	t.Helper()
	client := &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
		code, body := status(r), io.Reader(strings.NewReader(`{"uid":"one","state":"active"}`))
		switch code {
		case 0:
			return nil, errors.New("connection reset by peer")
		case -1:
			code, body = http.StatusOK, io.MultiReader(strings.NewReader(`{"uid":`), brokenBody{})
		}
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(body), Request: r}, nil
	})}
	return &pipelineRun{client: client, cliRun: &cliRun{t: t}, name: "one", path: clusterCollection + "/one",
		mintToken: func(context.Context) (string, error) { return "stand-in", nil },
		recorder:  &pipelineRecorder{endpoint: "http://outage.invalid"}, owned: map[string]bool{"one": true}}
}

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestPipelineReadsRideOutAnOutage(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"429": 429, "502": 502, "503": 503, "504": 504, "dropped": 0, "dropped-in-the-body": -1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reads := 0
			p := outageRun(t, func(*http.Request) int {
				if reads++; reads <= 3 {
					return status
				}
				return http.StatusOK
			})
			if row := p.wait("active"); row.UID != "one" || reads != 4 {
				t.Fatalf("the wait ended on %+v after %d reads, want UID one after 4", row, reads)
			}
		})
	}
	t.Run("token", func(t *testing.T) {
		t.Parallel()
		p, mints := outageRun(t, func(*http.Request) int { return http.StatusOK }), 0
		p.mintToken = func(context.Context) (string, error) {
			if mints++; mints == 1 {
				return "", &unexpectedAnswer{request: "the token request", status: http.StatusServiceUnavailable}
			}
			return "stand-in", nil
		}
		if p.wait("active"); mints != 2 {
			t.Fatalf("minted %d times, want 2", mints)
		}
	})
}

// TestPipelineReadsLastAsLongAsAnOperation checks that cluster reads can
// recover from an outage up to the operation deadline. The same deadline
// applies to tag changes because the platform can report them late.
func TestPipelineReadsLastAsLongAsAnOperation(t *testing.T) {
	t.Parallel()
	const away = 10 * time.Minute
	tags := map[string]string{createTokenKey: "set"}
	for name, tc := range map[string]struct {
		sets bool
		use  func(*pipelineRun)
	}{
		"observe":                {false, func(p *pipelineRun) { p.observe() }},
		"wait":                   {false, func(p *pipelineRun) { p.wait("active") }},
		"tags":                   {true, func(p *pipelineRun) { (&sharedCluster{pipelineRun: p, uid: "one"}).setTags(tags) }},
		"tags of an old cluster": {true, func(p *pipelineRun) { p.replaceTags("one", tags, landscapePause) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				var gone time.Time // when the platform went away
				if !tc.sets {
					gone = began
				}
				p := outageRun(t, nil)
				p.client = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
					code, row := http.StatusOK, pipelineCluster{UID: "one", State: "active"}
					switch {
					case r.Method == http.MethodPatch:
						gone = time.Now()
					case gone.IsZero():
					case time.Since(gone) < away/2:
						code = http.StatusServiceUnavailable
					case time.Since(gone) >= away:
						row.Tags = tags
					case !tc.sets:
						row.State = "creating"
					}
					return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(mustJSON(t, row))), Request: r}, nil
				})}
				tc.use(p)
				if took := time.Since(began); took < away/2 {
					t.Errorf("it ended after %s, want at least %s", took, away/2)
				}
			})
		})
	}
}

// TestPipelineReadOutlastsAHangingRequest checks that the client retries a read
// after a stalled request times out.
func TestPipelineReadOutlastsAHangingRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p, mints := outageRun(t, func(*http.Request) int { return http.StatusOK }), 0
		p.mintToken = func(ctx context.Context) (string, error) {
			if mints++; mints == 1 {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "stand-in", nil
		}
		if p.observe(); mints != 2 {
			t.Errorf("minted %d times, want 2", mints)
		}
	})
}

// Each of these ends its test, so it runs in a child process.
func TestPipelineRequestsStopOnALastingFailure(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		method string
		status int
		sent   int
		says   string
	}{
		"lasting-503":       {http.MethodGet, 503, readOutageLimit, "the outage outlasted 24 reads in a row, the last: GET"},
		"lasting-drop":      {http.MethodGet, 0, readOutageLimit, "connection reset by peer"},
		"read-500":          {http.MethodGet, 500, 1, "answered HTTP 500"},
		"read-403":          {http.MethodGet, 403, 1, "answered HTTP 403"},
		"create-503":        {http.MethodPost, 503, 1, "answered HTTP 503"},
		"create-429":        {http.MethodPost, 429, 1, "answered HTTP 429"},
		"delete-502":        {http.MethodDelete, 502, 1, "answered HTTP 502"},
		"delete-dropped":    {http.MethodDelete, 0, 1, "connection reset by peer"},
		"patch-drop-answer": {http.MethodPatch, -1, 1, "unexpected EOF"},
	}
	if name := os.Getenv(readOutageCase); name != "" {
		tc, sent := cases[name], 0
		p := outageRun(t, func(*http.Request) int {
			sent++
			t.Logf("request %d sent", sent)
			return tc.status
		})
		p.api(t.Context(), tc.method, p.path, nil, http.StatusOK)
		return
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := failedChild(t, "TestPipelineRequestsStopOnALastingFailure", readOutageCase+"="+name)
			if !strings.Contains(out, tc.says) {
				t.Errorf("the failure doesn't say %q:\n%s", tc.says, out)
			}
			if !strings.Contains(out, "request "+strconv.Itoa(tc.sent)+" sent") || strings.Contains(out, "request "+strconv.Itoa(tc.sent+1)+" sent") {
				t.Errorf("want exactly %d requests:\n%s", tc.sent, out)
			}
		})
	}
}

// The blocker's own wait reads through capacityAPI, not through a pipelineRun.
func TestCapacityBlockerRidesOutAnOutage(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		failed  int
		wantErr string
	}{
		"short":   {failed: 3},
		"lasting": {failed: 1000, wantErr: "the outage outlasted 24 reads in a row"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reads, posts, logged := 0, 0, 0
			p := outageRun(t, func(r *http.Request) int {
				if r.Method == http.MethodPost {
					posts++
					return http.StatusCreated
				}
				if reads++; reads <= tc.failed {
					return http.StatusBadGateway
				}
				return http.StatusOK
			})
			b := &capacityBlocker{name: "one", path: p.path, window: time.Hour, pause: time.Second, now: time.Now,
				sleep: func(time.Duration) {}, logf: func(string, ...any) { logged++ },
				api: capacityAPI{endpoint: p.recorder.endpoint, client: p.client, token: p.mintToken, now: time.Now}}
			err := b.create(t.Context(), map[string]any{"id": "one"})
			if tc.wantErr == "" && (err != nil || logged != tc.failed) {
				t.Fatalf("create ended with %v after %d logged reads, want success after %d", err, logged, tc.failed)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("create ended with %v, want %q", err, tc.wantErr)
			}
			if posts != 1 {
				t.Errorf("sent %d creates, want 1", posts)
			}
		})
	}
}

// TestReadsRideOutAForbiddenWithoutAReason covers the pipeline's reads and the
// capacity blocker's. The platform can answer 403 with no reason for a few
// seconds, and the provider's own waits allow that for a minute.
func TestReadsRideOutAForbiddenWithoutAReason(t *testing.T) {
	t.Parallel()
	const bare, reason = `{"error":{"code":403,"message":"forbidden"}}`, `{"error":{"code":403,"reason":"PERMISSION_DENIED","message":"forbidden"}}`
	for name, tc := range map[string]struct {
		body    string
		lasts   time.Duration
		between bool // a 503 comes in the middle, so no 403s are in a row for a minute
		rides   bool
	}{
		"short":             {body: bare, lasts: 50 * time.Second, rides: true},
		"no body":           {lasts: 50 * time.Second, rides: true},
		"too long":          {body: bare, lasts: 2 * time.Minute},
		"broken by a 503":   {body: bare, lasts: 90 * time.Second, between: true, rides: true},
		"with a reason":     {body: reason, lasts: time.Second},
		"with another text": {body: `{"error":{"code":403,"message":"the project is closed"}}`, lasts: time.Second},
	} {
		for reader, read := range forbiddenReaders() {
			t.Run(name+"/"+reader, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					began := time.Now()
					broke := false
					p := outageRun(t, nil)
					p.client = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
						code, body := http.StatusForbidden, tc.body
						switch past := time.Since(began); {
						case past >= tc.lasts:
							code, body = http.StatusOK, `{"uid":"one","state":"active"}`
						case tc.between && !broke && past >= tc.lasts/2:
							broke, code = true, http.StatusServiceUnavailable
						}
						return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
					})}
					err := read(t, p)
					if (err == nil) != tc.rides {
						t.Fatalf("the read ended after %s with %v, want an answer: %t", time.Since(began), err, tc.rides)
					}
					if took := time.Since(began); !tc.rides && tc.body != bare && took != 0 {
						t.Errorf("an explained 403 was read again for %s", took)
					}
					if err != nil && !strings.Contains(err.Error(), "answered HTTP 403") {
						t.Errorf("the failure is %v", err)
					}
				})
			})
		}
	}
}

func forbiddenReaders() map[string]func(*testing.T, *pipelineRun) error {
	return map[string]func(*testing.T, *pipelineRun) error{
		"until a deadline": func(t *testing.T, p *pipelineRun) error {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
			defer cancel()
			_, err := p.readUntilDeadline(ctx)
			return err
		},
		"one read": func(t *testing.T, p *pipelineRun) error {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
			defer cancel()
			outage := readOutage{sleep: func(time.Duration) { <-time.After(5 * time.Second) }}
			for {
				_, _, err := p.send(ctx, http.MethodGet, p.path, nil, []int{http.StatusOK})
				if err == nil {
					return nil
				}
				if stop := outage.ride(ctx, "GET "+p.path, err); stop != nil {
					return stop
				}
			}
		},
		"capacity blocker": func(t *testing.T, p *pipelineRun) error {
			t.Helper()
			b := &capacityBlocker{name: "one", path: p.path, window: time.Hour, pause: time.Second, now: time.Now,
				sleep: func(time.Duration) { <-time.After(5 * time.Second) }, logf: t.Logf,
				api: capacityAPI{endpoint: p.recorder.endpoint, client: p.client, token: p.mintToken, now: time.Now}}
			outage := readOutage{logf: b.logf, sleep: b.sleep}
			for {
				_, err := b.read(t.Context(), time.Now().Add(time.Hour))
				if err == nil {
					return nil
				}
				if stop := outage.ride(t.Context(), "GET "+b.path, err); stop != nil {
					return stop
				}
			}
		},
	}
}
