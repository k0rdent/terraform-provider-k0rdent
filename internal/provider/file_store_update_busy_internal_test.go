package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// busyStore is a store that reads `creating` until it has been read `creating` times
// and then settles `active` under a new etag, as a store another run is still
// creating does. A PATCH is refused with CONFLICT_IN_USE while it's
// `creating`, with CONFLICT_VERSION when it carries an etag other than the
// current one, and taken otherwise.
type busyStore struct {
	api      *storeAPI
	creating int
	// settlesAs is the store as it reads once settled, before the etag.
	settlesAs map[string]any
	// inUseWhileActive is how many PATCHes an `active` store refuses with
	// CONFLICT_IN_USE first, as one whose quota accounting is settling does.
	inUseWhileActive int
	// activeRefusal, when set, is the body of those refusals instead.
	activeRefusal string
}

func newBusyStore(t *testing.T, creating int) *busyStore {
	b := &busyStore{creating: creating, settlesAs: fileStoreBody("active")}
	// The store becomes busy between the final active read and PATCH.
	b.api = &storeAPI{get: func(n int) map[string]any {
		if len(b.api.patches) == 0 && creating > 0 {
			return fileStoreBody("active")
		}
		return b.read(n)
	}}
	b.api.patch = func(w http.ResponseWriter) {
		sent := b.api.patches[len(b.api.patches)-1]
		if len(b.api.patches) == 1 && b.creating > 0 {
			b.creating += b.api.reads
		}
		now := b.read(b.api.reads)
		switch {
		case now["state"] != "active":
			refuse(t, w, `{"error":{"code":409,"message":"the store is creating and does not accept updates",`+
				`"details":[{"reason":"CONFLICT_IN_USE"}]}}`)
		case b.inUseWhileActive > 0 && b.activeRefusal != "":
			b.inUseWhileActive--
			refuse(t, w, b.activeRefusal)
		case b.inUseWhileActive > 0:
			b.inUseWhileActive--
			refuse(t, w, `{"error":{"code":409,"message":"a capacity change is still settling",`+
				`"details":[{"reason":"CONFLICT_IN_USE"}]}}`)
		case sent["etag"] != nil && sent["etag"] != now["etag"]:
			refuse(t, w, `{"error":{"code":409,"message":"the store changed since it was read",`+
				`"details":[{"reason":"CONFLICT_VERSION"}]}}`)
		default:
			if err := json.NewEncoder(w).Encode(now); err != nil {
				t.Errorf("write: %v", err)
			}
		}
	}
	return b
}

func (b *busyStore) read(reads int) map[string]any {
	if reads < b.creating {
		return fileStoreBody("creating") // etag e1
	}
	out := map[string]any{}
	for k, v := range b.settlesAs {
		out[k] = v
	}
	out["etag"] = "e2"
	return out
}

func refuse(t *testing.T, w http.ResponseWriter, body string) {
	w.WriteHeader(http.StatusConflict)
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write: %v", err)
	}
}

func (a *storeAPI) etags() []any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []any{}
	for _, p := range a.patches {
		out = append(out, p["etag"])
	}
	return out
}

func updateBusyStore(t *testing.T, b *busyStore, timeout time.Duration) (*fileStoreResource, []string) {
	t.Helper()
	return updateBusyStoreWithMeta(t, testClusterMeta(t, b.api.serve(t).URL, timeout))
}

func updateBusyStoreWithMeta(t *testing.T, meta *Meta) (*fileStoreResource, []string) {
	t.Helper()
	r := withMeta(&fileStoreResource{}, meta)
	resp := runFileStoreUpdate(r, t, map[string]tftypes.Value{
		"etag": str("e1"), "state": str("creating"),
	}, map[string]tftypes.Value{"etag": str("e1"), "description": str("later")})
	var errs []string
	for _, d := range resp.Diagnostics.Errors() {
		errs = append(errs, d.Summary()+"\n"+d.Detail())
	}
	return r, errs
}

// An update that meets a store still `creating` waits for it to settle and
// sends the update again, with the etag the settled store reads. The etag
// state held was read while the store was `creating`, and the platform would
// refuse it as a concurrent edit.
func TestFileStoreUpdateWaitsForACreatingStore(t *testing.T) {
	b := newBusyStore(t, 3)
	if _, errs := updateBusyStore(t, b, time.Minute); len(errs) > 0 {
		t.Fatalf("Update: %v", errs)
	}
	if got := b.api.etags(); len(got) != 2 || got[0] != "e1" || got[1] != "e2" {
		t.Errorf("PATCHes carried etags %v, want e1, then e2 once the store settled", got)
	}
}

// Something else changed the store while the update waited. Its etag moved
// for a reason that isn't the settle, so the update goes with the etag state
// holds, and the platform refuses it as the concurrent edit it is.
func TestFileStoreUpdateAfterAWaitKeepsTheEtagWhenTheStoreChanged(t *testing.T) {
	b := newBusyStore(t, 3)
	b.settlesAs["description"] = "someone else's"
	_, errs := updateBusyStore(t, b, time.Minute)
	if len(errs) == 0 {
		t.Fatal("an update over a concurrent edit reported success")
	}
	if !strings.Contains(errs[0], "the store changed since it was read") {
		t.Errorf("the error isn't the platform's refusal of the stale etag:\n%s", errs[0])
	}
	if got := b.api.etags(); len(got) != 2 || got[1] != "e1" {
		t.Errorf("PATCHes carried etags %v, want the second to keep e1", got)
	}
}

// A store that is still `creating` when the update timeout runs out is
// reported with the platform's refusal and what the wait was for.
func TestFileStoreUpdateReportsAStoreThatOutlastsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBusyStore(t, 1<<30)
		meta := &Meta{Client: testHandlerClient(t, b.api.handler(t)), Region: "test", Project: "test",
			Wait: waitConfig{Timeout: 50 * time.Millisecond, Interval: 5 * time.Millisecond}}
		_, errs := updateBusyStoreWithMeta(t, meta)
		if len(errs) == 0 {
			t.Fatal("an update that never got through reported success")
		}
		for _, want := range []string{"409", "CONFLICT_IN_USE", "creating", "settle"} {
			if !strings.Contains(errs[0], want) {
				t.Errorf("the error doesn't say %q:\n%s", want, errs[0])
			}
		}
		if got := len(b.api.etags()); got != 1 {
			t.Errorf("%d PATCHes, want the one refused", got)
		}
	})
}

// The contract's other unsettled CONFLICT_IN_USE, a capacity change still
// settling its quota accounting, comes from a store that reads `active`. It is
// sent once more, and a second such refusal is the answer.
func TestFileStoreUpdateSendsOnceMoreWhenAnActiveStoreIsInUse(t *testing.T) {
	for _, tc := range []struct {
		refusals, patches int
		fails             bool
	}{
		{refusals: 1, patches: 2},
		{refusals: 2, patches: 2, fails: true},
	} {
		b := newBusyStore(t, 0)
		b.inUseWhileActive = tc.refusals
		_, errs := updateBusyStore(t, b, time.Minute)
		if (len(errs) > 0) != tc.fails {
			t.Errorf("%d refusals: errors %v, want failure %v", tc.refusals, errs, tc.fails)
		}
		if got := len(b.api.etags()); got != tc.patches {
			t.Errorf("%d refusals: %d PATCHes, want %d", tc.refusals, got, tc.patches)
		}
	}
}

// A store being deleted doesn't come back, so nothing is waited for.
func TestFileStoreUpdateDoesNotWaitOnADeletingStore(t *testing.T) {
	b := newBusyStore(t, 0)
	b.api.get = func(int) map[string]any { return fileStoreBody("deleting") }
	_, errs := updateBusyStore(t, b, time.Minute)
	if len(errs) == 0 || len(b.api.etags()) != 0 {
		t.Fatalf("known teardown: errors %v, writes %v", errs, b.api.etags())
	}
}

func TestFileStoreDeletionRacingWithPatch(t *testing.T) {
	b := newBusyStore(t, 1)
	b.settlesAs = fileStoreBody("deleting")
	_, errs := updateBusyStore(t, b, time.Minute)
	if len(errs) == 0 {
		t.Fatal("an update of a store being deleted reported success")
	}
	if got := len(b.api.etags()); got != 1 {
		t.Errorf("%d PATCHes, want the one refused", got)
	}
}

// The wait sits in front of the 422 handling and doesn't add to it. A drift
// re-send refused with 422 after the wait is sent once more without
// `consumers`, as without the wait, and that one carries the settled etag too.
func TestFileStoreUpdateWaitsThenSettlesARefusedResendAsBefore(t *testing.T) {
	b := newBusyStore(t, 3)
	b.settlesAs["consumers"] = []any{map[string]any{
		"type": "instanceGroup", "ref": "trainers", "accessLevel": "rw",
		"network": map[string]any{"type": "ethernet"},
	}}
	settled := b.api.patch
	b.api.patch = func(w http.ResponseWriter) {
		sent := b.api.patches[len(b.api.patches)-1]
		if _, resend := sent["consumers"]; resend && len(b.api.patches) > 1 && b.read(b.api.reads)["state"] == "active" {
			unprocessable(t, w)
			return
		}
		settled(w)
	}
	resp := updateWithPrivate(t, b.api.serve(t).URL, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %v", resp.Diagnostics.Errors())
	}
	if got := b.api.etags(); len(got) != 3 || got[0] != "e1" || got[1] != "e2" || got[2] != "e2" {
		t.Errorf("PATCHes carried etags %v, want e1 refused while creating, then e2 twice", got)
	}
	if !hasWarning(resp.Diagnostics, "a member cannot be vouched for") {
		t.Errorf("the 422 isn't reported as the re-send's: %v", resp.Diagnostics)
	}
}

// The detach before a delete is the same PATCH, refused for the same causes.
// A store whose quota accounting is still settling refuses it with
// CONFLICT_IN_USE, which clears shortly, so the destroy sends it once more
// rather than failing.
func TestFileStoreDestroySendsTheDetachOnceMoreWhenTheStoreIsInUse(t *testing.T) {
	for _, tc := range []struct {
		refusals, patches int
		fails             bool
	}{
		{refusals: 1, patches: 2},
		{refusals: 2, patches: 2, fails: true},
	} {
		checkFileStoreDetachRetry(t, tc.refusals, tc.patches, tc.fails)
	}
}

func checkFileStoreDetachRetry(t *testing.T, refusals, wantPatches int, fails bool) {
	t.Helper()
	patched, remaining := false, refusals
	api := &storeAPI{
		get: func(int) map[string]any {
			if patched {
				return fileStoreBody("active")
			}
			return withConsumers("active", "10.0.0.31")
		},
		remove: accepted,
	}
	api.patch = func(w http.ResponseWriter) {
		if remaining > 0 {
			remaining--
			refuse(t, w, `{"error":{"code":409,"message":"a capacity change is still settling",`+
				`"details":[{"reason":"CONFLICT_IN_USE"}]}}`)
			return
		}
		patched = true
		if err := json.NewEncoder(w).Encode(fileStoreBody("active")); err != nil {
			t.Errorf("write: %v", err)
		}
	}
	resp := deleteFileStore(t, api.serve(t).URL, map[string]tftypes.Value{
		"state": str("active"), "consumers": consumersValue(t, &fileStoreResource{}, "10.0.0.31"),
	})
	if resp.Diagnostics.HasError() != fails {
		t.Errorf("%d refusals: errors %v, want failure %v", refusals, resp.Diagnostics.Errors(), fails)
	}
	if got := len(api.patches); got != wantPatches {
		t.Errorf("%d refusals: %d PATCHes, want %d", refusals, got, wantPatches)
	}
	if deleted := len(api.query) > 0; deleted == fails {
		t.Errorf("%d refusals: DELETE sent %v", refusals, deleted)
	}
}

func TestFileStoreCreatingAtPreflight(t *testing.T) {
	b := newBusyStore(t, 4)
	b.api.get = b.read
	// This time the store is already busy at preflight. There is no
	// refused PATCH, and the first write must use the settled ETag.
	b.api.patch = func(w http.ResponseWriter) {
		if b.api.reads < b.creating {
			t.Error("PATCH while creating")
		}
		writeJSON(w, b.read(b.api.reads))
	}
	if _, errs := updateBusyStore(t, b, time.Minute); len(errs) > 0 {
		t.Fatalf("update: %v", errs)
	}
	if got := b.api.etags(); len(got) != 1 || got[0] != "e2" {
		t.Fatalf("PATCH etags %v, want only e2", got)
	}
}

func TestFileStoreDetachAfterTerminalExpansionFailure(t *testing.T) {
	api := &storeAPI{remove: accepted}
	api.get = func(int) map[string]any {
		out := fileStoreBody("active")
		if len(api.patches) == 0 {
			out = withConsumers("active", "10.0.0.31")
		}
		out["stateReason"] = "STORAGE_ERROR"
		out["reconciling"] = true
		return out
	}
	api.patch = func(w http.ResponseWriter) { writeJSON(w, api.get(0)) }
	resp := deleteFileStore(t, api.serve(t).URL, map[string]tftypes.Value{"state": str("active")})
	if resp.Diagnostics.HasError() || len(api.patches) != 1 || !strings.Contains(strings.Join(api.calls, " "), "PATCH GET GET GET DELETE") {
		t.Fatalf("cleanup: %v, requests %v", resp.Diagnostics, api.calls)
	}
}

// The store grew while the update waited out a refusal. The planned size would
// now shrink a settled store, so it isn't sent again.
func TestFileStoreUpdateIsNotSentAgainOverAGrownStore(t *testing.T) {
	b := newBusyStore(t, 3)
	b.settlesAs["capacityGiB"] = 200
	_, errs := updateBusyStore(t, b, time.Minute)
	if len(errs) != 1 || !strings.Contains(errs[0], "has 200 GiB of capacity and the plan asks for 100 GiB") || !strings.Contains(errs[0], "Nothing was changed") {
		t.Errorf("the update over a grown store reported %v", errs)
	}
	if got := b.api.etags(); len(got) != 1 {
		t.Errorf("%d PATCHes, want only the refused one", len(got))
	}
}

// TestFileStoreUpdateIgnoresARecordedEarlierSize checks that the provider
// sends the requested size regardless of any pre-expansion size in
// legacy private data.
func TestFileStoreUpdateIgnoresARecordedEarlierSize(t *testing.T) {
	failed := fileStoreBody("active")
	failed["reconciling"], failed["stateReason"] = true, "STORAGE_ERROR"
	api := &storeAPI{}
	api.get = func(int) map[string]any {
		if len(api.patches) == 0 {
			return failed
		}
		done := fileStoreBody("active")
		done["capacityGiB"] = 50
		return done
	}
	api.patch = func(w http.ResponseWriter) { writeJSON(w, api.get(0)) }
	resp := updateDrifted(t, api.serve(t).URL, map[string]string{"stopped_change": "true", "undelivered_from": "80"}, 50)
	if resp.Diagnostics.HasError() || len(api.patches) != 1 || api.patches[0]["capacityGiB"] != float64(50) {
		t.Errorf("sent %v and reported %v", api.patches, resp.Diagnostics.Errors())
	}
}
