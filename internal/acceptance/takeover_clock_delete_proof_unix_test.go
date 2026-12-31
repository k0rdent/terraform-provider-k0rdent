//go:build unix

package acceptance

import (
	"net/http"
	"testing"
)

// The kept row is planned after the removed one. Its warning can't change the
// delete that Terraform has already planned. This records the limit against the
// fake so the trace can be reproduced when the provider or CLI changes.
func TestAccTakeoverClock_SavedPlanDeleteTrace(t *testing.T) {
	fakeOnly(t, "it reproduces the documented delete against the fake")
	t.Parallel()
	const id = "acc-takeover-clock-delete-trace"
	tc := orderedRowKinds(id)[0]
	r := removeLaterRow(t, tc, id)
	a, b := tc.resource+".a", tc.resource+".b"
	setTakeoverClockMark(t, r.c, a, false, "20250101T000000.000000000-kept")
	markFromFastClock(t, r.c, b, false)
	plan := r.c.must("plan", serialRows, "-out=clock.tfplan")
	mustSay(t, "the plan", plan, b+" will be destroyed", "This plan can delete an object with two takeover marks")
	apply := r.c.must("apply", serialRows, "clock.tfplan")
	r.requireDeletes(1)
	status, _, err := readFake(r.api)
	if status != http.StatusNotFound || err != nil {
		t.Fatalf("reading %s after the saved apply returned %d, %v", r.api, status, err)
	}
	r.requireBoundUID(a, r.uid)
	t.Logf("saved apply exited 0, sent one DELETE and left %s holding UID %s after GET returned 404\n%s", a, r.uid, apply)
}
