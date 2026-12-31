package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// brokenService is a platform with one service that stops answering at its first
// DELETE. Everything else works.
type brokenService struct {
	t *testing.T
	// service is part of the paths that fail.
	service string
	// reads says that its reads still work.
	reads   bool
	down    func(since time.Duration) bool
	failing time.Time
	deleted map[string]bool
	// sent counts the requests of each object, by method.
	sent map[string]int
}

func (b *brokenService) RoundTrip(req *http.Request) (*http.Response, error) {
	reply := httptest.NewRecorder()
	withProjectHostingRegion(http.HandlerFunc(b.serve)).ServeHTTP(reply, req)
	return reply.Result(), nil
}

func (b *brokenService) serve(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	isDelete, hit := r.Method == http.MethodDelete, strings.Contains(r.URL.Path, b.service)
	b.sent[r.Method+" "+id]++
	if isDelete && hit && b.failing.IsZero() {
		b.failing = time.Now()
	}
	switch {
	case hit && (isDelete || !b.reads) && !b.failing.IsZero() && b.down(time.Since(b.failing)):
		w.WriteHeader(http.StatusBadGateway)
	case isDelete:
		b.deleted[id] = true
		w.WriteHeader(http.StatusNoContent)
	case b.deleted[id]:
		writeTestError(b.t, w, http.StatusNotFound, "fixture: gone")
	default:
		writeTestJSON(b.t, w, http.StatusOK, map[string]any{"id": id, "uid": identityHeld, "state": "active"})
	}
}

// destroys returns what destroys one object the way Terraform does with
// `-parallelism=1`. The transport waits between its own retries as it does in a run.
func (b *brokenService) destroys(t *testing.T) func(build func(*Meta) resource.Resource, id string) (failed bool) {
	t.Helper()
	b.t, b.deleted, b.sent = t, map[string]bool{}, map[string]int{}
	client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(newRateLimitTransport(b)))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Endpoint: "https://example.test", Region: "test", Project: "test", Wait: outageRun(time.Hour)}
	return func(build func(*Meta) resource.Resource, id string) bool {
		res := build(meta)
		raw, s := testValue(t, res, map[string]tftypes.Value{"id": str(id)})
		st := tfsdk.State{Raw: raw, Schema: s.Schema}
		resp := resource.DeleteResponse{State: st}
		res.Delete(t.Context(), heldDelete(t, st, identityHeld), &resp)
		return resp.Diagnostics.HasError()
	}
}

func outageFileStore(m *Meta) resource.Resource { return withMeta(&fileStoreResource{}, m) }

// Only one service is down, and Terraform deletes an object of another one after
// each of its objects. That the other delete works says nothing about the service,
// so its objects share one full wait. Each later one still gets at least the seven
// deletes that the initial release sent. If the reads fail too, no delete can go
// out, so the read gets as many tries as the initial release's read and delete had.
func TestOneFailingServiceHoldsTheRunOnce(t *testing.T) {
	t.Parallel()
	group, cluster := outageKinds["instance group"], outageKinds[nameCluster]
	for _, c := range []struct {
		name, service  string
		failing, other func(*Meta) resource.Resource
	}{
		{"file store", "/file-stores/", outageFileStore, group},
		{"instance group", "/instance-groups/", group, outageFileStore},
		{"cluster", "/clusters/", cluster, outageFileStore},
	} {
		for _, reads := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reads work %t", c.name, reads), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					b := &brokenService{service: c.service, reads: reads, down: func(time.Duration) bool { return true }}
					destroy, started := b.destroys(t), time.Now()
					for n := range 6 {
						began, id := time.Now(), fmt.Sprintf("failing-%d", n)
						if !destroy(c.failing, id) {
							t.Errorf("%s was deleted in an outage that doesn't end", id)
						}
						gets, deletes := b.sent["GET "+id], b.sent["DELETE "+id]
						t.Logf("%s: %s, %d reads, %d deletes", id, time.Since(began), gets, deletes)
						if n > 0 && (reads && deletes < 7 || !reads && gets+deletes < 14) {
							t.Errorf("%s got %d reads and %d deletes", id, gets, deletes)
						}
						if other := fmt.Sprintf("other-%d", n); destroy(c.other, other) {
							t.Errorf("%s was not deleted", other)
						}
					}
					took := time.Since(started)
					t.Logf("six objects of each kind, one after the other: %s", took)
					if took < longestOutage*9/10 || took > 5*longestOutage/2 {
						t.Errorf("the run took %s, want one full wait of %s and little more", took, longestOutage)
					}
				})
			})
		}
	}
}

// After a full outage, storage comes back while a later store waits for it.
func TestAFailingServiceThatComesBackSoonLosesNoStore(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := &brokenService{service: "/file-stores/", down: func(time.Duration) bool { return true }}
		destroy := b.destroys(t)
		if !destroy(outageFileStore, "first") {
			t.Fatal("the first store was deleted in the outage")
		}
		// Seven reads are one request's own tries.
		b.down = func(time.Duration) bool { return b.sent["GET second"] <= 7 }
		if destroy(outageFileStore, "second") {
			t.Error("the second store was not deleted, although storage answered its second request")
		}
	})
}

// Storage comes back, a file store's delete works, and storage fails again.
func TestAFailingServiceThatCameBackGetsItsOwnWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := &brokenService{service: "/file-stores/", down: func(since time.Duration) bool { return since < 12*time.Minute }}
		destroy := b.destroys(t)
		if !destroy(outageFileStore, "first") {
			t.Fatal("the first store was deleted in the outage")
		}
		<-time.After(5 * time.Minute)
		if destroy(outageFileStore, "second") {
			t.Fatal("the second store was not deleted after the outage")
		}
		b.failing, b.down = time.Time{}, outageUntil(8*time.Minute)
		if destroy(outageFileStore, "third") {
			t.Error("the third store didn't outlast an outage of eight minutes")
		}
	})
}
