package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// failedExpansion represents an active store from an earlier run with no state
// row. Its expansion to 2048 GiB failed.
func failedExpansion(t *testing.T, name string) *ownedWorld {
	t.Helper()
	w := start(t, ownership.FileStore, ownership.NoRow, ownership.Ready, ownership.UIDProof)
	w.p.must(http.MethodPatch, w.path(), map[string]any{"displayName": markerPrefix + name})
	w.p.must(http.MethodPatch, w.path(), map[string]any{"capacityGiB": 2048})
	for deadline := time.Now().Add(time.Minute); ; {
		_, raw := w.p.call(http.MethodGet, w.path(), nil)
		var store struct {
			State, StateReason string
			Operation          struct{ Status string }
		}
		if err := json.Unmarshal(raw, &store); err != nil {
			t.Fatal(err)
		}
		if store.State == settledState && store.Operation.Status == failedState {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("setup: the expansion didn't fail: %s", raw)
		}
	}
	w.set(map[string]any{nameCapacityGiB: 2048})
	w.p.forget()
	return w
}

// Only another update starts a failed change again, so waiting for the store
// first would stop every takeover at the same read.
func TestATakeoverRepairsAFailedExpansion(t *testing.T) {
	t.Parallel()
	w := failedExpansion(t, "expansion-fails-once")
	uid := w.uid
	w.applies()
	w.holds(uid)
	if got := w.sent(); got != "update" || w.live()["capacityGiB"] != 2048.0 {
		t.Errorf("sent %q, and the store has %v GiB", got, w.live()["capacityGiB"])
	}
	w.p.forget()
	if w.applies(); w.sent() != "" {
		t.Errorf("the next apply sent %q", w.sent())
	}
}

// A store whose repair fails too isn't recorded, and the next apply tries again.
func TestATakeoverRecordsNoStoreWhoseRepairFails(t *testing.T) {
	t.Parallel()
	w := failedExpansion(t, "expansion-fails")
	uid := w.uid
	for range 2 {
		w.p.forget()
		done := w.apply()
		if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil || w.sent() != "update" {
			t.Fatalf("want an error, no row and one update, sent %q: %+v", w.sent(), done)
		}
		w.keeps(uid)
	}
}

// A lost state must not let a smaller configured size reach a store whose last
// change failed. Nobody knows how much the store holds.
func TestATakeoverNeverShrinksAStoreWithAFailedExpansion(t *testing.T) {
	t.Parallel()
	w := failedExpansion(t, "expansion-fails-once")
	uid, size := w.uid, w.live()["capacityGiB"]
	w.set(map[string]any{nameCapacityGiB: 512})
	w.p.forget()
	done := w.apply()
	if len(done.planErrs) > 0 || done.row != nil || w.sent() != "" || w.live()["capacityGiB"] != size {
		t.Fatalf("want no row and no write, sent %q, the store has %v GiB: %+v", w.sent(), w.live()["capacityGiB"], done)
	}
	if said := fmt.Sprint(done.applyErrs); !strings.Contains(said, "never lowers its size") {
		t.Errorf("the apply said %s", said)
	}
	if said := fmt.Sprintf("%+v", done); !strings.Contains(said, "If this plan lists a create for it, apply refuses it") {
		t.Errorf("the plan gave no warning: %s", said)
	}
	w.keeps(uid)
}
