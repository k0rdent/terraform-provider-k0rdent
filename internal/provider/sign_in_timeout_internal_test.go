package provider

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestFirstClusterCreateWithSilentSignIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts []time.Duration
		start := time.Now()
		handler := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			if !strings.HasSuffix(req.URL.Path, "/auth/token") {
				t.Errorf("sent %s %s without a token", req.Method, req.URL.Path)
				return
			}
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				t.Errorf("reading the token request: %v", err)
			}
			attempts = append(attempts, time.Since(start))
			<-req.Context().Done()
		})
		p := &protocolHandlerProvider{t: t, handler: handler, signsIn: true,
			aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
		kind := pendingKinds()["cluster"]
		run := newProtocolRunWithProviderWrapper(t, "http://127.0.0.1", clusterResourceSuffix, kind.plan(t, kind.build(&Meta{})), nil, p, wrapStandalonePlan)
		null := tftypes.NewValue(run.obj, nil)
		plan := run.plan(null, nil)
		planTime, planAttempts := time.Since(start), len(attempts)
		containsAll(t, "plan warning", strings.Join(plan.warnings, "\n"), "Planned without checking the platform")

		config := run.config
		var values map[string]tftypes.Value
		if err := config.As(&values); err != nil {
			t.Fatal(err)
		}
		values["id"] = str("another-cluster")
		run.config = tftypes.NewValue(run.obj, values)
		beside, errs := run.tryPlanBeside(null, nil)
		if len(errs) != 0 || time.Since(start) > 6*time.Minute {
			t.Errorf("next address in the same plan took the plan to %s with %d more token requests, errors %v", time.Since(start), len(attempts)-planAttempts, errs)
		}
		containsAll(t, "next address's warning", strings.Join(beside.warnings, "\n"), "Planned without checking the platform")

		run.config = config
		run.configure() // Exercise the direct apply RPC with a fresh client.
		got := run.apply(t.Context(), null, plan)
		containsAll(t, "apply error", strings.Join(diagnosticErrors(got.diags), "\n"),
			"couldn't get an access token", "Check the configured endpoint and try again.")
		if !got.state.IsNull() {
			t.Error("the failed first create recorded an object")
		}
		t.Logf("plan took %s with %d token requests, plan and direct apply RPC took %s with %d token requests", planTime, planAttempts, time.Since(start), len(attempts))
		if planTime > 6*time.Minute || time.Since(start) > 12*time.Minute {
			t.Errorf("silent sign-in took too long, token requests went out at %v", attempts)
		}
	})
}

func TestFirstClusterCreateWithSlowSignIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.createState = "active"
		next := platform.handler()
		attempts, silent := 0, 8
		handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if strings.HasSuffix(req.URL.Path, "/auth/token") {
				attempts++
				if attempts <= silent {
					<-req.Context().Done()
					return
				}
				<-time.After(29 * time.Second)
			}
			next.ServeHTTP(w, req)
		})
		p := &protocolHandlerProvider{t: t, handler: handler, signsIn: true,
			aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
		kind := pendingKinds()["cluster"]
		run := newProtocolRunWithProviderWrapper(t, "http://127.0.0.1", clusterResourceSuffix, kind.plan(t, kind.build(&Meta{})), nil, p, wrapStandalonePlan)
		null := tftypes.NewValue(run.obj, nil)
		plan := run.plan(null, nil)
		if attempts != 9 {
			t.Fatalf("planning made %d token requests, want eight silent attempts and one slow answer", attempts)
		}
		if reads := platform.sent(http.MethodGet, ""); reads == 0 {
			t.Error("planning made no reads after the slow sign-in")
		}
		run.configure()
		got := run.apply(t.Context(), null, plan)
		if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
			t.Fatalf("apply with a slow sign-in failed, errors %v, state null %t", errs, got.state.IsNull())
		}
		if attempts != 10 || platform.sent(http.MethodPost, "") != 1 || stateOf(t, got.state) != "active" {
			t.Errorf("want a fresh slow sign-in at apply and one active cluster, got %d token requests", attempts)
		}
	})
}
