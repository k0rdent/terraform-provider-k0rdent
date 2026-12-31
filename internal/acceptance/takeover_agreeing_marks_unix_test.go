//go:build unix

package acceptance

import (
	"net/http"
	"testing"
)

func TestAccAddressLoss_AgreeingMarksPlainApply(t *testing.T) {
	fakeOnly(t, "it resumes a stopped replacement against the fake")
	t.Parallel()
	const id = "acc-address-loss-agreeing-marks"
	tc := orderedRowKinds(id)[0]
	r := newOrderedRows(t, tc)
	address := tc.resource + ".test"
	r.c.addEnv("TF_VAR_create_token", id)
	base := orderedReplacementConfig(tc, id, "")
	r.c.write(base)
	r.c.must("apply", "-auto-approve", serialRows)
	r.recordObject(tc.collection, address)
	r.c.must("apply", "-auto-approve", serialRows, "-replace="+address)
	leaveSplitDeposed(t, r.c, base, address, "apply", serialRows)
	checkMarkOrder(t, takeoverRowPrivate(t, r.c, address, true), takeoverRowPrivate(t, r.c, address, false))

	before := len(r.recorder.snapshot())
	out := r.c.must("apply", "-auto-approve", serialRows)
	mustSay(t, "the recovery plan", out, address+" will be updated in-place", "deposed object")
	for _, request := range r.recorder.snapshot()[before:] {
		if request.path == r.api && request.method != http.MethodGet {
			t.Errorf("recovery sent %s %s", request.method, request.path)
		}
	}
	r.requireKept()
	r.requireBoundUID(address, r.uid)
	if rows := r.c.rowsAt(address); len(rows) != 1 {
		t.Fatalf("recovery left %d rows, want one", len(rows))
	}
	r.c.must("plan", "-detailed-exitcode", serialRows)
	r.destroys("serial-no-refresh")
	r.requireDeletes(1)
}
