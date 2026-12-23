package provider

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A network whose 201 names no UID is proved by the recovery read that
// follows it, matched by its create token. When that read already reports
// `failed`, an interrupt that cancels the wait's first read must not keep the
// network as `creating`: the recovery read's failure is the create's last
// verified answer, and it takes the failure path.
func TestAFailedRecoveryReadSurvivesAnInterruptedFirstPoll(t *testing.T) {
	t.Parallel()
	f := newStopEvidenceRun(t, "network", nil, map[string]string{"create": "5s"})
	f.p.createState = failedState
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reads atomic.Int32
	f.p.answer = func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodPost {
			delete(body, "uid")
			return
		}
		if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, f.path) || body["state"] != failedState {
			return
		}
		if reads.Add(1) == 2 {
			cancel()
			<-req.Context().Done()
		}
	}
	null := tftypes.NewValue(f.run.obj, nil)
	got := f.run.apply(ctx, null, f.run.plan(null, nil))
	text := protoDiagText(got.diags)
	if reads.Load() != 2 || !strings.Contains(text, "though the create did not say so") {
		t.Fatalf("want the recovery read, then the interrupted first poll, got %d reads:\n%s", reads.Load(), text)
	}
	checkFailedAnswerVerdict(t, got, false)
}

// A cluster 201 that names this create's ID and UID admits the cluster, with
// or without the create token echoed in its tags. When it reports `failed`,
// an interrupt that cancels the wait's first read takes the failure path.
func TestAFailedClusterAnswerWithoutItsTokenSurvivesAnInterruptedFirstPoll(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		tags func(body map[string]any)
	}{
		{name: "tags omitted", tags: func(body map[string]any) { delete(body, "tags") }},
		{name: "tags empty", tags: func(body map[string]any) { body["tags"] = map[string]string{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newStopEvidenceRun(t, "cluster", nil, map[string]string{"create": "5s"})
			f.p.createState = failedState
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			interrupted := f.interruptRead(cancel, 1)
			read := f.p.answer
			f.p.answer = func(req *http.Request, body map[string]any) {
				read(req, body)
				if req.Method == http.MethodPost {
					tc.tags(body)
				}
			}
			null := tftypes.NewValue(f.run.obj, nil)
			got := f.run.apply(ctx, null, f.run.plan(null, nil))
			if !interrupted.Load() {
				t.Fatalf("the first poll was never interrupted:\n%s", protoDiagText(got.diags))
			}
			checkFailedAnswerVerdict(t, got, false)
		})
	}
}

// A final read that received a failure or a teardown before the run's
// interrupt cut a read after it, here the VPC lookup, reports what it
// received. It isn't kept as an interrupted readback.
func TestAnInterruptedFinalReadbackReportsTheStateItReceived(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cluster", "instance group"} {
		for _, bad := range []string{failedState, stateDeleting} {
			t.Run(kind+"/"+bad, func(t *testing.T) {
				t.Parallel()
				p := hardwarePlatform(t, kind)
				p.createState = "active"
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				reads, cut := cutVPCListAfterSecondRead(p, bad, cancel)
				run := hardwareRun(t, kind, p, nil, map[string]string{"create": "5s"})
				null := tftypes.NewValue(run.obj, nil)
				got := run.apply(ctx, null, run.plan(null, nil))
				text := protoDiagText(got.diags)
				if !cut.Load() || reads.Load() != 2 {
					t.Fatalf("want the second object read, then the VPC lookup cut, got %d reads, cut = %t:\n%s", reads.Load(), cut.Load(), text)
				}
				if len(diagnosticErrors(got.diags)) == 0 || !strings.Contains(text, bad) || strings.Contains(text, "final read was interrupted") {
					t.Errorf("want the %s the final read received reported as an error:\n%s", bad, text)
				}
			})
		}
	}
}

// cutVPCListAfterSecondRead answers the object's second read after the create
// with state, then cancels the run during the VPC list that follows it.
func cutVPCListAfterSecondRead(p *slowPlatform, state string, cancel context.CancelFunc) (*atomic.Int32, *atomic.Bool) {
	var reads atomic.Int32
	var posted, cut atomic.Bool
	p.answer = func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodPost {
			posted.Store(true)
		}
		if !posted.Load() || req.Method != http.MethodGet {
			return
		}
		if strings.HasSuffix(req.URL.Path, "/"+p.id) && reads.Add(1) >= 2 {
			body["state"] = state
			body["stateMessage"] = "returned by the final read"
		}
		if reads.Load() >= 2 && strings.HasSuffix(req.URL.Path, "/vpcs") && cut.CompareAndSwap(false, true) {
			cancel()
			<-req.Context().Done()
		}
	}
	return &reads, &cut
}

// A final read whose answer the create's pin refused as another object
// reports that identity error, even when the run is interrupted before the
// create decides. A cluster readback verdict carrying an identity error,
// without a cut read, is not kept either.
func TestAnInterruptedFinalReadbackReportsAnotherIdentity(t *testing.T) {
	t.Parallel()
	const id = "thing"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := clusterTarget{region: "test", project: "test"}
	ctx = watchPin(ctx, &objectPin{target: target, id: id, uid: createdUID})
	plan := finishPlan(t)
	state := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
	var diags diag.Diagnostics
	f := createFinish[finishModel]{
		target: target,
		read: func(ctx context.Context, _ string) (finishModel, bool, diag.Diagnostics) {
			var readDiags diag.Diagnostics
			raw := []byte(`{"id":"thing","uid":"00000000-0000-4000-8000-0000000000cc","region":"test","project":"test"}`)
			if err := checkWire(ctx, target, id, raw, nil); err != nil {
				readDiags.AddError("Could not read the thing", err.Error())
			}
			cancel()
			return finishModel{}, false, readDiags
		},
	}
	f.afterWait(ctx, convergingCreate{kind: "thing", operation: "createThing"}, createdAs{id: id, uid: createdUID}, nil,
		createRecording{plan: plan, state: &state, private: memPrivate{}, diags: &diags})
	if text := diagText(diags); !diags.HasError() || strings.Contains(text, "final read was interrupted") {
		t.Errorf("want the identity error the final read received:\n%s", text)
	}
	v := createVerdict{diagnostics: diag.Diagnostics{diag.NewErrorDiagnostic("Could not confirm the cluster's identity", "The final GET returned a different UID.")}}
	if keptReadback(ctx, v, createdUID) {
		t.Error("a cluster readback that received another identity was kept as interrupted")
	}
}
