package fabric_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
)

func TestCreateChoiceCarriesTheScopeOfTheSelectedFabric(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		request fabric.NetworkCreateRequest
	}{
		{fabric.KindEVPN, fabric.NewEVPNCreate(fabric.CreateOptions{ID: new("fabric")}, fabric.EVPNOptions{ServiceType: "l2vpn"})},
		{fabric.KindInfiniBand, fabric.NewInfiniBandCreate(fabric.CreateOptions{ID: new("fabric")}, fabric.InfiniBandOptions{PKey: new("0x01")})},
		{fabric.KindNVLink, fabric.NewNVLinkCreate(fabric.CreateOptions{ID: new("fabric")}, &fabric.NVLinkOptions{Partition: new("p1")})},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			body, err := json.Marshal(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err = json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{fabric.KindEVPN, fabric.KindInfiniBand, fabric.KindNVLink} {
				if _, present := fields[kind]; present != (kind == tc.kind) {
					t.Fatalf("fabric field %q present = %t in %s", kind, present, body)
				}
			}
			scope, err := fabric.ScopeOfNetworkCreate("region", "project", body)
			if want := (fabric.NetworkScope{Region: "region", Project: "project", ID: "fabric", Kind: tc.kind}); err != nil || scope != want {
				t.Fatalf("scope = %+v, %v, want %+v", scope, err, want)
			}
			answer := &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"X-Request-Id": {"fabric-create"}}}
			err = scope.Check("fabric", tc.kind, new("/v1/regions/region/projects/other/networking/networks/fabric"), behavior.Response{HTTP: answer}, "createNetwork")
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !fabric.IsNetworkScopeMismatch(err) || !ok || failure.StatusCode != http.StatusCreated || failure.RequestID != "fabric-create" {
				t.Fatalf("foreign receipt = %v", err)
			}
		})
	}
}
