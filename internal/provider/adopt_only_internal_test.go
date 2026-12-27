package provider

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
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

// An adopt-only create sends no create request. It records the cluster only
// when the platform's token equals the configured one, and refuses one with no
// token or another token, before anything reaches state.
func TestAnAdoptOnlyCreateRecordsOnlyAnExactTokenMatch(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lookup  createLookup
		outcome createOutcome
		want    string
	}{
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
		})
	}
}

func TestAdoptReadbackKeepsTheClaimedUID(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.settle()
	platform.body["tags"] = map[string]string{createTokenTag(): "wanted"}
	var reads atomic.Int32
	platform.answer = func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+platform.id) && reads.Add(1) >= 4 {
			delete(body, "uid")
		}
	}
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true), createTokenAttribute: str("wanted"),
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, nil)
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	got := run.apply(context.Background(), null, plan)
	var text string
	for _, d := range got.diags {
		text += d.Summary + " " + d.Detail + "\n"
	}
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
		t.Fatalf("adopt lost the row or returned errors: %v", errs)
	}
	containsAll(t, "unconfirmed adopt", text, "Could not confirm the cluster after create", "State records the cluster UID untainted",
		"Could not confirm the cluster's identity", "Nothing was written. Plan again")
	if writes := platform.sent(http.MethodPost, ""); writes != 0 {
		t.Errorf("adopt sent %d create requests", writes)
	}
}

var (
	renamed       = map[string]any{"displayName": "platform name"}
	renamedConfig = map[string]tftypes.Value{"display_name": str("platform name")}
)

func TestAnAdoptedClusterDoesNotHoldFingerprintsOfUnsentKeys(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.settle()
	platform.body["tags"] = map[string]string{createTokenTag(): "wanted"}
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true), createTokenAttribute: str("wanted"),
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
		"ssh_access":             woUsers(), nameSSHPublicKeysWO: woKeys(keyA),
	}, nil)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
		t.Fatalf("adopt lost the row or returned errors: %v", errs)
	}
	var private map[string][]byte
	if err := json.Unmarshal(got.private, &private); err != nil {
		t.Fatal(err)
	}
	if raw, saved := private[sshKeyFingerprintsKey.name]; saved {
		t.Errorf("adopt saved fingerprints of keys it never sent: %s", raw)
	}
}

func TestAdoptOnlyPlan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, remote                   string
		held, noToken, absent, refused bool
		platform                       map[string]any
		set                            map[string]tftypes.Value
		reads                          int32
		want                           []string
	}{
		{name: "matching create", remote: "wanted", reads: 2, want: []string{"matches the configured create token",
			"If this plan lists a create for it, applying adopts it", "sends no create request", "If it lists a replace, don't apply it",
			"Terraform would delete the cluster before the provider can adopt it"}},
		{name: "matching values", remote: "wanted", reads: 2, platform: renamed, set: renamedConfig},
		{name: "drifted create", remote: "wanted", platform: renamed, set: map[string]tftypes.Value{"display_name": str("configured name")},
			refused: true, reads: 1, want: []string{
				"Adopt-only configuration differs from the platform",
				"The platform has `display_name = \"platform name\"`. Set that in the configuration and plan again.",
				"Terraform taints a created row", "Don't remove `adopt_only` or set it to `false`",
				"Nothing was sent: the plan was refused."}},
		{name: "drifted groups and storage", remote: "wanted", platform: map[string]any{"securityGroups": []any{"sg-platform"}, "storage": map[string]any{"ceilingGib": 200}},
			set: map[string]tftypes.Value{
				"security_groups":     tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("sg-configured")}),
				nameStorageCeilingGiB: tftypes.NewValue(tftypes.Number, 100),
			}, refused: true, reads: 1, want: []string{"The platform has `security_groups = [\"sg-platform\"]`.",
				"The platform has `storage_ceiling_gib = 200`."}},
		{name: "drifted tags", remote: "wanted", platform: map[string]any{"tags": map[string]any{createTokenTag(): "wanted", "team": "platform"}},
			set:     map[string]tftypes.Value{"tags": tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{"team": str("ml")})},
			refused: true, reads: 1, want: []string{"The platform has `tags = { \"team\" = \"platform\" }`."}},
		{name: "description the platform doesn't have", remote: "wanted", set: map[string]tftypes.Value{"description": str("configured")},
			refused: true, reads: 1, want: []string{"The platform has no `description`. Remove `description` from the configuration and plan again."}},
		{name: "drifted import", remote: "wanted", platform: renamed, set: map[string]tftypes.Value{"display_name": str("configured name")}, held: true, reads: 1},
		{name: "matching import", remote: "wanted", held: true, reads: 1},
		{name: "untagged", refused: true, reads: 1, want: []string{"carries no create token"}},
		{name: "different token", remote: "another-run", refused: true, reads: 1, want: []string{"create token differs"}},
		{name: "different token after import", remote: "another-run", held: true, refused: true, reads: 1,
			want: []string{"create token differs", "This check ran after the import"}},
		{name: "absent create", absent: true, refused: true, reads: 1, want: []string{"No cluster to adopt", "Nothing was created or recorded"}},
		{name: "absent import", absent: true, held: true, refused: true, reads: 1,
			want: []string{`The cluster "c1" is gone`, "answers 404", "Nothing was recorded, created or deleted", "Run `terraform plan` again"}},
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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && req.URL.Path == identityPath {
					reads.Add(1)
					if tc.platform != nil {
						api.mu.Lock()
						c := api.cluster("c1")
						api.mu.Unlock()
						maps.Copy(c, tc.platform)
						w.Header().Set("Content-Type", "application/json")
						api.write(w, c)
						return
					}
				}
				api.handle(w, req)
			}))
			t.Cleanup(server.Close)
			r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
			guard := r
			attrs := existingCluster(map[string]tftypes.Value{adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true), onCreateTimeoutAttribute: str(createTimeoutKeeps)})
			if !tc.noToken {
				attrs[createTokenAttribute] = str("wanted")
			}
			maps.Copy(attrs, tc.set)
			raw, s := testValue(t, guard, attrs)
			config := tfsdk.Config{Raw: raw, Schema: s.Schema}
			plan := tfsdk.Plan{Raw: plannedCreate(t, raw, s), Schema: s.Schema}
			state := tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}
			if tc.held {
				plan.Raw = raw
				state = tfsdk.State(plan)
			}
			resp := resource.ModifyPlanResponse{Plan: plan}
			guard.ModifyPlan(context.Background(), resource.ModifyPlanRequest{Plan: plan, State: state, Config: config}, &resp)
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
				tc.remote == "another-run" && strings.Contains(text, "remove `adopt_only`") || strings.Contains(text, "terraform untaint") ||
				strings.Contains(text, "terraform import") || strings.Contains(text, "and import") {
				t.Errorf("unexpected adoption advice:\n%s", text)
			}
		})
	}
}

func TestAdoptCreateComparisonAdmitsUnknownParts(t *testing.T) {
	t.Parallel()
	user := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"name": tftypes.String, "ref": tftypes.String}}
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	obj := func(name string, ref tftypes.Value) tftypes.Value {
		return tftypes.NewValue(user, map[string]tftypes.Value{"name": str(name), "ref": ref})
	}
	set := func(v ...tftypes.Value) tftypes.Value { return tftypes.NewValue(tftypes.Set{ElementType: user}, v) }
	list := func(v ...tftypes.Value) tftypes.Value {
		return tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, v)
	}
	pools := func(v tftypes.Value) tftypes.Value {
		return tftypes.NewValue(tftypes.Map{ElementType: tftypes.Number}, map[string]tftypes.Value{"workers": v})
	}
	for _, tc := range []struct {
		name         string
		planned, got tftypes.Value
		want         bool
	}{
		{"unknown admits a value", unknown, str("x"), true},
		{"known values must be equal", str("a"), str("b"), false},
		{"null differs from a value", tftypes.NewValue(tftypes.String, nil), str("b"), false},
		{"set with an unknown part", set(obj("ops", unknown)), set(obj("ops", str("k1"))), true},
		{"set with another user", set(obj("ops", unknown)), set(obj("dev", str("k1"))), false},
		{"set of another size", set(obj("ops", unknown)), set(obj("ops", str("k1")), obj("dev", str("k2"))), false},
		{"list order", list(str("a"), str("b")), list(str("b"), str("a")), false},
		{"map with an unknown count", pools(tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)), pools(tftypes.NewValue(tftypes.Number, 3)), true},
		{"map with another count", pools(tftypes.NewValue(tftypes.Number, 2)), pools(tftypes.NewValue(tftypes.Number, 3)), false},
	} {
		if got := admits(tc.planned, tc.got); got != tc.want {
			t.Errorf("%s: admits = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// plannedCreate marks each computed attribute the configuration leaves null
// as unknown, as a create plan does.
func plannedCreate(t *testing.T, config tftypes.Value, s resource.SchemaResponse) tftypes.Value {
	t.Helper()
	var values map[string]tftypes.Value
	if err := config.As(&values); err != nil {
		t.Fatal(err)
	}
	for name, a := range s.Schema.GetAttributes() {
		if a.IsComputed() && values[name].IsNull() {
			values[name] = tftypes.NewValue(values[name].Type(), tftypes.UnknownValue)
		}
	}
	return tftypes.NewValue(config.Type(), values)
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
			want: []string{"If this plan lists a create for it, applying sends a create request", "answers 409",
				"equals the `create_token` this configuration supplied", "A busy delete cancels the running operation by default",
				"records its UID and waits for it"},
			never: []string{"already exists", "terraform import", "terraform untaint"}},
		"match, active": {token: "wanted", state: "active",
			want:  []string{"If this plan lists a create for it, applying sends a create request", "If it lists a replace, applying starts with a delete"},
			never: []string{"already exists", "terraform untaint"}},
		"match, failed": {token: "wanted", state: "failed",
			want:  []string{"as `failed`", "An already failed cluster requires `on_create_timeout = \"keep\"`"},
			never: []string{"already exists", "terraform untaint"}},
		"another token": {token: "another-run", state: "creating",
			want:  []string{`Cluster "c1" has a different create token`, "applying refuses to adopt it", "If it lists a replace"},
			never: []string{"adopts it", "terraform import", "terraform untaint"}},
		"unknown token": {token: "another-run", state: "creating",
			want:  []string{"isn't known at plan time", "requires the original token", "If it lists a replace"},
			never: []string{"terraform import", "terraform untaint"}},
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
			r := &clusterResource{meta: testClusterMeta(t, api.serve().URL, time.Minute)}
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
	(&clusterResource{meta: meta}).Create(context.Background(),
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
	(&clusterResource{meta: meta}).Create(context.Background(),
		resource.CreateRequest{Plan: tfsdk.Plan(s), Config: tfsdk.Config(s)}, &resp)
	text := diagText(resp.Diagnostics)
	if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Fatalf("want an error without writing state, got state null = %v:\n%s", resp.State.Raw.IsNull(), text)
	}
	containsAll(t, "the create", text, "matching the create token is already failed", `adopt_only = true`, `on_create_timeout = "keep"`)
	if len(api.sent) != 1 {
		t.Errorf("%d creates sent, want one", len(api.sent))
	}
}
