package provider

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/zclconf/go-cty/cty"
)

var codeSpan = regexp.MustCompile("`[^`]*`")

// Each differing attribute's refusal names the platform's value as HCL a
// configuration can take, so pasting it makes the plan match.
func TestCreateDriftNamesThePlatformValueAsHCL(t *testing.T) {
	t.Parallel()
	strs := func(v ...string) []tftypes.Value {
		out := make([]tftypes.Value, len(v))
		for i, s := range v {
			out[i] = str(s)
		}
		return out
	}
	tags := func(kv ...string) tftypes.Value {
		m := map[string]tftypes.Value{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = str(kv[i+1])
		}
		return tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, m)
	}
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"node_count": tftypes.Number}}
	pools := func(n int) tftypes.Value {
		return tftypes.NewValue(tftypes.Map{ElementType: pool}, map[string]tftypes.Value{
			"control-plane": tftypes.NewValue(pool, map[string]tftypes.Value{"node_count": tftypes.NewValue(tftypes.Number, 1)}),
			"gpu-workers":   tftypes.NewValue(pool, map[string]tftypes.Value{"node_count": tftypes.NewValue(tftypes.Number, n)}),
		})
	}
	user := tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"username": tftypes.String, "ssh_public_keys": tftypes.List{ElementType: tftypes.String}, "note": tftypes.String,
	}}
	users := func(name string) tftypes.Value {
		return tftypes.NewValue(tftypes.Set{ElementType: user}, []tftypes.Value{tftypes.NewValue(user, map[string]tftypes.Value{
			"username": str(name), "note": tftypes.NewValue(tftypes.String, nil),
			"ssh_public_keys": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, strs("ssh-ed25519 AAAAC3Nza "+name)),
		})})
	}
	null := tftypes.NewValue(tftypes.String, nil)
	for _, tc := range []struct {
		name, attr   string
		planned, got tftypes.Value
		// says is the sentence naming the value, and paste the line it gives.
		says, paste string
		want        cty.Value
	}{
		{name: "string", attr: "display_name", planned: str("fake-never-settles"), got: str("platform name"),
			says:  "The platform has `display_name = \"platform name\"`. Set that in the configuration and plan again.",
			paste: `display_name = "platform name"`, want: cty.StringVal("platform name")},
		{name: "a string HCL would read as a template", attr: "description", planned: str("x"), got: str("cost ${var.x} %{if} \"q\" \\ \n\tend"),
			paste: `description = "cost $${var.x} %%{if} \"q\" \\ \n\tend"`, want: cty.StringVal("cost ${var.x} %{if} \"q\" \\ \n\tend")},
		{name: "unset on the platform", attr: "description", planned: str("configured description"), got: null,
			says: "The platform has no `description`. Remove `description` from the configuration and plan again."},
		{name: "node pool count", attr: "node_pool", planned: pools(2), got: pools(3),
			says:  "The platform has `\"gpu-workers\" = { node_count = 3 }` in `node_pool`. Set that in the configuration and plan again.",
			paste: `node_pool = { "gpu-workers" = { node_count = 3 } }`,
			want:  cty.ObjectVal(map[string]cty.Value{"gpu-workers": cty.ObjectVal(map[string]cty.Value{"node_count": cty.NumberIntVal(3)})})},
		{name: "tags", attr: "tags", planned: tags("team", "ml"), got: tags("team", "platform", "k0rdent.io/cost-center", "r&d"),
			says:  "The platform has `tags = { \"k0rdent.io/cost-center\" = \"r&d\", \"team\" = \"platform\" }`.",
			paste: `tags = { "k0rdent.io/cost-center" = "r&d", "team" = "platform" }`,
			want:  cty.ObjectVal(map[string]cty.Value{"k0rdent.io/cost-center": cty.StringVal("r&d"), "team": cty.StringVal("platform")})},
		{name: "tags left out", attr: "tags", planned: tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, nil), got: tags("team", "platform"),
			paste: `tags = { "team" = "platform" }`, want: cty.ObjectVal(map[string]cty.Value{"team": cty.StringVal("platform")})},
		{name: "security groups", attr: "security_groups",
			planned: tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, strs("sg-configured")),
			got:     tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, strs("sg-platform", "sg-other")),
			says:    "The platform has `security_groups = [\"sg-platform\", \"sg-other\"]`.",
			paste:   `security_groups = ["sg-platform", "sg-other"]`,
			want:    cty.TupleVal([]cty.Value{cty.StringVal("sg-platform"), cty.StringVal("sg-other")})},
		{name: "no security groups", attr: "security_groups",
			planned: tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, strs("sg-configured")),
			got:     tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{}),
			paste:   `security_groups = []`, want: cty.EmptyTupleVal},
		{name: "ssh access", attr: "ssh_access", planned: users("ops"), got: users("dev"),
			says:  "The platform has `ssh_access = [{ ssh_public_keys = [\"ssh-ed25519 AAAAC3Nza dev\"], username = \"dev\" }]`.",
			paste: `ssh_access = [{ ssh_public_keys = ["ssh-ed25519 AAAAC3Nza dev"], username = "dev" }]`,
			want: cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
				"ssh_public_keys": cty.TupleVal([]cty.Value{cty.StringVal("ssh-ed25519 AAAAC3Nza dev")}), "username": cty.StringVal("dev"),
			})})},
		{name: "a number", attr: nameStorageCeilingGiB, planned: tftypes.NewValue(tftypes.Number, 100), got: tftypes.NewValue(tftypes.Number, 200),
			paste: `storage_ceiling_gib = 200`, want: cty.NumberIntVal(200)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			planned, got := object(tc.attr, tc.planned), object(tc.attr, tc.got)
			var diags diag.Diagnostics
			createDrift{kind: "cluster", adoptOnly: true, settable: func(string) bool { return true }}.
				compare(&diags, planned, got, []string{tc.attr})
			if len(diags) != 1 {
				t.Fatalf("got %d diagnostics, want 1: %v", len(diags), diags)
			}
			text := diags[0].Detail()
			if !strings.Contains(text, tc.says) {
				t.Errorf("the refusal doesn't say %q:\n%s", tc.says, text)
			}
			checkDriftHCL(t, text, tc.paste, tc.attr, tc.want)
		})
	}
}

func checkDriftHCL(t *testing.T, text, paste, attr string, want cty.Value) {
	t.Helper()
	if paste == "" {
		return
	}
	// A pool is named as its line in node_pool, so it pastes inside the map.
	span := paste
	if attr == "node_pool" {
		span = strings.TrimSuffix(strings.TrimPrefix(span, "node_pool"+" = { "), " }")
	}
	if !strings.Contains(text, "`"+span+"`") {
		t.Errorf("the refusal doesn't give `%s`:\n%s", span, text)
	}
	if value := parseHCLAttribute(t, paste, attr); !value.RawEquals(want) {
		t.Errorf("%s reads back as %#v, want %#v", paste, value, want)
	}
}

// object is a one-attribute object, as a plan or a readback is.
func object(name string, v tftypes.Value) tftypes.Value {
	return tftypes.NewValue(tftypes.Object{AttributeTypes: map[string]tftypes.Type{name: v.Type()}},
		map[string]tftypes.Value{name: v})
}

func parseHCLAttribute(t *testing.T, src, name string) cty.Value {
	t.Helper()
	file, d := hclsyntax.ParseConfig([]byte(src+"\n"), "pasted.tf", hcl.InitialPos)
	if d.HasErrors() {
		t.Fatalf("%s isn't valid HCL: %s", src, d.Error())
	}
	attrs, d := file.Body.JustAttributes()
	if d.HasErrors() || attrs[name] == nil {
		t.Fatalf("%s doesn't set %s: %s", src, name, d.Error())
	}
	value, d := attrs[name].Expr.Value(nil)
	if d.HasErrors() {
		t.Fatalf("%s doesn't evaluate: %s", src, d.Error())
	}
	return value
}

// tags_all differs whenever tags does. Only tags is named then, since it's
// the one a configuration sets.
func TestCreateDriftNamesTagsOnce(t *testing.T) {
	t.Parallel()
	m := func(v string) tftypes.Value {
		return tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{"team": str(v)})
	}
	both := func(tags, all tftypes.Value) tftypes.Value {
		typ := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"tags": tags.Type(), tagsAllAttribute: all.Type()}}
		return tftypes.NewValue(typ, map[string]tftypes.Value{"tags": tags, tagsAllAttribute: all})
	}
	drift := createDrift{kind: "network", settable: func(name string) bool { return name != tagsAllAttribute }}
	var diags diag.Diagnostics
	drift.compareAll(&diags, both(m("ml"), m("ml")), both(m("platform"), m("platform")))
	if len(diags) != 1 || !strings.Contains(diags[0].Detail(), "`tags = { \"team\" = \"platform\" }`") {
		t.Errorf("want one refusal naming tags, got %v", diags)
	}
	diags = nil
	drift.compareAll(&diags, both(m("ml"), m("ml")), both(m("ml"), m("default")))
	if len(diags) != 1 || !strings.Contains(diags[0].Detail(), "`tags_all = { \"team\" = \"default\" }`. Set `tags`, or the provider's `default_tags`") {
		t.Errorf("want one refusal naming tags_all, got %v", diags)
	}
}

// The plain create's refusal is the apply's, names the kind and gives no
// adopt_only advice. A derived token's gives the import instead of a
// configuration change.
func TestCreateDriftAdviceByPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		drift         createDrift
		summary, says string
		mustNot       []string
	}{
		{createDrift{kind: "network"}, "Configuration differs from the platform's network",
			"Set that in the configuration and plan again. This apply found the network already there, and its create " +
				"token matches this configuration. Recording it would taint the row",
			[]string{"adopt_only", "import", "the plan was refused"}},
		{createDrift{kind: "security group", importID: "r/p/g"}, "Configuration differs from the platform's security group",
			"The platform has `display_name = \"b\"`. This apply found the security group already there, and its create " +
				"token matches the one this configuration derives. Recording it would taint the row",
			[]string{"adopt_only", "Set that in the configuration", "the plan was refused"}},
		{createDrift{kind: "cluster", adoptOnly: true}, "Adopt-only configuration differs from the platform",
			"Don't remove `adopt_only` or set it to `false`", []string{"terraform import", "and import"}},
	} {
		var diags diag.Diagnostics
		tc.drift.settable = func(string) bool { return true }
		tc.drift.compare(&diags, object("display_name", str("a")), object("display_name", str("b")), []string{"display_name"})
		if len(diags) != 1 || diags[0].Summary() != tc.summary || !strings.Contains(diags[0].Detail(), tc.says) {
			t.Fatalf("%s: got %v", tc.drift.kind, diags)
		}
		for _, s := range tc.mustNot {
			if strings.Contains(diags[0].Detail(), s) {
				t.Errorf("%s: the refusal says %q:\n%s", tc.drift.kind, s, diags[0].Detail())
			}
		}
	}
}

// Every sentence of the refusals is at most 25 words. A code span counts as
// one word.
func TestCreateDriftSentencesAreShort(t *testing.T) {
	t.Parallel()
	texts := []string{adoptCreateAdvice, unverifiedAdoptCreateAdvice,
		fmt.Sprintf(adoptedDriftAdvice, "security group", "the one this configuration derives"),
		fmt.Sprintf(derivedDriftAdvice, "security group", "us-texas-1/demo/acc-lost-state-group"),
		fmt.Sprintf(planDriftIfCreate, "security group"), fmt.Sprintf(planDriftIfReplace, "security group"),
		fmt.Sprintf(planDriftDerived, "security group"),
		"The platform has no `description`. Remove `description` from the configuration and plan again.",
		"The platform has `x = 1`. Set that in the configuration and plan again.",
		"The platform has `tags_all = {}`. Set `tags`, or the provider's `default_tags`, so they add up to that, and plan again.",
		"The platform has `x = 1`, which the configuration doesn't set.",
		"The cluster's `id`, `region` or `project` isn't known yet, so the plan can't read the cluster.",
	}
	for _, text := range texts {
		for _, sentence := range regexp.MustCompile(`[.!?](\s+|$)`).Split(codeSpan.ReplaceAllString(text, "CODE"), -1) {
			if n := len(strings.Fields(sentence)); n > 25 {
				t.Errorf("%d words: %q", n, sentence)
			}
		}
	}
}

// A plain plan that reads the token-matched cluster warns about the value it
// differs on, with the same HCL the apply's refusal names, and never refuses.
func TestPlainCreatePlanWarnsOfPlatformValues(t *testing.T) {
	t.Parallel()
	planned := testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test")
	got := tfsdk.State{Raw: planned.Raw.Copy(), Schema: planned.Schema}
	if d := got.SetAttribute(context.Background(), path.Root("display_name"), types.StringValue("platform name")); d.HasError() {
		t.Fatal(d)
	}
	drift := newCreateDrift("cluster", false, tfsdk.Plan(planned))
	drift.planWarning = true
	var diags diag.Diagnostics
	drift.compare(&diags, planned.Raw, got.Raw, []string{"display_name", "description"})
	if diags.HasError() || diags.WarningsCount() != 1 {
		t.Fatalf("diagnostics = %v, want one warning", diags)
	}
	want := "The platform has `display_name = \"platform name\"`. If this plan lists a create for the cluster, applying " +
		"refuses to adopt it unless the configuration matches. Set that in the configuration and plan again. If it " +
		"lists a replace, applying deletes the cluster first, then creates it from this configuration."
	if w := diags.Warnings()[0]; w.Summary() != "display_name differs from the platform's cluster" || w.Detail() != want {
		t.Fatalf("warning = %q: %q, want %q", w.Summary(), w.Detail(), want)
	}

	// A derived token changes with the configuration, so the warning gives the
	// apply's import advice and no configuration change.
	drift.importID = "test/p/c1"
	diags = nil
	drift.compare(&diags, planned.Raw, got.Raw, []string{"display_name", "description"})
	want = "The platform has `display_name = \"platform name\"`. If this plan lists a create for the cluster, applying " +
		"refuses to adopt it, though it carries the create token this configuration derives. Changing the " +
		"configuration changes that token, so the next create would fail instead. Import the cluster with " +
		"`terraform import <address> test/p/c1`, then set the configuration to the platform's values. If it lists a " +
		"replace, applying deletes the cluster first, then creates it from this configuration."
	if diags.HasError() || diags.WarningsCount() != 1 {
		t.Fatalf("derived: diagnostics = %v, want one warning", diags)
	}
	if w := diags.Warnings()[0]; w.Summary() != "display_name differs from the platform's cluster" || w.Detail() != want {
		t.Fatalf("derived: warning = %q: %q, want %q", w.Summary(), w.Detail(), want)
	}
}

// Both CLIs fold warnings that share a summary, so each plan warning names
// its attribute, and a map of objects its key. The apply's errors aren't folded.
func TestPlainCreatePlanWarningsHaveTheirOwnSummaries(t *testing.T) {
	t.Parallel()
	drift := createDrift{kind: "cluster", planWarning: true, settable: func(string) bool { return true }}
	poolType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"node_count": tftypes.Number}}
	pools := func(a, b int64) tftypes.Value {
		pool := func(n int64) tftypes.Value {
			return tftypes.NewValue(poolType, map[string]tftypes.Value{"node_count": tftypes.NewValue(tftypes.Number, n)})
		}
		return tftypes.NewValue(tftypes.Map{ElementType: poolType}, map[string]tftypes.Value{"a": pool(a), "b": pool(b)})
	}
	typ := tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"display_name": tftypes.String, "description": tftypes.String, "node_pool": tftypes.Map{ElementType: poolType}}}
	value := func(s string, n int64) tftypes.Value {
		return tftypes.NewValue(typ, map[string]tftypes.Value{"display_name": str(s), "description": str(s), "node_pool": pools(n, n)})
	}
	names := []string{"description", "display_name", "node_pool"}
	var diags diag.Diagnostics
	drift.compare(&diags, value("a", 1), value("b", 2), names)
	var got []string
	for _, w := range diags.Warnings() {
		got = append(got, w.Summary())
	}
	want := []string{"description differs from the platform's cluster", "display_name differs from the platform's cluster",
		`node_pool["a"] differs from the platform's cluster`, `node_pool["b"] differs from the platform's cluster`}
	if diags.HasError() || !slices.Equal(got, want) {
		t.Fatalf("summaries = %q, want %q", got, want)
	}

	drift.planWarning = false
	diags = nil
	drift.compare(&diags, value("a", 1), value("b", 2), names)
	if diags.ErrorsCount() != 4 {
		t.Errorf("apply errors = %v, want 4", diags)
	}
	for _, d := range diags {
		if d.Summary() != "Configuration differs from the platform's cluster" {
			t.Errorf("apply summary = %q", d.Summary())
		}
	}
}

// An adopted object whose readback differs from the plan isn't recorded, so
// Terraform has no row to taint. One that matches is recorded as read.
func TestAnAdoptedDriftIsNotRecorded(t *testing.T) {
	t.Parallel()
	planned := testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test")
	for name, tc := range map[string]struct {
		key     createKey
		display string
		want    []string
	}{
		"matching": {key: createKey{id: "c1", token: "t", durableToken: true}},
		"configured token": {key: createKey{id: "c1", token: "t", durableToken: true}, display: "platform name",
			want: []string{"The platform has `display_name = \"platform name\"`. Set that in the configuration and plan again.",
				"its create token matches this configuration", "So nothing was recorded"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			state := tfsdk.State{Raw: planned.Raw.Copy(), Schema: planned.Schema}
			if tc.display != "" {
				if d := state.SetAttribute(context.Background(), path.Root("display_name"), types.StringValue(tc.display)); d.HasError() {
					t.Fatal(d)
				}
			}
			c := convergingCreate{key: tc.key, kind: "cluster"}
			var diags diag.Diagnostics
			refused := refuseAdoptedDrift(c, tfsdk.Plan(planned), &state, &diags)
			if refused != (tc.want != nil) || state.Raw.IsNull() != refused || diags.HasError() != refused {
				t.Fatalf("refused = %v, state null = %v, diagnostics %v", refused, state.Raw.IsNull(), diags)
			}
			containsAll(t, "the refusal", diagText(diags), tc.want...)
		})
	}
}
