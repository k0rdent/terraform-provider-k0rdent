package fake

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const inventoryProject = "example"

func inventoryFake(t *testing.T, wrap func(http.Handler) http.Handler) *k0rdent.ClientWithResponses {
	t.Helper()
	s := newState()
	mux := http.NewServeMux()
	s.routesWith(mux, s.gateway)
	srv := httptest.NewServer(wrap(mux))
	t.Cleanup(srv.Close)
	c, err := k0rdent.New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDestroyInventoryNamesTheLeftover(t *testing.T) {
	t.Parallel()
	c := inventoryFake(t, func(h http.Handler) http.Handler { return h })
	check := func() error {
		return realapi.CheckDestroyedProject(t.Context(), c, projectRegion, inventoryProject)
	}
	if err := check(); err != nil {
		t.Fatalf("empty project: %v", err)
	}
	body := strings.NewReader(`{"id":"made-outside-terraform","type":"evpn","evpn":{"type":"l2"}}`)
	resp, err := c.CreateNetworkWithBody(t.Context(), projectRegion, inventoryProject, "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create network: %s", resp.Status)
	}
	err = check()
	if err == nil || !strings.Contains(err.Error(), "networks made-outside-terraform") {
		t.Fatalf("want the leftover network named, got %v", err)
	}
}

func TestDestroyInventoryNamesTheFailedList(t *testing.T) {
	t.Parallel()
	c := inventoryFake(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/storage/file-stores") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	err := realapi.CheckDestroyedProject(t.Context(), c, projectRegion, inventoryProject)
	if err == nil || !strings.Contains(err.Error(), "storage/file-stores") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want the refused file-store list named, got %v", err)
	}
}

func TestDestroyInventoryReadsLaterPages(t *testing.T) {
	t.Parallel()
	cursorReads := 0
	c := inventoryFake(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch {
			case strings.HasSuffix(r.URL.Path, "/networking/networks"):
				q.Set("limit", "1")
			case strings.HasSuffix(r.URL.Path, "/storage/file-stores"):
				q.Set("pageSize", "1")
				if q.Get("pageToken") != "" {
					cursorReads++
				}
			}
			r.URL.RawQuery = q.Encode()
			h.ServeHTTP(w, r)
		})
	})
	for i := range 3 {
		body := strings.NewReader(fmt.Sprintf(`{"id":"extra-%d","type":"evpn","evpn":{"type":"l2"}}`, i))
		resp, err := c.CreateNetworkWithBody(t.Context(), projectRegion, inventoryProject, "application/json", body)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create network: %s", resp.Status)
		}
	}
	for i := range 3 {
		body := strings.NewReader(fmt.Sprintf(`{"id":"extra-%d","shareType":"general","capacityGiB":10}`, i))
		resp, err := c.CreateFileStoreWithBody(t.Context(), projectRegion, inventoryProject, "application/json", body)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create file store: %s", resp.Status)
		}
	}
	err := realapi.CheckDestroyedProject(t.Context(), c, projectRegion, inventoryProject)
	for i := range 3 {
		for _, kind := range []string{"networks", "file-stores"} {
			if want := fmt.Sprintf("%s extra-%d", kind, i); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want %s across three pages, got %v", want, err)
			}
		}
	}
	if cursorReads != 2 {
		t.Fatalf("file-store cursor reads = %d, want two", cursorReads)
	}
}
