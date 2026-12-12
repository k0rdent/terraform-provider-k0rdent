package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A row written before identity existed, and before the scope was recorded
// beside the id, has no identity and a null region and project. The resource
// follows the provider's scope then, and the refresh has to give it an
// identity in that scope: the framework refuses a read that returns none.
// This goes through the protocol because that refusal lives in the framework,
// not in Read.
func TestAPreIdentityRowWithNoScopeStillRefreshes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
	})
	mux.HandleFunc("GET /v1/regions/us-texas-1/projects/demo/networking/security-groups/office", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"id": "office", "state": "active", "ingress": []any{}, "egress": []any{}})
	})
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)

	p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}
	server, err := providerserver.NewProtocol6WithError(p)()
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}

	config := nullObjectWith(t, schemas.Provider.ValueType(), map[string]string{
		"endpoint": api.URL, "region": "us-texas-1", "project": "demo",
	})
	configured, err := server.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: config})
	if err != nil || len(diagnosticErrors(configured.Diagnostics)) > 0 {
		t.Fatalf("configure: %v %v", err, diagnosticErrors(configured.Diagnostics))
	}

	typeName := ResourceName(securityGroupResourceSuffix)
	state := nullObjectWith(t, schemas.ResourceSchemas[typeName].ValueType(), map[string]string{"id": "office"})
	read, err := server.ReadResource(ctx, &tfprotov6.ReadResourceRequest{TypeName: typeName, CurrentState: state})
	if err != nil {
		t.Fatal(err)
	}
	if errs := diagnosticErrors(read.Diagnostics); len(errs) > 0 {
		t.Fatalf("the refresh failed: %v", errs)
	}
	if read.NewIdentity == nil || read.NewIdentity.IdentityData == nil {
		t.Fatal("the refresh returned no identity")
	}
	got, err := read.NewIdentity.IdentityData.Unmarshal(identityType(t, server, typeName))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]tftypes.Value
	if err := got.As(&fields); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"region": "us-texas-1", "project": "demo", "id": "office"} {
		var v string
		if err := fields[name].As(&v); err != nil || v != want {
			t.Errorf("identity %s = %q, want %q", name, v, want)
		}
	}
}

// Terraform 1.15 sends a null identity for the destroy half of a replacement.
// A failed delete must rebuild it from the prior state the framework returns.
func TestAFailedDeleteWithNullIdentityKeepsThePriorIdentity(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeTestError(t, w, http.StatusBadRequest, "delete refused")
	})
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	server, schemas := listServer(t, api.URL)

	tests := []struct {
		name     string
		suffix   string
		identity map[string]string
	}{
		{
			name:   "kubernetes cluster",
			suffix: clusterResourceSuffix,
			identity: map[string]string{
				"id": "cluster-1", "region": "us-texas-1", "project": "demo",
			},
		},
		{
			name:   "file store",
			suffix: fileStoreResourceSuffix,
			identity: map[string]string{
				"id": "store-1", "region": "us-texas-1", "project": "demo",
			},
		},
		{
			name:   "network",
			suffix: networkResourceSuffix,
			identity: map[string]string{
				"id": "network-1", "region": "us-texas-1", "project": "demo",
			},
		},
		{
			name:   "project",
			suffix: projectResourceSuffix,
			identity: map[string]string{
				"id": "project-1", "organization_id": "org-1",
			},
		},
		{
			name:   "subnet",
			suffix: subnetResourceSuffix,
			identity: map[string]string{
				"id": "subnet-1", "network": "network-1", "region": "us-texas-1", "project": "demo",
			},
		},
		{
			name:   "VPC peering",
			suffix: vpcPeeringResourceSuffix,
			identity: map[string]string{
				"id": "peering-1", "vpc": "vpc-1", "region": "us-texas-1", "project": "demo",
			},
		},
		{
			name:   "instance group",
			suffix: instanceGroupResourceSuffix,
			identity: map[string]string{
				"id": "group-1", "region": "us-texas-1", "project": "demo",
			},
		},
		{
			name:   "VPC security groups",
			suffix: vpcSecurityGroupsResourceSuffix,
			identity: map[string]string{
				"vpc": "vpc-1", "region": "us-texas-1", "project": "demo",
			},
		},
		{
			name:   "webhook subscription",
			suffix: webhookSubscriptionResourceSuffix,
			identity: map[string]string{
				"id": testSubscriptionID,
			},
		},
		{
			name:   "security group",
			suffix: securityGroupResourceSuffix,
			identity: map[string]string{
				"id": "security-1", "region": "us-texas-1", "project": "demo",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			typeName := ResourceName(tc.suffix)
			deleted, typ := applyProtocolDelete(t, server, schemas, typeName, tc.identity, nil)
			checkFailedDeleteIdentity(t, deleted, typ, tc.identity)
		})
	}
}

func applyProtocolDelete(t *testing.T, server tfprotov6.ProviderServer,
	schemas *tfprotov6.GetProviderSchemaResponse, typeName string, identity map[string]string, private []byte,
) (*tfprotov6.ApplyResourceChangeResponse, tftypes.Type) {
	t.Helper()
	prior := nullObjectWith(t, schemas.ResourceSchemas[typeName].ValueType(), identity)
	typ := identityType(t, server, typeName)
	nullIdentity, err := tfprotov6.NewDynamicValue(typ, tftypes.NewValue(typ, nil))
	if err != nil {
		t.Fatal(err)
	}
	stateType := schemas.ResourceSchemas[typeName].ValueType()
	planned, err := tfprotov6.NewDynamicValue(stateType, tftypes.NewValue(stateType, nil))
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := server.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: typeName, PriorState: prior, PlannedState: &planned, Config: &planned,
		PlannedPrivate:  private,
		PlannedIdentity: &tfprotov6.ResourceIdentityData{IdentityData: &nullIdentity},
	})
	if err != nil {
		t.Fatal(err)
	}
	return deleted, typ
}

func checkFailedDeleteIdentity(t *testing.T, deleted *tfprotov6.ApplyResourceChangeResponse,
	typ tftypes.Type, identity map[string]string,
) {
	t.Helper()
	if len(diagnosticErrors(deleted.Diagnostics)) == 0 {
		t.Fatal("the platform refusal didn't fail the delete")
	}
	if deleted.NewIdentity == nil || deleted.NewIdentity.IdentityData == nil {
		t.Fatal("the failed delete returned no identity")
	}
	got, err := deleted.NewIdentity.IdentityData.Unmarshal(typ)
	if err != nil {
		t.Fatal(err)
	}
	want, err := nullObjectWith(t, typ, identity).Unmarshal(typ)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) {
		t.Errorf("new identity = %s, want prior identity %s", got, want)
	}
}

func identityType(t *testing.T, server tfprotov6.ProviderServer, typeName string) tftypes.Type {
	t.Helper()
	resp, err := server.GetResourceIdentitySchemas(context.Background(), &tfprotov6.GetResourceIdentitySchemasRequest{})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := resp.IdentitySchemas[typeName]
	if !ok {
		t.Fatalf("%s declares no identity", typeName)
	}
	return s.ValueType()
}

// nullObjectWith is an object of the given type with every attribute null but
// the named strings.
func nullObjectWith(t *testing.T, typ tftypes.Type, strings map[string]string) *tfprotov6.DynamicValue {
	t.Helper()
	obj, ok := typ.(tftypes.Object)
	if !ok {
		t.Fatalf("%s isn't an object", typ)
	}
	values := map[string]tftypes.Value{}
	for name, at := range obj.AttributeTypes {
		if s, ok := strings[name]; ok {
			values[name] = tftypes.NewValue(at, s)
			continue
		}
		values[name] = tftypes.NewValue(at, nil)
	}
	dv, err := tfprotov6.NewDynamicValue(obj, tftypes.NewValue(obj, values))
	if err != nil {
		t.Fatal(err)
	}
	return &dv
}
