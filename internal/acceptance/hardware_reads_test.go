package acceptance

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const deletionFixturePath = "/v1/regions/east/projects/demo/compute/clusters/up-walkthrough"

// Keep both the credential exchange and the cluster reads on the virtual clock.
func harnessReplies(t *testing.T, throttle bool, reply func(*http.Request) int) *int {
	t.Helper()
	t.Setenv("K0RDENT_CLIENT_ID", "fixture")
	t.Setenv("K0RDENT_CLIENT_SECRET", "fixture")
	t.Setenv("K0RDENT_API_KEY", "")
	oldClient, oldToken := harnessHTTP, realToken
	realToken.value = ""
	t.Cleanup(func() { harnessHTTP, realToken = oldClient, oldToken })
	mints := 0
	harnessHTTP = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/regions/global/auth/token" {
			mints++
			if throttle && mints == 1 {
				if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) != 3*time.Minute {
					t.Errorf("mint budget = %s, want three minutes", time.Until(deadline))
				}
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
			} else {
				if _, err := w.WriteString(`{"access_token":"fixture","token_type":"Bearer","expires_in":900}`); err != nil {
					return nil, err
				}
			}
			return w.Result(), nil
		}
		switch code := reply(r); code {
		case 0:
			return nil, errors.New("connection reset")
		case -1:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(brokenBody{})}, nil
		case http.StatusNotFound:
			answerCluster(t, w, "", "")
			return w.Result(), nil
		default:
			w.WriteHeader(code)
			if _, err := w.WriteString(capacityOwned("active", "")); err != nil {
				return nil, err
			}
			return w.Result(), nil
		}
	})}
	return &mints
}

func TestHarnessTokenLimit(t *testing.T) {
	t.Setenv("K0RDENT_ENDPOINT", "https://fixture.invalid")
	for _, call := range []string{"observe", "tags", "blocker", "absent", "upgrade"} {
		t.Run(call, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				mints := harnessReplies(t, true, func(*http.Request) int {
					if call == "upgrade" || call == "absent" {
						return http.StatusNotFound
					}
					return http.StatusOK
				})
				p := &pipelineRun{cliRun: &cliRun{t: t}, mintToken: mintRealTokenContext, path: standInPath, recorder: &pipelineRecorder{endpoint: endpoint}}
				b := &capacityBlocker{token: standInToken, path: standInPath, window: time.Hour, now: time.Now,
					api: capacityAPI{endpoint: endpoint, client: harnessHTTP, token: mintRealTokenContext, now: time.Now}}
				switch call {
				case "observe":
					p.observe()
				case "tags":
					(&sharedCluster{pipelineRun: p}).setTags(map[string]string{createTokenKey: standInToken})
				case "blocker":
					if err := b.create(t.Context(), nil); err != nil {
						t.Fatal(err)
					}
				case "absent":
					b.requireAbsent(t)
				case "upgrade":
					if got, _ := waitForUpgradeDeletion(t, deletionFixturePath); got != http.StatusNotFound {
						t.Errorf("got %d", got)
					}
				}
				if *mints != 2 || time.Since(start) != time.Minute {
					t.Errorf("got %d mints in %s, want a second mint after one minute", *mints, time.Since(start))
				}
			})
		})
	}
}

// A 403 without a reason doesn't end the wait for a deletion until it has
// lasted a minute.
func TestUpgradeDeletionRidesOutAForbiddenWithoutAReason(t *testing.T) {
	t.Setenv("K0RDENT_ENDPOINT", "https://fixture.invalid")
	for lasts, want := range map[time.Duration]int{50 * time.Second: http.StatusNotFound, 2 * time.Minute: http.StatusForbidden} {
		t.Run(lasts.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harnessReplies(t, false, func(*http.Request) int { return http.StatusNotFound })
				began, replies := time.Now(), harnessHTTP.Transport
				harnessHTTP = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/auth/token") || time.Since(began) >= lasts {
						return replies.RoundTrip(r)
					}
					<-time.After(5 * time.Second) // The pause between two reads of a real platform.
					return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
				})}
				if got, _ := waitForUpgradeDeletion(t, deletionFixturePath); got != want {
					t.Errorf("got %d after %s, want %d", got, time.Since(began), want)
				}
			})
		})
	}
}

func TestUpgradeDeletionOutages(t *testing.T) {
	t.Setenv("K0RDENT_ENDPOINT", "https://fixture.invalid")
	for _, code := range []int{0, -1, 500, 503, 401, 403} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reads := 0
				mints := harnessReplies(t, false, func(*http.Request) int {
					reads++
					switch reads {
					case readOutageLimit:
						return http.StatusOK
					case 2 * readOutageLimit:
						return http.StatusNotFound
					default:
						return code
					}
				})
				got, _ := waitForUpgradeDeletion(t, deletionFixturePath)
				want, calls := http.StatusNotFound, 2*readOutageLimit
				switch code {
				case http.StatusUnauthorized:
					want, calls = code, 2
				case http.StatusForbidden:
					want, calls = code, 1
				}
				if got != want || reads != calls || code == http.StatusUnauthorized && *mints != 2 {
					t.Fatalf("got %d after %d reads and %d mints, want %d after %d reads", got, reads, *mints, want, calls)
				}
			})
		})
	}
}

func TestUpgradeDeletionOutageLimit(t *testing.T) {
	t.Setenv("K0RDENT_ENDPOINT", "https://fixture.invalid")
	const child = "TEST_UPGRADE_DELETION_OUTAGE"
	if os.Getenv(child) == "1" {
		synctest.Test(t, func(t *testing.T) {
			harnessReplies(t, false, func(*http.Request) int {
				t.Log("deletion read sent")
				return http.StatusBadGateway
			})
			waitForUpgradeDeletion(t, deletionFixturePath)
		})
		return
	}
	out := failedChild(t, "TestUpgradeDeletionOutageLimit", child+"=1")
	if strings.Count(out, "deletion read sent") != readOutageLimit || !strings.Contains(out, "reads in a row") {
		t.Fatalf("did not stop on the outage limit:\n%s", out)
	}
}
