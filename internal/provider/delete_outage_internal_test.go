package provider

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// outagePlatform holds one active object and answers DELETE, and GET if reads
// is set, with status while down reports an outage.
type outagePlatform struct {
	t      *testing.T
	status int
	reads  bool
	// down gets the time since the first DELETE.
	down func(since time.Duration) bool
	// refuses answers the DELETE at that time with a 409 that clears.
	refuses func(since time.Duration) bool
	// readsDown fails every GET at that time.
	readsDown func(since time.Duration) bool
	// early fails the reads before the first DELETE for that long.
	early time.Duration
	// takes makes the first DELETE work although its answer is lost.
	takes bool
	// swapped gives the ID to another object from that time on.
	swapped time.Duration

	deletes []time.Time
	gets    int
	started time.Time
	taken   time.Time
	// retryAfter is the header on each answer that the outage gives.
	retryAfter string
	// webhook lists the object as a webhook subscription.
	webhook bool
	// freed counts the deletes this run recorded for a create that needs the room.
	freed int
	// busy is how many deletes get a 503 before the outage's own status.
	busy int
}

func (p *outagePlatform) RoundTrip(req *http.Request) (*http.Response, error) {
	reply := httptest.NewRecorder()
	withProjectHostingRegion(http.HandlerFunc(p.serve)).ServeHTTP(reply, req)
	return reply.Result(), nil
}

func (p *outagePlatform) serve(w http.ResponseWriter, r *http.Request) {
	isDelete := r.Method == http.MethodDelete
	if isDelete {
		p.deletes = append(p.deletes, time.Now())
	} else {
		p.gets++
	}
	var since time.Duration
	if len(p.deletes) > 0 {
		since = time.Since(p.deletes[0])
	}
	w.Header().Set("Content-Type", "application/json")
	outage := func() {
		if p.retryAfter != "" {
			w.Header().Set("Retry-After", p.retryAfter)
		}
		if len(p.deletes) <= p.busy {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(p.status)
	}
	switch {
	case !isDelete && len(p.deletes) == 0 && time.Since(p.started) < p.early:
		outage()
	case !isDelete && len(p.deletes) > 0 && p.readsDown != nil && p.readsDown(since):
		outage()
	case len(p.deletes) > 0 && (isDelete || p.reads) && p.down(since):
		if p.takes && p.taken.IsZero() {
			p.taken = time.Now()
		}
		outage()
	case isDelete && p.refuses != nil && p.refuses(since):
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusConflict)
		_, _ = fmt.Fprint(w, conflictV14(conflictInUse))
	case isDelete:
		p.taken = time.Now()
		w.WriteHeader(http.StatusNoContent)
	case p.webhook && !p.taken.IsZero():
		_, _ = fmt.Fprint(w, `{"subscriptions":[]}`)
	case p.webhook:
		_, _ = fmt.Fprintf(w, `{"subscriptions":[{"id":%q,"is_active":true}]}`, testSubscriptionID)
	case !p.taken.IsZero():
		writeTestError(p.t, w, http.StatusNotFound, "fixture: gone")
	default:
		uid := identityHeld
		if p.swapped > 0 && since >= p.swapped {
			uid = identityOther
		}
		_, _ = fmt.Fprintf(w, `{"id":"x1","uid":%q,"state":"active"}`, uid)
	}
}

var outageKinds = map[string]func(*Meta) resource.Resource{
	"cluster":        func(m *Meta) resource.Resource { return withMeta(&clusterResource{}, m) },
	"instance group": func(m *Meta) resource.Resource { return withMeta(&instanceGroupResource{}, m) },
}

// destroy runs the whole delete, interrupted after stop if that's set.
func (p *outagePlatform) destroy(t *testing.T, build func(*Meta) resource.Resource, timeout, stop time.Duration) diag.Diagnostics {
	t.Helper()
	return p.destroyWith(t, build, waitConfig{Timeout: timeout, Interval: DefaultPollInterval}, stop)
}

func (p *outagePlatform) destroyWith(t *testing.T, build func(*Meta) resource.Resource, wait waitConfig, stop time.Duration) diag.Diagnostics {
	t.Helper()
	p.t, p.started = t, time.Now()
	client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(noWaitRetry(p)))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Endpoint: "https://example.test", Region: "test", Project: "test",
		Wait: wait}
	res := build(meta)
	id := "x1"
	if p.webhook {
		id = testSubscriptionID
	}
	raw, s := testValue(t, res, map[string]tftypes.Value{"id": str(id)})
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if stop > 0 {
		time.AfterFunc(stop, cancel)
	}
	res.Delete(ctx, heldDelete(t, st, identityHeld), &resp)
	p.freed = len(meta.freed.recent())
	return resp.Diagnostics
}

func outageUntil(end time.Duration) func(time.Duration) bool {
	return func(since time.Duration) bool { return since < end }
}

func eachOutageKind(t *testing.T, run func(t *testing.T, kind string, build func(*Meta) resource.Resource)) {
	t.Helper()
	for kind, build := range outageKinds {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { run(t, kind, build) })
		})
	}
}

func TestADestroyOutlastsAnOutage(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		for _, reads := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d, reads too %t", status, reads), func(t *testing.T) {
				t.Parallel()
				eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
					p := &outagePlatform{status: status, reads: reads, down: outageUntil(8 * time.Minute)}
					if diags := p.destroy(t, build, time.Hour, 0); diags.HasError() || p.taken.IsZero() {
						t.Fatalf("%d deletes, taken at %s: %s", len(p.deletes), p.taken, diagText(diags))
					}
					if p.freed != 1 {
						t.Errorf("%d deletes recorded freed capacity %d times, want once", len(p.deletes), p.freed)
					}
					var longest time.Duration
					for i, at := range p.deletes[1:] {
						longest = max(longest, at.Sub(p.deletes[i]))
					}
					if !reads && (longest < longestOutagePause || longest > longestOutagePause*6/5+time.Second) {
						t.Errorf("the longest pause was %s, want about %s", longest, longestOutagePause)
					}
				})
			})
		}
	}
}

// A delete that always fails ends after ten minutes, or at its timeout if that's
// sooner.
func TestADestroyGivesUpOnALastingOutage(t *testing.T) {
	t.Parallel()
	for _, timeout := range []time.Duration{2 * time.Minute, 4 * time.Hour} {
		t.Run(timeout.String(), func(t *testing.T) {
			t.Parallel()
			eachOutageKind(t, func(t *testing.T, kind string, build func(*Meta) resource.Resource) {
				p := &outagePlatform{status: http.StatusBadGateway, down: func(time.Duration) bool { return true }}
				started := time.Now()
				text := diagText(p.destroy(t, build, timeout, 0))
				limit := min(timeout, longestOutage)
				if took := time.Since(started); took > limit || took < limit*9/10 {
					t.Errorf("gave up after %s, want just under %s", took, limit)
				}
				for _, want := range []string{
					fmt.Sprintf("The delete was sent %d times, and the last answer was `502 Bad Gateway`", len(p.deletes)),
					"The next run checks the " + kind + " first and goes on from there.", wantDeleteRetryAdvice,
				} {
					if !strings.Contains(text, want) {
						t.Errorf("the error doesn't say %q:\n%s", want, text)
					}
				}
			})
		})
	}
}

// Two outages of eight minutes with a refusal in between are not one of sixteen.
func TestAnotherAnswerStartsTheOutageAgain(t *testing.T) {
	t.Parallel()
	eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
		var refused time.Duration
		p := &outagePlatform{status: http.StatusBadGateway}
		p.down = func(since time.Duration) bool {
			return since < 8*time.Minute || refused > 0 && since > refused && since < refused+8*time.Minute
		}
		p.refuses = func(since time.Duration) bool {
			first := refused == 0
			if first {
				refused = since
			}
			return first
		}
		diags := p.destroy(t, build, time.Hour, 0)
		if diags.HasError() || p.taken.IsZero() || p.taken.Sub(p.deletes[0]) < 16*time.Minute {
			t.Errorf("%d deletes, refused after %s, taken at %s: %s", len(p.deletes), refused, p.taken, diagText(diags))
		}
	})
}

// The platform took the delete, and then nothing could be read for a while.
func TestADestroyOutlastsAnOutageAfterItsDeleteWasTaken(t *testing.T) {
	t.Parallel()
	eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
		p := &outagePlatform{status: http.StatusServiceUnavailable, reads: true}
		p.down = func(since time.Duration) bool { return !p.taken.IsZero() && since < 8*time.Minute }
		started := time.Now()
		diags := p.destroy(t, build, time.Hour, 0)
		if diags.HasError() || len(p.deletes) != 1 || time.Since(started) < 8*time.Minute {
			t.Errorf("%d deletes in %s: %s", len(p.deletes), time.Since(started), diagText(diags))
		}
	})
}

func TestAnOutagePauseEndsWithTheRunOrTheObject(t *testing.T) {
	t.Parallel()
	const at = 3 * time.Minute
	forever := func(time.Duration) bool { return true }
	t.Run("interrupt", func(t *testing.T) {
		t.Parallel()
		eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
			p := &outagePlatform{status: http.StatusBadGateway, down: forever}
			started := time.Now()
			diags := p.destroy(t, build, time.Hour, at)
			if took := time.Since(started); !diags.HasError() || took != at {
				t.Errorf("ended after %s, want %s: %s", took, at, diagText(diags))
			}
		})
	})
	t.Run("another object", func(t *testing.T) {
		t.Parallel()
		eachOutageKind(t, func(t *testing.T, kind string, build func(*Meta) resource.Resource) {
			p := &outagePlatform{status: http.StatusBadGateway, down: forever, swapped: at}
			text := diagText(p.destroy(t, build, time.Hour, 0))
			if last := p.deletes[len(p.deletes)-1].Sub(p.deletes[0]); last >= at || !strings.Contains(text, "is another "+kind+" now") {
				t.Errorf("the last delete went out after %s, the object was replaced after %s: %s", last, at, text)
			}
		})
	})
}

// Only the reads fail, after a refusal that sends the destroy back to them.
func TestADestroyOutlastsAnOutageOfTheReadsAfterARefusal(t *testing.T) {
	t.Parallel()
	eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
		p := &outagePlatform{status: http.StatusBadGateway, down: outageUntil(0), readsDown: outageUntil(8 * time.Minute)}
		p.refuses = func(time.Duration) bool { return len(p.deletes) == 1 }
		diags := p.destroy(t, build, time.Hour, 0)
		if diags.HasError() || len(p.deletes) != 2 {
			t.Errorf("%d deletes, taken at %s: %s", len(p.deletes), p.taken, diagText(diags))
		}
	})
}

// Terraform goes on with the other objects after one failed. A platform that
// never comes back holds the run for one full wait, and the rest try for
// about a minute each.
func TestALastingOutageHoldsTheRunOnce(t *testing.T) {
	t.Parallel()
	for _, reads := range []bool{false, true} {
		t.Run(fmt.Sprintf("reads too %t", reads), func(t *testing.T) {
			t.Parallel()
			eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
				const objects = 10
				wait := (Settings{OperationTimeout: time.Hour, PollInterval: DefaultPollInterval}).wait()
				started, requests := time.Now(), 0
				for range objects {
					p := &outagePlatform{status: http.StatusBadGateway, reads: reads, down: func(time.Duration) bool { return true }}
					if diags := p.destroyWith(t, build, wait, 0); !diags.HasError() {
						t.Fatal("the destroy got through an outage that doesn't end")
					}
					requests += len(p.deletes) + p.gets
				}
				t.Logf("%d objects, one after the other: %s, %d requests", objects, time.Since(started), requests)
				if took := time.Since(started); took > longestOutage+objects*75*time.Second {
					t.Errorf("%d objects held the run for %s, want %s and about a minute for each later one", objects, took, longestOutage)
				}
			})
		})
	}
}

// Terraform destroys ten objects at a time, and they share what the run knows
// about the outage.
func TestParallelDestroysShareAnOutage(t *testing.T) {
	t.Parallel()
	eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
		for _, lasts := range []time.Duration{8 * time.Minute, 24 * time.Hour} {
			wait, started := outageRun(time.Hour), time.Now()
			var objects sync.WaitGroup
			for range 10 {
				objects.Go(func() {
					<-time.After(rand.N(10 * time.Second))
					p := &outagePlatform{status: http.StatusBadGateway, down: func(time.Duration) bool { return time.Since(started) < lasts }}
					if diags := p.destroyWith(t, build, wait, 0); diags.HasError() != (lasts > longestOutage) {
						t.Errorf("an outage of %s, %d deletes: %s", lasts, len(p.deletes), diagText(diags))
					}
				})
			}
			objects.Wait()
			if took := time.Since(started); took > longestOutage+2*time.Minute {
				t.Errorf("an outage of %s held ten objects for %s", lasts, took)
			}
		}
	})
}

func outageRun(timeout time.Duration) waitConfig {
	return (Settings{OperationTimeout: timeout, PollInterval: DefaultPollInterval}).wait()
}

// An answered delete shows that the platform is back, so the next outage gets
// its own full wait.
func TestALaterOutageGetsItsOwnWait(t *testing.T) {
	t.Parallel()
	eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
		wait := outageRun(time.Hour)
		lost := &outagePlatform{status: http.StatusBadGateway, down: func(time.Duration) bool { return true }}
		lost.destroyWith(t, build, wait, 0)
		if diags := (&outagePlatform{down: outageUntil(0)}).destroyWith(t, build, wait, 0); diags.HasError() {
			t.Fatal(diagText(diags))
		}
		p := &outagePlatform{status: http.StatusBadGateway, down: outageUntil(8 * time.Minute)}
		if diags := p.destroyWith(t, build, wait, 0); diags.HasError() {
			t.Errorf("%d deletes: %s", len(p.deletes), diagText(diags))
		}
	})
}

// After one object's full outage, a cluster still gets seven deletes over a
// minute, and an instance group its request's own seven.
func TestADestroyAfterAFullOutageStillTriesAgain(t *testing.T) {
	t.Parallel()
	eachOutageKind(t, func(t *testing.T, kind string, build func(*Meta) resource.Resource) {
		wait := outageRun(time.Hour)
		first := &outagePlatform{status: http.StatusBadGateway, down: func(time.Duration) bool { return true }}
		first.destroyWith(t, build, wait, 0)
		if kind == nameCluster {
			short := &outagePlatform{status: http.StatusBadGateway, down: outageUntil(55 * time.Second)}
			if diags := short.destroyWith(t, build, wait, 0); diags.HasError() || len(short.deletes) < 5 {
				t.Errorf("%d deletes in a short outage: %s", len(short.deletes), diagText(diags))
			}
			wait.Outages.add()
		}
		lasting := &outagePlatform{status: http.StatusBadGateway, down: func(time.Duration) bool { return true }}
		diags := lasting.destroyWith(t, build, wait, 0)
		if !diags.HasError() || len(lasting.deletes) != triesAfterFullOutage {
			t.Errorf("%d deletes, want %d: %s", len(lasting.deletes), triesAfterFullOutage, diagText(diags))
		}
	})
}

// A cluster's second and third delete go out however long the first took, so a
// Retry-After on a lost answer is waited out past the outage's limit. A 503
// before it is the transport's to resend and uses none of them up. After a full
// outage it's seven.
func TestAClusterDeleteGetsItsThreeTries(t *testing.T) {
	t.Parallel()
	forever := func(time.Duration) bool { return true }
	for _, c := range []struct {
		name     string
		platform outagePlatform
		after    bool
		want     int
	}{
		{"long Retry-After", outagePlatform{retryAfter: "400", down: outageUntil(12 * time.Minute)}, false, 3},
		{"503 first, after a full outage", outagePlatform{busy: 3, down: outageUntil(15 * time.Second)}, true, 6},
		{"lasting, after a full outage", outagePlatform{busy: 3, down: forever}, true, 3 + triesAfterFullOutage},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				wait, p := outageRun(time.Hour), c.platform
				p.status = http.StatusBadGateway
				if c.after {
					wait.Outages.add()
				}
				diags := p.destroyWith(t, outageKinds[nameCluster], wait, 0)
				if diags.HasError() != p.taken.IsZero() || len(p.deletes) != c.want {
					t.Errorf("%d deletes, want %d: %s", len(p.deletes), c.want, diagText(diags))
				}
				if lasts := c.name == "lasting, after a full outage"; p.taken.IsZero() != lasts {
					t.Errorf("deleted %t, want %t", !p.taken.IsZero(), !lasts)
				}
			})
		})
	}
}

// A wait that Retry-After asks for counts toward the outage, and an object whose
// own delete timeout is short doesn't make the others give up early.
func TestAnOutageCountsFromItsFirstTry(t *testing.T) {
	t.Parallel()
	forever := func(time.Duration) bool { return true }
	t.Run("Retry-After", func(t *testing.T) {
		t.Parallel()
		eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
			p := &outagePlatform{status: http.StatusServiceUnavailable, retryAfter: "60", down: forever}
			started := time.Now()
			p.destroyWith(t, build, outageRun(4*time.Hour), 0)
			if took := time.Since(started); took < longestOutage*9/10 || took > longestOutage+7*time.Minute {
				t.Errorf("gave up after %s, want ten minutes and at most one request's own waits", took)
			}
		})
	})
	t.Run("short timeout", func(t *testing.T) {
		t.Parallel()
		eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
			wait := outageRun(time.Minute)
			(&outagePlatform{status: http.StatusBadGateway, down: forever}).destroyWith(t, build, wait, 0)
			wait.Timeout = time.Hour
			p := &outagePlatform{status: http.StatusBadGateway, down: outageUntil(3 * time.Minute)}
			if diags := p.destroyWith(t, build, wait, 0); diags.HasError() {
				t.Errorf("%d deletes: %s", len(p.deletes), diagText(diags))
			}
		})
	})
}

// A gateway lost the answer of a delete that worked. The object is gone at the
// next look, so one delete went out and its capacity counts once.
func TestADeleteThatWorkedInAnOutageFreesItsCapacityOnce(t *testing.T) {
	t.Parallel()
	for _, reads := range []bool{false, true} {
		t.Run(fmt.Sprintf("reads too %t", reads), func(t *testing.T) {
			t.Parallel()
			eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
				p := &outagePlatform{status: http.StatusBadGateway, reads: reads, takes: true, down: outageUntil(8 * time.Minute)}
				diags := p.destroy(t, build, time.Hour, 0)
				if diags.HasError() || len(p.deletes) != 1 || p.freed != 1 {
					t.Errorf("%d deletes, recorded %d times: %s", len(p.deletes), p.freed, diagText(diags))
				}
			})
		})
	}
}

func TestADestroyOutlastsAnOutageBeforeItsDelete(t *testing.T) {
	t.Parallel()
	eachOutageKind(t, func(t *testing.T, _ string, build func(*Meta) resource.Resource) {
		p := &outagePlatform{status: http.StatusGatewayTimeout, down: outageUntil(0), early: 8 * time.Minute}
		if diags := p.destroy(t, build, time.Hour, 0); diags.HasError() || len(p.deletes) != 1 || p.freed != 1 {
			t.Errorf("%d deletes, recorded %d times: %s", len(p.deletes), p.freed, diagText(diags))
		}
	})
}

// A webhook subscription has no delete timeout. Its check before each delete
// lists the subscriptions, and the list can be down too.
func TestAWebhookDeleteOutlastsAnOutage(t *testing.T) {
	t.Parallel()
	webhook := func(m *Meta) resource.Resource { return withMeta(&webhookSubscriptionResource{}, m) }
	for _, reads := range []bool{false, true} {
		for _, lasts := range []time.Duration{4 * time.Minute, time.Hour} {
			t.Run(fmt.Sprintf("%s, reads too %t", lasts, reads), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					p := &outagePlatform{status: http.StatusGatewayTimeout, webhook: true, reads: reads, down: outageUntil(lasts)}
					started := time.Now()
					diags := p.destroy(t, webhook, time.Hour, 0)
					took, over := time.Since(started), lasts < defaultRetryBudget
					if diags.HasError() == over || p.taken.IsZero() == over {
						t.Errorf("%d deletes in %s: %s", len(p.deletes), took, diagText(diags))
					}
					if !over && (took > defaultRetryBudget+time.Minute || took < defaultRetryBudget*9/10) {
						t.Errorf("gave up after %s, want about %s", took, defaultRetryBudget)
					}
					t.Logf("%d deletes in %s: %s", len(p.deletes), took, diagText(diags))
				})
			})
		}
	}
}

// A destroy that cancelled the cluster's operation still sends the delete,
// also if two lost answers came before it.
func TestAClusterDeleteFollowsItsCancelAfterLostAnswers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deletes, state := 0, "active"
		client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(noWaitRetry(roundTrip(func(req *http.Request) (*http.Response, error) {
			reply := httptest.NewRecorder()
			withProjectHostingRegion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete:
					deletes++
					switch deletes {
					case 1, 2:
						w.WriteHeader(http.StatusBadGateway)
					case 3:
						state = "updating"
						writeTestError(t, w, http.StatusConflict, "fixture: busy")
					default:
						state = ""
						w.WriteHeader(http.StatusNoContent)
					}
				case r.Method == http.MethodPost:
					state = "active"
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					_, _ = fmt.Fprint(w, "{}")
				case state == "":
					writeTestError(t, w, http.StatusNotFound, "fixture: gone")
				default:
					body := map[string]any{"id": "c1", "uid": identityHeld, "state": state}
					if state == "updating" {
						body["operation"] = map[string]any{"executionId": "e1"}
					}
					writeJSON(w, body)
				}
			})).ServeHTTP(reply, req)
			return reply.Result(), nil
		}))))
		if err != nil {
			t.Fatal(err)
		}
		r := withMeta(&clusterResource{}, &Meta{Client: client, Region: "test", Project: "test", Wait: outageRun(time.Hour)})
		h := heldTestCluster(r, identityHeld)
		var diags diag.Diagnostics
		ctx := clusterDeleteContext(t.Context(), h, heldPin(t.Context(), nil, h.target, h.id, h.uid), createRecord{}, false, replacementToken{})
		(&clusterDelete{r: r, h: h, onBusy: destroyCancels, diags: &diags}).destroy(ctx)
		if diags.HasError() || deletes != 4 || state != "" {
			t.Errorf("%d deletes, state %q: %s", deletes, state, diagText(diags))
		}
	})
}
