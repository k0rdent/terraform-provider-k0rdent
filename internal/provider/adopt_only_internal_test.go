package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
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

// A matching lookup returns an import candidate. The caller checks it
// again and refuses a direct create without recording a new row.
func TestAnAdoptOnlyCreateRecordsOnlyAnExactTokenMatch(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]adoptOnlyTokenCase{
		"absent":      {lookup: createLookup{}, outcome: createFailed, want: "No cluster to adopt"},
		"read failed": {lookup: createLookup{err: context.DeadlineExceeded}, outcome: createFailed, want: "Could not read the cluster back"},
		"no token": {lookup: createLookup{found: true, uid: "u1"}, outcome: createFailed,
			want: "carries no create token, so it cannot exactly match"},
		"another token": {lookup: createLookup{found: true, token: "another-run", uid: "u1"}, outcome: createFailed,
			want: "does not exactly match the `create_token`"},
		"match": {lookup: createLookup{found: true, token: "wanted", uid: "u1"}, outcome: createDone,
			want: "has the exact `create_token`"},
		"missing UID": {lookup: createLookup{found: true, token: "wanted"}, outcome: createFailed,
			want: "lookup returned no UID"},
	} {
		t.Run(name, func(t *testing.T) {
			checkAdoptOnlyTokenMatch(t, tc)
		})
	}
}

type adoptOnlyTokenCase struct {
	lookup  createLookup
	outcome createOutcome
	want    string
}

func checkAdoptOnlyTokenMatch(t *testing.T, tc adoptOnlyTokenCase) {
	t.Helper()
	t.Parallel()
	c := convergingCreate{
		key:  createKey{id: "c1", token: "wanted", durableToken: true},
		kind: "cluster", what: "create the cluster",
		resourceName: ResourceName(clusterResourceSuffix), importID: func(id string) string { return id },
		send: func(context.Context) createAnswer {
			t.Error("an adopt-only create sent a create request")
			return createAnswer{}
		},
		lookup: func(context.Context, string) createLookup { return tc.lookup },
	}
	outcome, made, diags := adoptCluster(context.Background(), c)
	if outcome != tc.outcome {
		t.Fatalf("outcome = %v, want %v: %s", outcome, tc.outcome, diagText(diags))
	}
	if tc.want != "" && !strings.Contains(diagText(diags), tc.want) {
		t.Errorf("the diagnostics don't say %q:\n%s", tc.want, diagText(diags))
	}
	if outcome == createDone {
		if made.uid != "u1" || diags.HasError() {
			t.Errorf("adopted %+v with errors %v, want uid u1 and none", made, diags.Errors())
		}
	} else if made.id != "" || made.uid != "" {
		t.Errorf("a refused adopt names %+v to record", made)
	}
}

// Exercise the apply-time defense with a direct create plan like those
// produced before adoption planning rejected null prior state.
func (r *protocolRun) legacyAdoptCreatePlan() protoPlan {
	return protoPlan{state: withValues(r.t, r.config.Copy(), map[string]tftypes.Value{
		createTokenAttribute: tftypes.NewValue(tftypes.String, nil),
	})}
}

func TestAdoptReadbackRejectsMissingUID(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.settle()
	platform.body["tags"] = map[string]string{createTokenTag(): "wanted"}
	var reads atomic.Int32
	platform.answer = func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+platform.id) && reads.Add(1) >= 2 {
			delete(body, "uid")
		}
	}
	k := pendingKinds()["cluster"]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[adoptOnlyAttribute] = tftypes.NewValue(tftypes.Bool, true)
	cfg[createTokenAttribute] = str("wanted")
	cfg[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, &protocolHandlerProvider{
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: platform.handler(), t: t,
	})
	null := tftypes.NewValue(run.obj, nil)
	plan := run.legacyAdoptCreatePlan()
	got := run.apply(context.Background(), null, plan)
	var text string
	for _, d := range got.diags {
		text += d.Summary + " " + d.Detail + "\n"
	}
	if reads.Load() < 2 || len(diagnosticErrors(got.diags)) == 0 || !got.state.IsNull() || platform.sent("PATCH", "")+platform.sent("DELETE", "") != 0 {
		t.Fatalf("unverified adoption: %s", text)
	}
	containsAll(t, "unconfirmed adopt", text,
		"Could not confirm the cluster's identity", "Nothing was written. Plan again")
	if writes := platform.sent(http.MethodPost, ""); writes != 0 {
		t.Errorf("adopt sent %d create requests", writes)
	}
}

func TestAnAdoptedClusterDoesNotHoldFingerprintsOfUnsentKeys(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.settle()
	platform.body["tags"] = map[string]string{createTokenTag(): "wanted"}
	server := (claimAccessCase{listing: `[{"username":"ops"}]`}).server(t, platform.handler())
	k := pendingKinds()["cluster"]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[adoptOnlyAttribute] = tftypes.NewValue(tftypes.Bool, true)
	cfg[createTokenAttribute] = str("wanted")
	cfg[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	cfg["ssh_access"], cfg[nameSSHPublicKeysWO] = woUsers(), woKeys(keyA)
	run := newProtocolRun(t, server.URL, clusterResourceSuffix, cfg, nil)
	imported, privateState := importProtocolCluster(t, run, "test/elsewhere/c1")
	got := run.apply(context.Background(), imported, run.plan(imported, privateState))
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
		t.Fatalf("adopt lost the row or returned errors: %v", errs)
	}
	var private map[string][]byte
	if err := json.Unmarshal(got.private, &private); err != nil {
		t.Fatal(err)
	}
	raw, saved := private[sshKeyFingerprintsKey.name]
	if !saved {
		return
	}
	var held map[string][]string
	if err := json.Unmarshal(raw, &held); err != nil {
		t.Fatalf("adopt saved unreadable fingerprints %s: %v", raw, err)
	}
	if len(held) != 0 {
		t.Errorf("adopt saved fingerprints of keys it never sent: %s", raw)
	}
}

func TestAdoptOnlyPlan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, remote                                        string
		held, noToken, absent, unreadable, refused, replace bool
		reads                                               int32
		want                                                []string
	}{
		{name: "tainted replacement or direct create", remote: "wanted", reads: 1, refused: true,
			want: []string{"Adopt-only cannot create or replace a cluster", "taint", "import block"}},
		{name: "matching import", remote: "wanted", held: true, reads: 1},
		{name: "replacement opt-in", remote: "wanted", held: true, reads: 1, replace: true, refused: true,
			want: []string{"Adopt-only cannot create or replace a cluster"}},
		{name: "untagged", refused: true, reads: 1, want: []string{"carries no create token"}},
		{name: "different token", remote: "another-run", refused: true, reads: 1, want: []string{"create token differs"}},
		{name: "different token after import", remote: "another-run", held: true, refused: true, reads: 1,
			want: []string{"create token differs", "This check ran after the import"}},
		{name: "absent create", absent: true, refused: true, reads: 1, want: []string{"Adopt-only cannot create or replace a cluster", "404", "c1", "k0rdent_kubernetes_clusters", "map keyed by cluster ID", "for_each", "import and resource blocks", "No create or delete was sent"}},
		{name: "absent import", absent: true, held: true, refused: true, reads: 1,
			want: []string{`The cluster "c1" is gone`, "answers 404", "Nothing was recorded, created or deleted", "Run `terraform plan` again"}},
		{name: "unreadable import", unreadable: true, held: true, refused: true, reads: 1,
			want: []string{"403", "req-adopt"}},
		{name: "create without token", noToken: true, refused: true, want: []string{"Adopt-only requires a create token"}},
		{name: "import without token", noToken: true, held: true, refused: true, want: []string{"Adopt-only requires a create token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := newClusterAPI(t)
			if !tc.absent {
				api.tags["c1"] = map[string]string{createTokenTag(): tc.remote}
			}
			var reads atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && req.URL.Path == identityPath {
					reads.Add(1)
					if tc.unreadable {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusForbidden)
						if _, err := w.Write([]byte(`{"error":{"code":403,"message":"denied","requestId":"req-adopt"}}`)); err != nil {
							t.Error(err)
						}
						return
					}
				}
				api.handle(w, req)
			})
			r := withMeta(&clusterResource{}, &Meta{Client: testHandlerClient(t, handler), Region: "test", Project: "test"})
			guard := r
			attrs := existingCluster(map[string]tftypes.Value{adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true), onCreateTimeoutAttribute: str(createTimeoutKeeps)})
			if !tc.noToken {
				attrs[createTokenAttribute] = str("wanted")
			}
			if tc.replace {
				attrs[allowReplaceAttribute] = tftypes.NewValue(tftypes.Bool, true)
			}
			raw, s := testValue(t, guard, attrs)
			plan := tfsdk.Plan{Raw: raw, Schema: s.Schema}
			state := tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}
			if tc.held {
				state = tfsdk.State(plan)
			}
			resp := resource.ModifyPlanResponse{Plan: plan}
			if tc.replace {
				resp.RequiresReplace = []path.Path{path.Root("region")}
			}
			guard.ModifyPlan(context.Background(), resource.ModifyPlanRequest{Plan: plan, State: state, Config: tfsdk.Config(plan)}, &resp)
			text := diagText(resp.Diagnostics)
			api.mu.Lock()
			defer api.mu.Unlock()
			if got := reads.Load(); got != tc.reads || len(api.sent) != 0 || resp.Diagnostics.HasError() != tc.refused {
				t.Errorf("plan made %d cluster reads and sent %v, want %d reads and no writes. Diagnostics:\n%s", got, api.sent, tc.reads, text)
			}
			containsAll(t, "adopt plan", text, tc.want...)
			if tc.remote == "another-run" {
				containsAll(t, "refusal", text, "No create or delete was sent", "pass the original `create_token`", "Otherwise choose another `id`.")
			}
			if !tc.held && strings.Contains(text, "after the import") || strings.Contains(text, "allow a create") ||
				tc.remote == "another-run" && strings.Contains(text, "remove `adopt_only`") || tc.refused && strings.Contains(text, "terraform untaint") || strings.Contains(text, "terraform import") {
				t.Errorf("unexpected adoption advice:\n%s", text)
			}
		})
	}
}

func TestClusterRecoveryConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, token, keep, want string
	}{
		{"adopt needs keep", "durable-token", createTimeoutTaints, "Adopt-only requires keeping failed creates"},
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
				"records its UID and waits for it"},
			never: []string{"already exists", "terraform import"}},
		"match, active": {token: "wanted", state: "active",
			want:  []string{"the provider adopts the cluster without sending a create request", "A destroy-first plan attempts deletion first"},
			never: []string{"already exists"}},
		"match, failed": {token: "wanted", state: "failed",
			want:  []string{"as `failed`", "An already failed cluster requires `on_create_timeout = \"keep\"`"},
			never: []string{"already exists"}},
		"another token": {token: "another-run", state: "creating",
			want: []string{`Cluster "c1" has a different create token`, "applying refuses to adopt it", "If it lists a replace",
				"terraform import <address> test/test/c1"},
			never: []string{"adopts it"}},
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
		`The cluster "c1" already exists`, "terraform import <address> test/test/c1")
}

func TestClusterReplacementOptInWarningDescribesApply(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = nil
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
		"terraform import <address> test/test/c1")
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
	containsAll(t, "the refusal", text, `named "c1" already exists`, "pass the same `create_token`")
	if strings.Contains(text, "[REDACTED]") {
		t.Errorf("the refusal blanks the token's text:\n%s", text)
	}
}

func TestAlreadyFailedTokenMatchIsRefusedBeforeStateWithoutKeep(t *testing.T) {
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
		t.Fatalf("want an error without writing state, got state null = %v:\n%s", resp.State.Raw.IsNull(), text)
	}
	containsAll(t, "the create", text, "matching the create token is already failed", "explicit import", `adopt_only = true`, `on_create_timeout = "keep"`)
	if len(api.sent) != 0 {
		t.Errorf("%d creates sent, want none", len(api.sent))
	}
}

func TestAdoptOnlyImportPinsReceiptThroughDestroy(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{createTokenTag(): "wanted", derivedOwnershipTag: "original"}
	var writes atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		api.handle(w, r)
	})
	cfg := map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true), createTokenAttribute: str("wanted"),
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, &protocolHandlerProvider{
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: handler, t: t,
	})
	held, private := importProtocolCluster(t, run, "test/test/c1")
	adopted := run.apply(t.Context(), held, run.plan(held, private))
	if errs := diagnosticErrors(adopted.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	if !recoveryValue(t, adopted.state, "create_receipt_digest").Equal(str(receiptDigest("original"))) {
		t.Fatal("the imported receipt digest was lost")
	}
	api.tags["c1"][derivedOwnershipTag] = "new-owner"
	gone := run.destroy(adopted.state, adopted.private)
	if writes.Load() != 0 || !gone.state.IsNull() || !strings.Contains(protoDiagText(gone.diags), "different create receipt") {
		t.Fatalf("stale destroy sent %d writes: %s", writes.Load(), protoDiagText(gone.diags))
	}
}
