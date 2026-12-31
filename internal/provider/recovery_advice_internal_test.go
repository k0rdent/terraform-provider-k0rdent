package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// TestAnUnreadableSparseAnswerNamesTheSameToken checks that the error gives
// the derived ID and explains how to reuse the token when the response omits
// the UID and the next read fails.
func TestAnUnreadableSparseAnswerNamesTheSameToken(t *testing.T) {
	for _, kind := range []string{"subnet", "VPC peering"} {
		t.Run(kind, func(t *testing.T) {
			p, r := resumableRunWithTimeouts(t, kind, nil)

			r.config = withValues(t, r.config, map[string]tftypes.Value{"id": tftypes.NewValue(tftypes.String, nil), createTokenAttribute: str("token")})
			null := tftypes.NewValue(r.obj, nil)
			pl := r.plan(null, nil)
			id := recoveryValue(t, pl.state, "id")
			var name string
			if err := id.As(&name); err != nil {
				t.Fatal(err)
			}
			p.id = name
			p.body["id"] = name
			p.answer = func(req *http.Request, b map[string]any) {
				if req.Method == "POST" {
					delete(b, "uid")
					p.refuseRead()
				}
			}
			g := r.apply(t.Context(), null, pl)
			containsAll(t, "recovery", protoDiagText(g.diags), fmt.Sprintf("The create for %s %q", kind, name),
				"pass the `create_token` that it used", "Nothing is recorded in state")
		})
	}
}
func TestRecoveryKeepWarning(t *testing.T) {
	p := hardwarePlatform(t, "cluster")
	r := hardwareRun(t, "cluster", p, nil, nil)
	null := tftypes.NewValue(r.obj, nil)
	f := interruptApplyAfterReads(r, p, null, r.plan(null, nil), 1)
	if stateOf(t, f.state) != "creating" || !keptInterrupt(f.diags) {
		t.Fatal("expected an interrupted create kept untainted")
	}
	r.config = withValues(t, r.config, map[string]tftypes.Value{onCreateTimeoutAttribute: str("keep")})
	pl := r.plan(null, nil)
	if !strings.Contains(strings.Join(pl.warnings, " "), "untaint") {
		t.Fatal(pl.warnings)
	}
}

func TestTimeoutStatesRiskOnce(t *testing.T) {
	for _, kind := range []string{nameCluster, nameNetwork, "instance group", "file store"} {
		text := untaintAdvice(kind, strings.ReplaceAll(kind, " ", "_"))
		containsAll(t, kind, text, "terraform untaint '<address>'\n    terraform apply", "Don't run `terraform apply` first", "Terraform plans to replace a tainted resource.", "destroy-first", "create-before-destroy")
		if strings.Count(text, "can destroy") != 1 {
			t.Errorf("%s: %s", kind, text)
		}
	}
}

func TestMatchedTokenRecoveryDoesNotRequireManualSteps(t *testing.T) {
	var ds diag.Diagnostics
	(existing{kind: nameCluster, id: "c1", state: creatingState}).warnTokenMatch(&ds)
	text := diagText(ds)
	if strings.Contains(text, "terraform untaint") || !strings.Contains(text, "tainted, the apply can delete it") || !strings.Contains(text, nothingToDo) || !strings.Contains(text, "untaint") {
		t.Error(text)
	}
}

// A takeover that finds its object failed says how to replace it. A failed
// network doesn't show whether its create failed, so it gets no row.
func TestClaimReplacementCommand(t *testing.T) {
	const id, token, uid = "tf-recovered", "original-token", "original-uid"
	plan := finishPlan(t)
	state := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
	private := memPrivate{}
	var ds diag.Diagnostics
	_, ok := createFinish[finishModel]{
		claimWait: func(context.Context, createdAs) error { return errors.New("the platform reports state failed") },
		claim: func(context.Context, createdAs) diag.Diagnostics {
			t.Error("changes were sent to a failed object")
			return nil
		},
		claimed: func(context.Context, createdAs) (finishModel, diag.Diagnostics, diag.Diagnostics) {
			t.Error("a failed object was read again")
			return finishModel{}, nil, nil
		},
		held: func(_ context.Context, asked string) (finishModel, answerFailure, bool) {
			return finishModel{ID: types.StringValue(id), State: types.StringValue(failedState), uid: uid}, answerFailure{}, asked == uid
		},
	}.run(t.Context(), convergingCreate{
		key:  createKey{id: id, token: token, derived: true, durableToken: true},
		kind: nameNetwork, resourceName: ResourceName(networkResourceSuffix), lookupBeforeSend: true,
		importID: func(id string) string { return id },
		lookup: func(context.Context, string) createLookup {
			return createLookup{found: true, uid: uid, token: token}
		},
	}, createRecording{plan: plan, state: &state, private: private, diags: &ds})
	if ok || !ds.HasError() || !state.Raw.IsNull() {
		t.Fatalf("ok=%t, state=%v, diagnostics=%v, want an error and no row", ok, state.Raw, ds)
	}
	containsAll(t, "replacement", diagText(ds), "platform reports it as failed", "terraform import '<address>' "+id, "terraform apply -replace='<address>'")
}
