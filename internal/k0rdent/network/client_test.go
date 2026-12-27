package network_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func TestNetworkClientUsesSharedReadRetriesAndWaits(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch calls.Add(1) {
		case 1:
			http.Error(w, "busy", http.StatusServiceUnavailable)
		case 2:
			_, _ = fmt.Fprint(w, `{"id":"fabric","type":"evpn","state":"creating","evpn":{"type":"l2vpn"}}`)
		case 3:
			_, _ = fmt.Fprint(w, `{"id":"fabric","type":"evpn","state":"active","evpn":{"type":"l2vpn"}}`)
		default:
			t.Error("unexpected extra poll")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	client, err := network.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	got, err := client.WaitForNetwork(ctx, "region", "project", "fabric", time.Millisecond)
	if err != nil || got.ID != "fabric" || got.State != "active" || calls.Load() != 3 {
		t.Fatalf("wait = %+v, %v, requests = %d", got, err, calls.Load())
	}
	if _, ok := got.AsEVPN(); !ok {
		t.Error("EVPN accessor refused the matching variant")
	}
	if _, ok := got.AsNVLink(); ok {
		t.Error("NVLink accessor accepted the wrong variant")
	}
}

func TestNetworkClientRefusesMissingKindsAndReturnsSafeFailureValues(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("X-Request-ID", "odd-network")
		_, _ = fmt.Fprint(w, "<html>unexpected</html>")
	}))
	client, err := network.New(server.URL)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	defer server.Close()
	for _, body := range []string{`null`, `{}`, `{"type":"future"}`} {
		var request k0rdent.NetworkCreateRequest
		if err := json.Unmarshal([]byte(body), &request); err != nil {
			t.Fatal(err)
		}
		result, err := client.CreateNetwork(t.Context(), "region", "project", request)
		var typed *k0rdent.APIError
		if !errors.As(err, &typed) || typed.Operation != "createNetwork" || typed.StatusCode != 0 ||
			result.Decoded() || result.Value.ID != "" || result.Answer.HTTP != nil {
			t.Fatalf("create with %s: %+v, %v", body, result, err)
		}
		if _, ok := result.Value.AsEVPN(); ok {
			t.Fatal("failed create supplied an EVPN variant")
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("invalid creates sent %d requests", got)
	}
	result, err := client.GetNetwork(t.Context(), "region", "project", "fabric")
	var typed *k0rdent.APIError
	if !errors.As(err, &typed) || typed.Operation != "getNetwork" || typed.StatusCode != http.StatusOK ||
		typed.RequestID != "odd-network" || result.Decoded() || result.Value.ID != "" {
		t.Fatalf("HTML get: %+v, %v", result, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err = client.GetNetwork(ctx, "region", "project", "fabric")
	if !errors.Is(err, context.Canceled) || result.Decoded() || result.Value.Known() || result.Answer.HTTP != nil {
		t.Fatalf("canceled get: %+v, %v", result, err)
	}
}

func TestNetworkClientSharesPagingAndKeepsVariants(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		query := req.URL.Query()
		if query.Get("vpc") != "fabric-vpc" {
			t.Errorf("VPC filter lost in %s", req.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		switch query.Get("offset") {
		case "0":
			_, _ = fmt.Fprint(w, `{"offset":0,"limit":1,"totalCount":2,"networks":[{"id":"first","type":"evpn"}]}`)
		case "1":
			_, _ = fmt.Fprint(w, `{"offset":1,"limit":1,"totalCount":2,"networks":[{"id":"second","type":"future","extra":"saved"}]}`)
		default:
			t.Errorf("unexpected offset in %s", req.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := network.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for view, err := range client.AllNetworks(t.Context(), "region", "project", &k0rdent.ListNetworksParams{Vpc: new("fabric-vpc")}) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, view.ID)
		if view.ID == "second" {
			body := view.OriginalJSON()
			if view.Known() || string(body) != `{"id":"second","type":"future","extra":"saved"}` {
				t.Fatalf("unknown variant = %s", body)
			}
		}
	}
	if !slices.Equal(ids, []string{"first", "second"}) {
		t.Fatalf("listed IDs = %v", ids)
	}
}

func TestListNetworksRejectsAMalformedVariantBeforeReturningThePage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "malformed-page")
		_, _ = fmt.Fprint(w, `{"offset":0,"limit":2,"totalCount":2,"networks":[{"id":"valid","type":"evpn"},{"id":"bad","type":"evpn","mtu":"wide"}]}`)
	}))
	defer server.Close()
	client, err := network.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.ListNetworks(t.Context(), "region", "project", nil)
	var typed *k0rdent.APIError
	if !errors.As(err, &typed) || typed.Operation != "listNetworks" || typed.StatusCode != http.StatusOK ||
		typed.RequestID != "malformed-page" || result.Decoded() || len(result.Value.Networks) != 0 {
		t.Fatalf("malformed list returned %+v, %v", result, err)
	}
}

func TestListSubnetsRejectsAMissingCollection(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"missing", `{}`},
		{"null", `{"subnets":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client, err := network.New(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListSubnets(t.Context(), "region", "project", "fabric", nil)
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "listSubnets" || failure.Message != "response is missing required array subnets" ||
				page.GetJSON200() != nil {
				t.Fatalf("list returned %+v, %v", page, err)
			}
		})
	}
}

func TestEffectiveReportRetainsHTTPOutcomeForTerraform(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantError  bool
	}{
		{"another object", `{"object":{"kind":"cluster","id":"other"},"vpcs":[]}`, http.StatusOK, true},
		{"backend refusal", `{"error":{"code":403,"message":"refused"}}`, http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-Id", "effective-report")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client, err := network.New(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			params := &k0rdent.ListSecurityGroupsEffectiveParams{ObjectKind: "cluster", ObjectId: "requested"}
			report, err := client.ListSecurityGroupsEffective(t.Context(), "region", "project", params)
			resp, raw := report.HTTPResult()
			if resp == nil || resp.StatusCode != tc.status || k0rdent.RequestIDFromHeader(resp.Header) != "effective-report" ||
				string(raw) != tc.body || report.GetJSON200() != nil {
				t.Fatalf("report = %+v, response = %+v, body = %s, error = %v", report, resp, raw, err)
			}
			if tc.wantError {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listSecurityGroupsEffective" || failure.Message != "effective security group report is for a different object" {
					t.Fatalf("invalid report returned %v", err)
				}
			} else if err != nil {
				t.Fatalf("backend refusal returned %v", err)
			}
		})
	}
}

func TestNetworkCatalogKeepsRowErrorsAndChecksTheWholePage(t *testing.T) {
	const local = `{"id":"bad","type":"evpn","mtu":"wide"}`
	const foreign = `{"id":"bad","type":"evpn","mtu":"wide","selfLink":"/v1/regions/region/projects/other/networking/networks/bad"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "catalog-page")
		row := local
		if req.URL.Query().Get("vpc") == "foreign" {
			row = foreign
		}
		_, _ = fmt.Fprintf(w, `{"offset":0,"limit":3,"totalCount":3,"networks":[{"id":"valid","type":"evpn"},{"id":"new","type":"future"},%s]}`, row)
	}))
	defer server.Close()
	client, err := network.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	catalog := network.Catalog{Client: client}
	page, err := catalog.ListNetworks(t.Context(), "region", "project", nil)
	if err != nil || len(page.Networks) != 3 || page.TotalCount == nil || *page.TotalCount != 3 {
		t.Fatalf("catalog page = %+v, %v", page, err)
	}
	if row := page.Networks[0]; row.ID != "valid" || row.Err != nil {
		t.Fatalf("valid row = %+v", row)
	}
	if row := page.Networks[1]; row.ID != "" || !errors.Is(row.Err, network.UnknownFabricError("future")) {
		t.Fatalf("unknown row = %+v", row)
	}
	if row := page.Networks[2]; row.ID != "" || !errors.As(row.Err, new(*json.UnmarshalTypeError)) {
		t.Fatalf("unreadable row = %+v", row)
	}
	if rows, err := network.SelectCatalogByID(page.Networks, true); rows != nil || !errors.Is(err, network.UnknownFabricError("future")) {
		t.Fatalf("tenant selection hid an unreadable row: %+v, %v", rows, err)
	}
	page, err = catalog.ListNetworks(t.Context(), "region", "project", &k0rdent.ListNetworksParams{Vpc: new("foreign")})
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) || apiErr.Operation != "listNetworks" || apiErr.RequestID != "catalog-page" || len(page.Networks) != 0 {
		t.Fatalf("foreign row returned %+v, %v", page, err)
	}
}

func TestNetworkCatalogWalkPreservesServiceOrderForInventory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		query := req.URL.Query()
		switch {
		case query.Get("offset") == "0" && query.Get("limit") == "2":
			_, _ = fmt.Fprint(w, `{"offset":0,"limit":2,"totalCount":3,"networks":[{"id":"z","type":"evpn"},{"id":"b","type":"nvlink","clusterId":"owner"}]}`)
		case query.Get("offset") == "2" && query.Get("limit") == "2":
			_, _ = fmt.Fprint(w, `{"offset":2,"limit":2,"totalCount":3,"networks":[{"id":"a","type":"infiniband"}]}`)
		default:
			t.Errorf("unexpected catalog page request %s", req.URL.RawQuery)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := network.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	catalog := network.Catalog{Client: client}
	read := network.CatalogReader(func(ctx context.Context, params *k0rdent.ListNetworksParams) (fabric.InventoryPage[network.CatalogEntry], error) {
		return catalog.ListNetworks(ctx, "region", "project", params)
	})
	rows, stable, err := read.All(t.Context(), 2, 2, 1)
	if err != nil || !stable || len(rows) != 3 || rows[0].ID != "z" || rows[1].ID != "b" || rows[2].ID != "a" {
		t.Fatalf("catalog rows = %+v, stable = %t, error = %v", rows, stable, err)
	}
	tenant, err := network.SelectCatalogByID(rows, true)
	if err != nil || len(tenant) != 2 || tenant[0].ID != "a" || tenant[1].ID != "z" {
		t.Fatalf("tenant rows = %+v, error = %v", tenant, err)
	}
}
