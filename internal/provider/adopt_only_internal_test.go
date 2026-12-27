package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Only the exact token shows that a cluster is this configuration's. Without it
// the create saves an empty row, and a read that proves nothing fails.
// directCreatePlan plans the configuration as it is, without the provider.
func (r *protocolRun) directCreatePlan() protoPlan {
	return protoPlan{state: withValues(r.t, r.config.Copy(), map[string]tftypes.Value{
		createTokenAttribute: tftypes.NewValue(tftypes.String, nil),
	})}
}

func TestClusterRecoveryConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, token, keep, want string
	}{
		{"adopt with the default timeout policy", "durable-token", createTimeoutTaints, ""},
		{"adopt needs nonblank token", " \t", createTimeoutKeeps, "at least one non-whitespace character"},
		{"adopt with both", "durable-token", createTimeoutKeeps, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform := hardwarePlatform(t, "cluster")
			run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
				adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true), createTokenAttribute: str(tc.token), onCreateTimeoutAttribute: str(tc.keep),
			}, nil)
			resp, err := run.ps.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
				TypeName: run.typeName, Config: run.dynamic(run.config),
				ClientCapabilities: &tfprotov6.ValidateResourceConfigClientCapabilities{WriteOnlyAttributesAllowed: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			errs := strings.Join(diagnosticErrors(resp.Diagnostics), "\n")
			if tc.want == "" && errs != "" || !strings.Contains(errs, tc.want) {
				t.Errorf("configuration errors %q, want %q", errs, tc.want)
			}
		})
	}
}

func TestCreateTokenIsAbsentFromPlanAndState(t *testing.T) {
	const token = "durable-token-not-in-state"
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "active"
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{createTokenAttribute: str(token)}, nil)
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	got := run.apply(context.Background(), null, plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	for name, raw := range map[string]tftypes.Value{"plan": plan.state, "state": got.state} {
		var values map[string]tftypes.Value
		if err := raw.As(&values); err != nil {
			t.Fatal(err)
		}
		if !values[createTokenAttribute].IsNull() || strings.Contains(raw.String(), token) {
			t.Errorf("%s contains the create token", name)
		}
	}
	if record := protocolCreateRecord(t, got.private); record.TagDigest != tokenDigest(token) || !record.TokenSent {
		t.Errorf("private record = %+v, want a token digest and the sent flag", record)
	}
}

// A cluster whose token equals the configured one is adopted by an apply that
// doesn't hold it, as after a kill -9. The plan's warning says so, rather than
// that the create fails with "already exists".
func TestTheReplacingWarningSaysAMatchingTokenIsAdopted(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		token, state string
		want, never  []string
	}{
		"match, creating": {token: "wanted", state: "creating",
			want: []string{"If this plan lists a create for it and the token still matches", "without sending a create request",
				"equals the `create_token` this configuration supplied", "A busy cluster delete can request cancellation or wait",
				"It waits for the cluster, applies planned changes in place and only then records its UID",
				"Security groups, storage and node pools that the configuration leaves out stay as they are"},
			never: []string{"already exists", "terraform import"}},
		"match, active": {token: "wanted", state: "active",
			want:  []string{"the provider adopts the cluster without sending a create request", "A destroy-first plan attempts deletion first"},
			never: []string{"already exists"}},
		"match, failed": {token: "wanted", state: "failed",
			want: []string{"as `failed`", "apply sends it nothing and fails",
				"If the platform shows that its create is what failed, state then records it, and the next plan replaces it"},
			never: []string{"already exists"}},
		"another token": {token: "another-run", state: "creating",
			want: []string{`Cluster "c1" has a different create token`, "applying refuses to adopt it", "If it lists a replace",
				"Set `create_token` back"},
			never: []string{"adopts it", adoptLine(clusterAPIUID)}},
		"unknown token": {token: "another-run", state: "creating",
			want:  []string{"isn't known at plan time", "requires the original token", "If it lists a replace"},
			never: []string{"terraform import"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api := newClusterAPI(t)
			api.tags["c1"] = map[string]string{createTokenTag(): tc.token}
			api.readAnswer = func(w http.ResponseWriter) bool {
				c := api.cluster("c1")
				c["state"] = tc.state
				api.write(w, c)
				return true
			}
			r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve().URL, time.Minute))
			s := testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test")
			configured := types.StringValue("wanted")
			if name == "unknown token" {
				configured = types.StringUnknown()
			}
			if d := s.SetAttribute(context.Background(), path.Root(createTokenAttribute), configured); d.HasError() {
				t.Fatal(d)
			}
			var diags diag.Diagnostics
			r.refuseExisting(context.Background(), tfsdk.Plan(s), tfsdk.Config(s), &diags)
			if diags.HasError() {
				t.Fatalf("the plan was refused: %v", diags.Errors())
			}
			text := diagText(diags)
			containsAll(t, "the plan's warning", text, tc.want...)
			for _, never := range tc.never {
				if strings.Contains(text, never) {
					t.Errorf("the plan's warning says %q:\n%s", never, text)
				}
			}
		})
	}
}

func TestClusterReplacementOptInStillWarnsAboutAnUnownedCluster(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{createTokenTag(): "from-another-run"}
	r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve().URL, time.Minute))
	s := testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test")
	if d := s.SetAttribute(context.Background(), path.Root(allowReplaceAttribute), types.BoolValue(true)); d.HasError() {
		t.Fatal(d)
	}
	var diags diag.Diagnostics
	r.refuseExisting(context.Background(), tfsdk.Plan(s), tfsdk.Config(s), &diags)
	if diags.HasError() {
		t.Fatalf("allow_replace turned the plan-time conflict into an error: %v", diags.Errors())
	}
	containsAll(t, "the plan's warning", diagText(diags),
		`The cluster "c1" already exists`, "If this state doesn't hold it, applying replaces nothing", adoptLine(clusterAPIUID))
}

func TestClusterReplacementOptInWarningDescribesApply(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{}
	r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve().URL, time.Minute))
	s := testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test")
	if d := s.SetAttribute(context.Background(), path.Root(allowReplaceAttribute), types.BoolValue(true)); d.HasError() {
		t.Fatal(d)
	}
	var diags diag.Diagnostics
	r.refuseExisting(context.Background(), tfsdk.Plan(s), tfsdk.Config(s), &diags)
	if diags.HasError() {
		t.Fatalf("allow_replace turned the plan-time conflict into an error: %v", diags.Errors())
	}
	text := diagText(diags)
	containsAll(t, "the plan's warning", text,
		"Replacement can destroy the held object.",
		"If this state doesn't hold it, applying refuses the create",
		adoptLine(clusterAPIUID))
	for _, stale := range []string{"the plan was refused", "set `allow_replace = true`", "`terraform destroy` runs this plan first"} {
		if strings.Contains(text, stale) {
			t.Errorf("the plan's warning reuses refusal text %q:\n%s", stale, text)
		}
	}
}

// The create token isn't a secret, so a diagnostic shows it as it is. One
// equal to the cluster's id used to blank the id everywhere it appeared.
func TestACreateTokenEqualToTheIDIsNotBlanked(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{createTokenTag(): "someone-elses"}
	meta := testClusterMeta(t, api.serve().URL, time.Minute)
	s := testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test")
	if d := s.SetAttribute(context.Background(), path.Root(createTokenAttribute), types.StringValue("c1")); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(s.Raw.Type(), nil), Schema: s.Schema}}
	(withMeta(&clusterResource{}, meta)).Create(context.Background(),
		resource.CreateRequest{Plan: tfsdk.Plan(s), Config: tfsdk.Config(s)}, &resp)
	text := diagText(resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		t.Fatalf("a cluster with another token was adopted:\n%s", text)
	}
	containsAll(t, "the refusal", text, `named "c1" already exists`, "Set `create_token` back")
	if strings.Contains(text, "[REDACTED]") {
		t.Errorf("the refusal blanks the token's text:\n%s", text)
	}
}

func TestAlreadyFailedTokenMatchFailsTheApply(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{createTokenTag(): "wanted"}
	api.readAnswer = func(w http.ResponseWriter) bool {
		c := api.cluster("c1")
		c["state"] = "failed"
		c["uid"] = "00000000-0000-4000-8000-0000000000aa"
		api.write(w, c)
		return true
	}
	meta := testClusterMeta(t, api.serve().URL, time.Minute)
	s := testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test")
	if d := s.SetAttribute(context.Background(), path.Root(createTokenAttribute), types.StringValue("wanted")); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(s.Raw.Type(), nil), Schema: s.Schema}}
	(withMeta(&clusterResource{}, meta)).Create(context.Background(),
		resource.CreateRequest{Plan: tfsdk.Plan(s), Config: tfsdk.Config(s)}, &resp)
	text := diagText(resp.Diagnostics)
	if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Fatalf("want an error over the failed cluster and no row, got state null = %v:\n%s", resp.State.Raw.IsNull(), text)
	}
	containsAll(t, "the create", text, "The cluster this apply found has failed", "No state was recorded", "nothing was changed or deleted", "`on_failed = \"keep\"`")
	if len(api.sent) != 0 {
		t.Errorf("%d creates sent, want none", len(api.sent))
	}
}
