package region_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/region"
)

func TestListRegionsPreservesExplicitHosting(t *testing.T) {
	const body = `{"regions":[
		{"id":"west","type":"regional","hostsProjects":true},
		{"id":"edge","type":"new-tier","hostsProjects":false},
		{"id":"global","type":"global","hostsProjects":true}
	]}`
	client := regionClient(t, body)
	page, err := client.ListRegions(t.Context())
	if err != nil || len(page.Regions) != 3 {
		t.Fatalf("read returned %#v and %v", page, err)
	}
	if page.Regions[0].Id != "west" || page.Regions[1].Type != "new-tier" {
		t.Fatalf("server order or unknown region type lost: %#v", page.Regions)
	}
	if got := page.ProjectRegionIDs(); !slices.Equal(got, []string{"global", "west"}) {
		t.Fatalf("project regions = %v", got)
	}
	if hosts, found := page.ProjectHosting("edge"); hosts || !found {
		t.Fatalf("edge hosting = %v, found = %v", hosts, found)
	}
	if hosts, found := page.ProjectHosting("missing"); hosts || found {
		t.Fatalf("missing region hosting = %v, found = %v", hosts, found)
	}
	if hosts, found := page.ProjectHosting("global"); !hosts || !found {
		t.Fatalf("global hosting = %v, found = %v", hosts, found)
	}
}

func TestListRegionsRejectsIncompleteCatalog(t *testing.T) {
	for _, test := range []struct {
		name, reply string
	}{
		{"missing collection", `{}`},
		{"missing id", `{"regions":[{"type":"regional","hostsProjects":false}]}`},
		{"missing type", `{"regions":[{"id":"east","hostsProjects":false}]}`},
		{"missing hosting in second row", `{"regions":[{"id":"west","type":"regional","hostsProjects":true},{"id":"east","type":"regional"}]}`},
		{"null hosting", `{"regions":[{"id":"east","type":"regional","hostsProjects":null}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := regionClient(t, test.reply)
			page, err := client.ListRegions(t.Context())
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "listRegions" || failure.StatusCode != http.StatusOK ||
				failure.RequestID != "region-catalog" || page.Regions != nil {
				t.Fatalf("read returned %#v and %v", page, err)
			}
		})
	}
}

func regionClient(t *testing.T, body string) region.Catalog {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/regions" || req.URL.RawQuery != "" {
			t.Errorf("unexpected region list request %s", req.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "region-catalog")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return region.Catalog{Wire: wire}
}
