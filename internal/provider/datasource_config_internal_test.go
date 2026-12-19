package provider

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestDataSourcesPreserveMalformedConfigDiagnostics(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		factory func() datasource.DataSource
		model   any
	}{
		{newRolesDataSource, &rolesModel{}},
		{newClusterTypesDataSource, &clusterTypesModel{}},
		{newServiceAccountsDataSource, &serviceAccountsModel{}},
		{newServiceAccountCredentialsDataSource, &serviceAccountCredentialsModel{}},
	} {
		d := tc.factory()
		var md datasource.MetadataResponse
		d.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		t.Run(md.TypeName, func(t *testing.T) {
			checkMalformedDataSourceConfig(t, d, tc.model)
		})
	}
}

func checkMalformedDataSourceConfig(t *testing.T, d datasource.DataSource, model any) {
	t.Helper()
	ctx := t.Context()
	var sr datasource.SchemaResponse
	d.Schema(ctx, datasource.SchemaRequest{}, &sr)
	config := tfsdk.Config{Schema: sr.Schema, Raw: tftypes.NewValue(tftypes.String, "malformed")}
	decode := config.Get(ctx, model)
	if !decode.HasError() {
		t.Fatal("malformed config did not cause a decode error")
	}
	warning := diag.NewWarningDiagnostic("Existing warning", "Keep it before the decode error.")
	want := diag.Diagnostics{warning}
	want.Append(decode...)

	requests := 0
	client, err := k0rdent.New("https://api.example.test", k0rdent.WithTransport(retryTransportFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("malformed configuration reached the API")
	})))
	if err != nil {
		t.Fatal(err)
	}
	prior := tftypes.NewValue(sr.Schema.Type().TerraformType(ctx), nil)
	checkRead := func(t *testing.T) {
		t.Helper()
		resp := datasource.ReadResponse{
			Diagnostics: diag.Diagnostics{warning},
			State:       tfsdk.State{Schema: sr.Schema, Raw: prior},
		}
		d.Read(t.Context(), datasource.ReadRequest{Config: config}, &resp)
		if !resp.Diagnostics.Equal(want) {
			t.Errorf("Read diagnostics = %v, want %v", resp.Diagnostics, want)
		}
		if !resp.State.Raw.Equal(prior) {
			t.Errorf("Read wrote state: %v", resp.State.Raw)
		}
		if requests != 0 {
			t.Errorf("Read sent %d API requests", requests)
		}
	}
	t.Run("unconfigured", checkRead)
	t.Run("configured", func(t *testing.T) {
		configured, ok := d.(datasource.DataSourceWithConfigure)
		if !ok {
			t.Fatalf("data source %T does not implement DataSourceWithConfigure", d)
		}
		var cr datasource.ConfigureResponse
		configured.Configure(t.Context(), datasource.ConfigureRequest{ProviderData: &Meta{Client: client}}, &cr)
		if cr.Diagnostics.HasError() {
			t.Fatal(cr.Diagnostics)
		}
		checkRead(t)
	})
	if validator, ok := d.(datasource.DataSourceWithValidateConfig); ok {
		resp := datasource.ValidateConfigResponse{Diagnostics: diag.Diagnostics{warning}}
		validator.ValidateConfig(ctx, datasource.ValidateConfigRequest{Config: config}, &resp)
		if !resp.Diagnostics.Equal(want) {
			t.Errorf("ValidateConfig diagnostics = %v, want %v", resp.Diagnostics, want)
		}
	}
}
