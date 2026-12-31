package provider

import (
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestOwnershipFileStoreChangeRetry(t *testing.T) {
	t.Parallel()
	w := failedExpansion(t, "expansion-fails-once")
	w.cell.Live = ownership.FailedLater
	got := w.observe()
	if got.Exit != ownership.Succeeds || got.Sent != "update" || got.Row != ownership.Bound ||
		got.Object != ownership.Untouched || got.state != settledState {
		t.Fatalf("retry did not settle the same file store after one update: %+v", got)
	}
	if why := w.cell.Impossible(); why != "" {
		t.Errorf("the observed retry is excluded from the ownership table: %s", why)
	}
	want, _ := w.cell.End()
	if miss := w.differs(got, want); miss != "" {
		t.Errorf("the ownership table differs from the observed retry: %s", miss)
	}
}
