package provider

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func protoAttrs(t *testing.T, state tftypes.Value) map[string]tftypes.Value {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	return attrs
}

// stopEvidenceRun is one kind's create against a fixture platform: the
// platform, the run, and the object's path suffix that its reads end with.
type stopEvidenceRun struct {
	p    *slowPlatform
	run  *protocolRun
	path string
}

func newStopEvidenceRun(t *testing.T, kind string, extra map[string]tftypes.Value, timeouts map[string]string) stopEvidenceRun {
	t.Helper()
	switch kind {
	case "cluster":
		p := hardwarePlatform(t, kind)
		return stopEvidenceRun{p: p, run: hardwareRun(t, kind, p, extra, timeouts), path: "/c1"}
	case "network":
		k := pendingKinds()[kind]
		p := &slowPlatform{t: t, id: "n1", body: k.body}
		set := k.plan(t, k.build(&Meta{}))
		for name, v := range extra {
			set[name] = v
		}
		return stopEvidenceRun{p: p, run: newProtocolRun(t, p.serve().URL, networkResourceSuffix, set, timeouts), path: "/n1"}
	case "file store":
		p := &slowPlatform{t: t, id: "fs1", body: fileStoreBody("creating")}
		return stopEvidenceRun{p: p, run: newProtocolRun(t, p.serve().URL, fileStoreResourceSuffix, fileStorePlan(extra), timeouts), path: "/fs1"}
	}
	t.Fatalf("no fixture for %s", kind)
	return stopEvidenceRun{}
}

// A create whose own verified answer, a 201 with a UID, already reports
// `failed` has failure evidence before its wait starts. An interrupt that
// cancels the wait's first read before it answers must not keep that create
// as `creating`. The wait takes the path a read showing `failed` takes: by
// default an error that taints the row, and under the cluster's
// `on_create_timeout = "keep"` its kept failure, warned and `failed`.
func TestAnInterruptedFirstPollKeepsTheCreateAnswersFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind string
		keep       bool
	}{
		{name: "cluster", kind: "cluster"},
		{name: "cluster under keep", kind: "cluster", keep: true},
		{name: "network", kind: "network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var extra map[string]tftypes.Value
			if tc.keep {
				extra = map[string]tftypes.Value{onCreateTimeoutAttribute: str(createTimeoutKeeps)}
			}
			f := newStopEvidenceRun(t, tc.kind, extra, map[string]string{"create": "5s"})
			f.p.createState = failedState
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			interrupted := f.interruptRead(cancel, 1)
			null := tftypes.NewValue(f.run.obj, nil)
			got := f.run.apply(ctx, null, f.run.plan(null, nil))
			if !interrupted.Load() {
				t.Fatalf("the first poll was never interrupted:\n%s", protoDiagText(got.diags))
			}
			checkFailedAnswerVerdict(t, got, tc.keep)
		})
	}
}

// interruptRead cancels the run during the object's read number n after the
// create was sent, holding that read until the cancel reaches it. Reads
// before it answer `active`. It reports whether the read came.
func (f stopEvidenceRun) interruptRead(cancel context.CancelFunc, n int32) *atomic.Bool {
	var posted, interrupted atomic.Bool
	var reads atomic.Int32
	f.p.answer = func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodPost {
			posted.Store(true)
		}
		if !posted.Load() || req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, f.path) {
			return
		}
		if reads.Add(1) < n {
			f.p.set("active")
			body["state"] = "active"
			return
		}
		if interrupted.CompareAndSwap(false, true) {
			cancel()
			<-req.Context().Done()
		}
	}
	return &interrupted
}

func checkFailedAnswerVerdict(t *testing.T, got applied, keep bool) {
	t.Helper()
	text := protoDiagText(got.diags)
	if strings.Contains(text, "is still being created") {
		t.Errorf("the create that answered `failed` was kept as still being created:\n%s", text)
	}
	errs := diagnosticErrors(got.diags)
	switch {
	case keep:
		if len(errs) != 0 || !strings.Contains(text, failedCreateSummary) || protoStateOf(t, got.state) != failedState {
			t.Errorf("under keep, want the kept failure warning and `failed`, got state %q:\n%s", protoStateOf(t, got.state), text)
		}
	case len(errs) == 0 || !strings.Contains(text, "did not become active"):
		t.Errorf("want the failure error that taints the row:\n%s", text)
	}
}

// The warn and error event lookup that explains a kept cluster failure runs
// inside `timeouts.create`, with the create's cancellation. With a 120ms
// budget and that lookup held for 500ms, the create still returns its kept
// failure when the budget ends, before the held answer would arrive. The
// budget runs on the bubble's clock, so a slow machine can't use it up before
// the lookup.
func TestAKeptClusterFailureLookupStaysInsideTheCreateTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkKeptFailureLookupBudget)
}

func checkKeptFailureLookupBudget(t *testing.T) {
	p := hardwarePlatform(t, "cluster")
	p.createState = failedState
	var answered, cut atomic.Bool
	p.answer = func(req *http.Request, _ map[string]any) {
		if strings.HasSuffix(req.URL.Path, "/runtime/events") && req.URL.Query().Has("level") {
			select {
			case <-time.After(500 * time.Millisecond):
				answered.Store(true)
			case <-req.Context().Done():
				cut.Store(true)
			}
		}
	}
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, set, map[string]string{"create": "120ms"},
		&protocolHandlerProvider{t: t, handler: p.handler(), aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}})
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	start := time.Now()
	got := run.apply(context.Background(), null, plan)
	elapsed := time.Since(start)
	text := protoDiagText(got.diags)
	if elapsed != 120*time.Millisecond || answered.Load() || !cut.Load() {
		t.Errorf("the create took %s, the held event lookup answered = %t and was cut = %t, want it cut at the 120ms budget",
			elapsed, answered.Load(), cut.Load())
	}
	if len(diagnosticErrors(got.diags)) != 0 || protoStateOf(t, got.state) != failedState || !strings.Contains(text, failedCreateSummary) {
		t.Errorf("want the kept failure, got state %q:\n%s", protoStateOf(t, got.state), text)
	}
}

// After the wait reads the object `active`, an interrupt during the final
// readback leaves no evidence of failure or of another identity. The create
// is kept as a stopped wait keeps it: a warning, the row untainted with its
// UID, `state` unset until a refresh confirms readiness, and the create
// unsettled so the next plan waits for the same object.
func TestAnInterruptedFinalReadbackKeepsTheCreate(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cluster", "file store"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newStopEvidenceRun(t, kind, nil, map[string]string{"create": "5s"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			interrupted := f.interruptRead(cancel, 2)
			null := tftypes.NewValue(f.run.obj, nil)
			got := f.run.apply(ctx, null, f.run.plan(null, nil))
			if !interrupted.Load() {
				t.Fatalf("the final readback was never interrupted:\n%s", protoDiagText(got.diags))
			}
			checkKeptReadback(t, got)
		})
	}
}

func checkKeptReadback(t *testing.T, got applied) {
	t.Helper()
	text := protoDiagText(got.diags)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || !strings.Contains(text, "final read was interrupted") {
		t.Fatalf("want the kept readback warning and no error:\n%s", text)
	}
	attrs := protoAttrs(t, got.state)
	if !attrs[nameState].IsNull() {
		t.Errorf("state = %v, want it unset until a refresh confirms readiness", attrs[nameState])
	}
	if v, ok := attrs["uid"]; ok && v.IsNull() {
		t.Error("the kept row lost its UID")
	}
	if uid := string(unmanagedPoolPrivateKeys(t, got.private)["uid"]); !strings.Contains(uid, "00000000-0000-4000-8000-00000000000") || !r3Marker(t, got.private) {
		t.Errorf("want the verified UID held and the create unsettled, private state: %s", got.private)
	}
}
