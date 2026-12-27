package provider

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSubnetCreateIPVersionReadback(t *testing.T) {
	for _, mode := range []string{"active", "interrupted", "missing state on final read"} {
		t.Run(mode, func(t *testing.T) {
			platform, run, reads := subnetIPVersionFixture(t, mode)
			null := tftypes.NewValue(run.obj, nil)
			plan := run.plan(null, nil)
			if v := recoveryValue(t, plan.state, nameIPVersion); !v.Equal(str("IPV4")) {
				t.Errorf("planned ip_version = %s, want IPV4", v)
			}
			var got applied
			if mode == "interrupted" {
				got = interruptApplyAfterReads(run, platform, null, plan, 1)
			} else {
				got = run.apply(t.Context(), null, plan)
			}
			checkSubnetIPVersionReadback(t, plan, got, mode, reads.Load())
		})
	}
}

func subnetIPVersionFixture(t *testing.T, mode string) (*slowPlatform, *protocolRun, *atomic.Int32) {
	t.Helper()
	k := pendingKinds()["subnet"]
	platform := &slowPlatform{t: t, id: "s1", body: k.body}
	var reads atomic.Int32
	platform.setAnswer(func(req *http.Request, body map[string]any) {
		if req.Method != http.MethodGet || body["state"] == "" {
			return
		}
		n := reads.Add(1)
		switch {
		case mode == "interrupted":
		case n == 1:
			platform.settle()
		case n == 2 || mode == "active":
			body["ipVersion"] = "IPV4"
		default:
			delete(body, "state")
		}
	})
	set := k.plan(t, k.build(&Meta{}))
	run := newProtocolRun(t, platform.serve().URL, subnetResourceSuffix, set, nil)
	return platform, run, &reads
}

func checkSubnetIPVersionReadback(t *testing.T, plan protoPlan, got applied, mode string, reads int32) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	if got.state.IsNull() {
		t.Fatalf("create did not record its ID: %v", errs)
	}
	v := recoveryValue(t, got.state, nameIPVersion)
	if mode == "interrupted" {
		// An interrupted create with a verified UID is kept untainted. A
		// result without an error must match the plan, so the row keeps the
		// planned family.
		if !keptInterrupt(got.diags) || !v.Equal(str("IPV4")) {
			t.Errorf("interrupted create returned ip_version %s and errors %v, want IPV4 and the kept warning", v, errs)
		}
		conforms(t, plan.state, got.state)
		return
	}
	if mode != "active" {
		if len(errs) == 0 || !v.IsNull() {
			t.Errorf("unconfirmed create returned ip_version %s and errors %v, want null and an error", v, errs)
		}
		return
	}
	if len(errs) > 0 || reads < 3 || !v.Equal(str("IPV4")) {
		t.Fatalf("successful create returned ip_version %s, %d reads and errors %v", v, reads, errs)
	}
	conforms(t, plan.state, got.state)
}
