package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestTakeoverBindingRemovalWarning(t *testing.T) {
	configSchema := schema.Schema{Attributes: map[string]schema.Attribute{
		nameSecurityGroups: schema.ListAttribute{Optional: true, ElementType: types.StringType},
	}}
	object := tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		nameSecurityGroups: tftypes.List{ElementType: tftypes.String},
	}}
	for _, tc := range []struct {
		name       string
		configured any
		planned    any
		have       []string
		want       string
	}{
		{"unknown planned value", []any{"other"}, tftypes.UnknownValue, []string{"held"}, ""},
		{"unknown configured value", tftypes.UnknownValue, []any{"other"}, []string{"held"}, ""},
		{"omitted", nil, nil, []string{"held"}, ""},
		{"explicit empty restores default", []any{}, []any{}, []string{"held"}, "held"},
		{"default only", []any{"other"}, []any{"other"}, []string{"default"}, ""},
		{"tenant group and default", []any{"other"}, []any{"other"}, []string{"default", "held"}, "held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			config := tfValue(t, "", object, map[string]any{nameSecurityGroups: tc.configured})
			planned := tfValue(t, "", object, map[string]any{nameSecurityGroups: tc.planned})
			p := &plannedCreate{
				config: tfsdk.Config{Schema: configSchema, Raw: config},
				plan:   tfsdk.Plan{Schema: configSchema, Raw: planned},
			}
			var groups types.List
			if ds := p.plan.GetAttribute(ctx, path.Root(nameSecurityGroups), &groups); ds.HasError() {
				t.Fatal(ds)
			}
			var ds diag.Diagnostics
			warnVPCBindingRemovals(ctx, p, "example", tc.have, bindingPlanDefault{id: "default", state: defaultGroupPresent}, groups, &ds)
			if tc.want == "" {
				if len(ds) != 0 {
					t.Fatalf("want no warning, got %v", ds)
				}
				return
			}
			warnings := ds.Warnings()
			if ds.HasError() || len(warnings) != 1 {
				t.Fatalf("want one warning, got %v", ds)
			}
			for _, text := range []string{tc.want, nameSecurityGroups, "example", "lists a create for `k0rdent_vpc_security_groups`", "configuration to keep"} {
				if !strings.Contains(warnings[0].Detail(), text) {
					t.Errorf("warning omits %q: %s", text, warnings[0].Detail())
				}
			}
		})
	}
}

func TestTakeoverBindingPlanWithUnreadableCatalog(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		have, want []any
		removed    []string
	}{
		{"restore default", []any{"guard", othersGroup}, []any{}, []string{"guard", othersGroup}},
		{"attach tenant group", []any{}, []any{"guard"}, []string{"vpc-owner-"}},
		{"keep all groups", []any{"guard", othersGroup}, []any{"guard", othersGroup}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := ownership.VPCSecurityGroups
			w := start(t, kind, ownership.NoRow, ownership.Ready, ownership.NoProof)
			w.securityGroup("extra")
			w.p.must(http.MethodPost, w.path(), map[string]any{"securityGroups": tc.have})
			w.p.await(w.path(), settledState)
			w.config[nameSecurityGroups] = tc.want
			w.p.failing = func(path string) int {
				if strings.HasSuffix(path, "/security-groups") {
					return http.StatusForbidden
				}
				return 0
			}
			core := w.core()
			run := core.start()
			var result coreRun
			if !core.check(run, &result) {
				t.Fatalf("validation failed: %v", result.planErrs)
			}
			if _, ok := core.plan(run, nil, &result); !ok {
				t.Fatalf("plan failed: %v", result.planErrs)
			}
			var removal []string
			for _, warning := range result.planWarns {
				if strings.HasPrefix(warning, takeoverRemovalSummary) {
					removal = append(removal, warning)
				}
			}
			if len(tc.removed) == 0 {
				if len(removal) != 0 {
					t.Fatalf("want no removal warning, got %q", removal)
				}
				return
			}
			if len(removal) != 1 {
				t.Fatalf("want one removal warning, got %q", result.planWarns)
			}
			for _, want := range append(tc.removed, "couldn't tell which group is the platform's default") {
				if !strings.Contains(removal[0], want) {
					t.Errorf("warning omits %q: %s", want, removal[0])
				}
			}
			if strings.Contains(removal[0], "configuration") {
				t.Errorf("warning advises configuring a possible default group: %s", removal[0])
			}
		})
	}
}
