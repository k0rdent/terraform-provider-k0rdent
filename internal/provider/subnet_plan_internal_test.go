package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSubnetCreatePlanAndReadback(t *testing.T) {
	t.Parallel()
	null := tftypes.NewValue(stringList().Type(), nil)
	for _, tc := range []subnetCreatePlanCase{
		{name: "omitted exclusions in the reply", exclusion: null},
		{name: "empty exclusions in the reply", exclusion: null, reply: []string{}},
		{name: "explicit empty config with an omitted reply", configure: stringList(), exclusion: stringList()},
		{name: "explicit empty config with an empty reply", configure: stringList(), exclusion: stringList(), reply: []string{}},
		{name: "configured exclusions", configure: stringList("10.0.0.4"), exclusion: stringList("10.0.0.4"), reply: []string{"10.0.0.4"}},
		{name: "allocation enabled", allocate: tftypes.NewValue(tftypes.Bool, true), gateway: unknownString, exclusion: null},
		{name: "allocation and exclusions unknown", allocate: tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue), gateway: unknownString,
			configure: tftypes.NewValue(stringList().Type(), tftypes.UnknownValue), exclusion: tftypes.NewValue(stringList().Type(), tftypes.UnknownValue)},
	} {
		t.Run(tc.name, tc.check)
	}
}

func TestSubnetRefreshKeepsLegacyNullExcludeRanges(t *testing.T) {
	t.Parallel()
	platform, run := resumableRun(t, "subnet")
	platform.createState = "active"
	platform.setField("ipVersion", "IPV4")
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	prior := withValues(t, created.state, map[string]tftypes.Value{
		nameExcludeRanges: tftypes.NewValue(stringList().Type(), nil),
	})
	refreshed, private := run.read(prior, created.private)
	if !refreshed.Equal(prior) {
		t.Errorf("refresh changed legacy state:\n before: %s\n  after: %s", prior, refreshed)
	}
	plan := run.plan(refreshed, private)
	if !plan.state.Equal(prior) || len(plan.replace) != 0 {
		t.Errorf("plan after refresh changed legacy state: %s (replacements: %v)", plan.state, plan.replace)
	}
}

type subnetCreatePlanCase struct {
	name                 string
	allocate, gateway    tftypes.Value
	configure, exclusion tftypes.Value
	reply                []string
}

func (tc subnetCreatePlanCase) check(t *testing.T) {
	platform, run := resumableRun(t, "subnet")
	platform.createState = "active"
	if tc.reply != nil {
		platform.setField("excludeRanges", tc.reply)
	}
	nullString := tftypes.NewValue(tftypes.String, nil)
	want := map[string]tftypes.Value{"cluster_id": nullString, "exclude_ranges": tc.exclusion, "gateway": nullString}
	if tc.allocate.Type() != nil {
		run.config = withValues(t, run.config, map[string]tftypes.Value{subnetGatewayInput: tc.allocate})
		want["gateway"] = tc.gateway
	}
	if tc.configure.Type() != nil {
		run.config = withValues(t, run.config, map[string]tftypes.Value{"exclude_ranges": tc.configure})
	}
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	check := func(stage string, state tftypes.Value) {
		for attr, value := range want {
			if got := recoveryValue(t, state, attr); !got.Equal(value) {
				t.Errorf("%s %s = %v, want %v", stage, attr, got, value)
			}
		}
	}
	check("plan", planned.state)
	if !want["gateway"].IsKnown() {
		return
	}
	created := run.apply(t.Context(), null, planned)
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	check("apply", created.state)
	read, _ := run.read(created.state, created.private)
	check("read", read)
}
