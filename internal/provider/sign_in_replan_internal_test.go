package provider

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func wrapStandalonePlan(delegate tfprotov6.ProviderServer) tfprotov6.ProviderServer {
	server := &registeringServer{redactingProtocolServer: &redactingProtocolServer{server: delegate}}
	server.standalonePlan = true
	return server
}

func TestOnlyAnExplicitPlanSharesTheSignInLimit(t *testing.T) {
	for _, tc := range []struct {
		executable, cmdline string
		want                bool
	}{
		{"terraform", "terraform\x00plan\x00", true},
		{"tofu", "tofu\x00-chdir=/some path\x00plan\x00-destroy\x00", true},
		{"terraform", "terraform\x00apply\x00", false},
		{"terraform", "terraform\x00apply\x00plan\x00", false},
		{"tofu", "tofu\x00destroy\x00", false},
		{"wrapper", "terraform\x00plan\x00", false},
		{"terraform", "terraform\x00plan", false},
	} {
		if got := isStandalonePlan(tc.executable, tc.cmdline); got != tc.want {
			t.Errorf("%s with %q: shares the limit = %t, want %t", tc.executable, tc.cmdline, got, tc.want)
		}
	}
}

func TestReplanAllowsTwoFullTokenMints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &mintScript{answers: append(slices.Repeat([]mintAnswer{mintHang}, 13), mintGood(900))}
		client := script.client(t)
		var lookupErr error
		delegate := &planServer{lookups: func(ctx context.Context) {
			if err := readWithToken(ctx, client); err == nil {
				t.Error("the first lookup got an answer during the outage")
			}
			lookupErr = readWithToken(ctx, client)
		}}
		server := &registeringServer{redactingProtocolServer: &redactingProtocolServer{server: delegate}}
		registerCreatesOf(server.creates.context(t.Context()), &Meta{})
		if _, err := server.PlanResourceChange(t.Context(), new(tfprotov6.PlanResourceChangeRequest)); err != nil {
			t.Fatal(err)
		}
		if lookupErr != nil || len(script.at) != 14 {
			t.Fatalf("second lookup after %d token requests: %v", len(script.at), lookupErr)
		}
	})
}

func TestSilentFirstCreateReplansBeforeItsFirstWrite(t *testing.T) {
	t.Run("saved plan", func(t *testing.T) { traceSilentFirstCreate(t, wrapStandalonePlan) })
	t.Run("ordinary apply", func(t *testing.T) { traceSilentFirstCreate(t, WrapProtocolServer) })
}

func traceSilentFirstCreate(t *testing.T, wrapPlan func(tfprotov6.ProviderServer) tfprotov6.ProviderServer) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.createState = "active"
		recovered := platform.handler()
		silent := true
		handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !silent {
				recovered.ServeHTTP(w, req)
				return
			}
			if !strings.HasSuffix(req.URL.Path, "/auth/token") {
				t.Errorf("sent %s %s without a token", req.Method, req.URL.Path)
				return
			}
			<-req.Context().Done()
		})
		p := &protocolHandlerProvider{t: t, handler: handler, signsIn: true,
			aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
		kind := pendingKinds()["cluster"]
		config := kind.plan(t, kind.build(&Meta{}))
		start := time.Now()
		planRun := newProtocolRunWithProviderWrapper(t, "http://127.0.0.1", clusterResourceSuffix, config, nil, p, wrapPlan)
		null := tftypes.NewValue(planRun.obj, nil)
		plan := planRun.plan(null, nil)
		planTime := time.Since(start)

		applyRun := newProtocolRunWithProviderWrapper(t, "http://127.0.0.1", clusterResourceSuffix, config, nil, p, WrapProtocolServer)
		replan := applyRun.plan(null, nil)
		if !replan.state.Equal(plan.state) {
			t.Fatal("the replan changed the values from the silent plan")
		}
		replanTime := time.Since(start) - planTime
		result := applyRun.apply(t.Context(), null, replan)
		containsAll(t, "apply error", strings.Join(diagnosticErrors(result.diags), "\n"), "couldn't get an access token",
			"Check the token endpoint from the machine running Terraform",
			"Once the endpoint answers, run the same command again. If it applied a saved plan, make a new plan first.")
		if !result.state.IsNull() {
			t.Error("the failed first create recorded an object")
		}
		t.Logf("initial plan %s, apply-time replan %s, apply RPC %s, total %s",
			planTime, replanTime, time.Since(start)-planTime-replanTime, time.Since(start))
		silent = false
		applyRun.configure()
		checked := applyRun.plan(null, nil)
		got := applyRun.apply(t.Context(), null, checked)
		if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
			t.Fatalf("apply after sign-in recovered: errors %v, state null %t", errs, got.state.IsNull())
		}
		if posts := platform.sent(http.MethodPost, ""); posts != 1 || stateOf(t, got.state) != "active" {
			t.Errorf("apply after sign-in recovered sent %d creates, want one active cluster", posts)
		}
	})
}
