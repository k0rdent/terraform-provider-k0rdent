package provider

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// planServer runs lookups for each plan, and goes on when they fail.
type planServer struct {
	tfprotov6.ProviderServer
	tfprotov6.ActionServer
	lookups func(context.Context)
	diags   []*tfprotov6.Diagnostic
}

func (s *planServer) PlanResourceChange(ctx context.Context, _ *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	s.lookups(ctx)
	return &tfprotov6.PlanResourceChangeResponse{Diagnostics: s.diags}, nil
}

func (s *planServer) PlanAction(ctx context.Context, _ *tfprotov6.PlanActionRequest) (*tfprotov6.PlanActionResponse, error) {
	s.lookups(ctx)
	return &tfprotov6.PlanActionResponse{Diagnostics: s.diags}, nil
}

// planWarns plans one object and returns the number of diagnostics.
func (s *planServer) planWarns(ctx context.Context, t *testing.T) int {
	t.Helper()
	resp, err := WrapProtocolServer(s).PlanResourceChange(ctx, new(tfprotov6.PlanResourceChangeRequest))
	if err != nil {
		t.Error(err)
		return 0
	}
	return len(resp.Diagnostics)
}

// Each lookup waits out every retry of its own token request, and the plan says
// what it went without. The clock is synctest's, so the waits cost no real time.
func TestAPlanSaysThatItGotNoToken(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		answers []mintAnswer
		asked   int
		works   int
		warns   int
	}{
		{"never answers", []mintAnswer{mintHang}, 21, 0, 1},
		{"never finishes an answer", []mintAnswer{mintHangsMidBody}, 21, 0, 1},
		{"502", []mintAnswer{mintRefusal(http.StatusBadGateway, "")}, 21, 0, 1},
		{"503", []mintAnswer{mintRefusal(http.StatusServiceUnavailable, "")}, 21, 0, 1},
		{"429", []mintAnswer{mintRefusal(http.StatusTooManyRequests, "")}, 21, 0, 1},
		{"401", []mintAnswer{mintRefusal(http.StatusUnauthorized, "")}, 3, 0, 1},
		{"answers", []mintAnswer{mintGood(900)}, 1, 3, 0},
		{"answers the last request", append(slices.Repeat([]mintAnswer{mintHang}, 6), mintGood(900)), 7, 3, 0},
		{"answers the second lookup", append(slices.Repeat([]mintAnswer{mintHang}, 8), mintGood(900)), 9, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				script, works := &mintScript{answers: tc.answers}, 0
				client := script.client(t)
				server := &planServer{lookups: func(ctx context.Context) {
					for range 3 {
						if readWithToken(ctx, client) == nil {
							works++
						}
					}
				}}
				if warns := server.planWarns(t.Context(), t); warns != tc.warns || works != tc.works || len(script.at) != tc.asked {
					t.Errorf("%d warnings, %d lookups worked, %d token requests, want %d, %d and %d",
						warns, works, len(script.at), tc.warns, tc.works, tc.asked)
				}
			})
		})
	}
}

func TestALookupThatEndsWithoutAToken(t *testing.T) {
	t.Parallel()
	failed := []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: "refused"}}
	for _, tc := range []struct {
		name  string
		limit func(context.Context) (context.Context, context.CancelFunc)
		diags []*tfprotov6.Diagnostic
		want  int
	}{
		{"its own time is up", func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Second)
		}, nil, 1},
		{"nothing needs it any more", func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		}, nil, 0},
		{"the plan failed and said why", context.WithCancel, failed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := (&mintScript{answers: []mintAnswer{mintHang}}).client(t)
				server := &planServer{diags: tc.diags, lookups: func(ctx context.Context) {
					ctx, cancel := tc.limit(ctx)
					defer cancel()
					if readWithToken(ctx, client) == nil {
						t.Error("the lookup worked without a token")
					}
				}}
				if got := server.planWarns(t.Context(), t); got != tc.want {
					t.Errorf("%d diagnostics, want %d", got, tc.want)
				}
			})
		})
	}
}

func TestAnActionPlanSaysThatItGotNoToken(t *testing.T) {
	t.Parallel()
	for answer, want := range map[int]int{http.StatusUnauthorized: 1, http.StatusOK: 0} {
		client := (&mintScript{answers: []mintAnswer{mintGood(900)}}).client(t)
		if answer != http.StatusOK {
			client = (&mintScript{answers: []mintAnswer{mintRefusal(answer, "")}}).client(t)
		}
		server, ok := WrapProtocolServer(&planServer{lookups: func(ctx context.Context) {
			if err := readWithToken(ctx, client); (err == nil) != (want == 0) {
				t.Errorf("the lookup after a %d = %v", answer, err)
			}
		}}).(tfprotov6.ActionServer)
		if !ok {
			t.Fatal("the wrapped server doesn't serve actions")
		}
		resp, err := server.PlanAction(t.Context(), new(tfprotov6.PlanActionRequest))
		if err != nil || len(resp.Diagnostics) != want {
			t.Errorf("after a %d the plan = %v with %d diagnostics, want %d", answer, err, len(resp.Diagnostics), want)
		}
	}
}

// Webhook subscriptions planned side by side share one request for the list.
// If that got no token, none of them was checked.
func TestEveryPlanThatSharesAFailedListSaysSo(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const plans = 5
		script := &mintScript{answers: []mintAnswer{mintHang}}
		meta := &Meta{Client: script.client(t)}
		server := &planServer{lookups: func(ctx context.Context) {
			if _, _, diags := findWebhookSubscription(ctx, meta, listedSubscriptionID(0)); !diags.HasError() {
				t.Error("the lookup worked without a token")
			}
		}}
		var wg sync.WaitGroup
		for i := range plans {
			wg.Go(func() {
				if got := server.planWarns(t.Context(), t); got != 1 {
					t.Errorf("plan %d has %d warnings, want 1", i, got)
				}
			})
		}
		wg.Wait()
		if n := len(script.at); n != 7 {
			t.Errorf("%d token requests, want the 7 of one list", n)
		}
		ctx, saw := k0rdent.WithTokenMiss(t.Context())
		meta.Client = (&mintScript{answers: []mintAnswer{mintGood(900)}}).client(t)
		_, _, _ = findWebhookSubscription(ctx, meta, listedSubscriptionID(0))
		if saw() {
			t.Error("a list that got its token still says it had none")
		}
	})
}
