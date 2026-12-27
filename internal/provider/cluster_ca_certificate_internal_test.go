package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

const testClusterCAPEM = "-----BEGIN CERTIFICATE-----\n" +
	"MIIBZTCCAQugAwIBAgIBATAKBggqhkjOPQQDAjAaMRgwFgYDVQQDEw9jbHVzdGVy\n" +
	"LWNhLXRlc3QwHhcNMjYxMjE2MDE0MTU1WhcNMjYxMjE3MDE0MTU1WjAaMRgwFgYD\n" +
	"VQQDEw9jbHVzdGVyLWNhLXRlc3QwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAARl\n" +
	"fxuY6qYUpmtwMG8J960JbD+sLQYNgN1FQ6QY5YBRwi5jaIX5TgtHJmr+58ffmqep\n" +
	"jRSnNy2Pzqdb/MUBfaN2o0IwQDAOBgNVHQ8BAf8EBAMCAgQwDwYDVR0TAQH/BAUw\n" +
	"AwEB/zAdBgNVHQ4EFgQUe0Donl2V0Ig/dYXZ+nTz+cdhp9EwCgYIKoZIzj0EAwID\n" +
	"SAAwRQIhAO0LiNN73bF21GCfCTQZY6R9DR/QQcBgcJ3ze2dhxDvTAiAa23Hs/E4p\n" +
	"NYIWi6FRXNHkwKtuedZil/sc+E3Q13HeYQ==\n" +
	"-----END CERTIFICATE-----\n"

func TestClusterCACertificateMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "standalone endpoint carries a bundle",
			body: `{"id":"c","nodePools":[],"securityGroups":[],"controlPlane":{"endpoint":{"url":"https://cluster.example:6443","caCertificate":` +
				strconv.Quote(testClusterCAPEM) + `}}}`,
			want: testClusterCAPEM,
		},
		{
			name: "only X.509 certificate blocks survive",
			body: `{"id":"c","nodePools":[],"securityGroups":[],"controlPlane":{"endpoint":{"url":"https://cluster.example:6443","caCertificate":` +
				strconv.Quote(testCertPEM+testClusterCAPEM+testKeyPEM) + `}}}`,
			want: testClusterCAPEM,
		},
		{
			name: "endpoint absent during early provisioning",
			body: `{"id":"c","nodePools":[],"securityGroups":[],"controlPlane":{}}`,
		},
		{
			name: "hosted control plane reports no CA",
			body: `{"id":"c","nodePools":[],"securityGroups":[],"controlPlane":{"endpoint":{"url":"https://cluster.example:6443"},"hosted":{}}}`,
		},
		{
			name: "empty certificate is null",
			body: `{"id":"c","nodePools":[],"securityGroups":[],"controlPlane":{"endpoint":{"url":"https://cluster.example:6443","caCertificate":""}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkClusterCACertificateMapping(t, tc.body, tc.want)
		})
	}
}

func TestClusterCACertificateRejectsInvalidBundles(t *testing.T) {
	body := `{"id":"c","nodePools":[],"securityGroups":[],"controlPlane":{"endpoint":{"url":"https://cluster.example:6443","caCertificate":` +
		strconv.Quote(testCertPEM) + `}}}`
	c := decodeInto[k0rdent.Cluster](t, body)
	_, resourceDiags := clusterStateFrom(context.Background(), c, clusterModel{}, defaultTags{})
	var data clusterDataSourceModel
	dataDiags := data.fillObserved(decodeInto[cluster.Observation](t, body))
	for name, diags := range map[string]diag.Diagnostics{
		"resource":    resourceDiags,
		"data source": dataDiags,
	} {
		if got := fmt.Sprint(diags); !strings.Contains(got, "no PEM CERTIFICATE blocks that parse as X.509") {
			t.Errorf("%s diagnostics = %s, want the X.509 refusal", name, got)
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, c)
	}))
	t.Cleanup(server.Close)
	response := readTestDataSource(t, &clusterCandidatesDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}}, map[string]tftypes.Value{"id": str("c")})
	if got := fmt.Sprint(response.Diagnostics); !strings.Contains(got, "no PEM CERTIFICATE blocks that parse as X.509") {
		t.Errorf("cluster candidates diagnostics = %s, want the X.509 refusal", got)
	}

	raw := strings.Replace(twoContexts, b64(testCAPEM), b64(testCertPEM), 1)
	p := &kubeconfigPlatform{clusterState: "active", body: raw}
	e := &clusterKubeconfigEphemeral{meta: p.meta(t, time.Minute)}
	ctx := context.Background()
	var schemaResp ephemeral.SchemaResponse
	e.Schema(ctx, ephemeral.SchemaRequest{}, &schemaResp)
	object, ok := schemaResp.Schema.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("ephemeral schema is not an object")
	}
	values := make(map[string]tftypes.Value, len(object.AttributeTypes))
	for name, attrType := range object.AttributeTypes {
		values[name] = tftypes.NewValue(attrType, nil)
	}
	values["cluster_id"] = tftypes.NewValue(tftypes.String, "c1")
	result := ephemeral.OpenResponse{Result: tfsdk.EphemeralResultData{Schema: schemaResp.Schema}}
	e.Open(ctx, ephemeral.OpenRequest{Config: tfsdk.Config{Raw: tftypes.NewValue(object, values), Schema: schemaResp.Schema}}, &result)
	if got := fmt.Sprint(result.Diagnostics); !strings.Contains(got, "no PEM CERTIFICATE blocks that parse as X.509") {
		t.Errorf("ephemeral diagnostics = %s, want the X.509 refusal", got)
	}
}

func checkClusterCACertificateMapping(t *testing.T, body, want string) {
	t.Helper()
	c := decodeInto[k0rdent.Cluster](t, body)
	data := filledCluster(t, body)
	managed, diags := clusterStateFrom(context.Background(), c, clusterModel{}, defaultTags{})
	if diags.HasError() {
		t.Fatalf("map resource: %v", diags)
	}
	for name, got := range map[string]types.String{
		"data source": data.ClusterCACertificate,
		"resource":    managed.ClusterCACertificate,
	} {
		checkClusterCACertificateValue(t, name, got, want)
	}
}

func checkClusterCACertificateValue(t *testing.T, name string, got types.String, want string) {
	t.Helper()
	if want != "" {
		if !got.Equal(types.StringValue(want)) {
			t.Errorf("%s CA = %s, want the PEM bundle", name, got)
		}
		return
	}
	if !got.IsNull() {
		t.Errorf("%s CA = %s, want null", name, got)
	}
}

func TestClusterCACertificatePlan(t *testing.T) {
	var s resource.SchemaResponse
	(&clusterResource{}).Schema(context.Background(), resource.SchemaRequest{}, &s)
	attribute, ok := s.Schema.Attributes[nameClusterCACertificate].(schema.StringAttribute)
	if !ok {
		t.Fatal("cluster CA attribute is not a string")
	}

	for _, tc := range []struct {
		name    string
		state   types.String
		create  bool
		hosted  bool
		planned types.String
	}{
		{
			name:    "an existing certificate plans without a diff",
			state:   types.StringValue(testClusterCAPEM),
			planned: types.StringValue(testClusterCAPEM),
		},
		{
			name:    "a create leaves the certificate unknown",
			state:   types.StringNull(),
			create:  true,
			planned: types.StringUnknown(),
		},
		{
			name:    "a hosted update keeps a null certificate null",
			state:   types.StringNull(),
			hosted:  true,
			planned: types.StringNull(),
		},
		{
			name:    "a standalone update without a CA leaves the certificate unknown",
			state:   types.StringNull(),
			planned: types.StringUnknown(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkClusterCACertificatePlan(t, attribute, tc.state, tc.create, tc.hosted, tc.planned)
		})
	}
}

func checkClusterCACertificatePlan(t *testing.T, attribute schema.StringAttribute, state types.String, create, hosted bool, want types.String) {
	t.Helper()
	stateRaw, s := testValue(t, &clusterResource{}, existingCluster(map[string]tftypes.Value{
		nameAPIEndpoint: str("https://cluster.example:6443"),
	}))
	if create {
		stateRaw = tftypes.NewValue(stateRaw.Type(), nil)
	}
	req := planmodifier.StringRequest{
		Path:        path.Root(nameClusterCACertificate),
		State:       tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		StateValue:  state,
		PlanValue:   types.StringUnknown(),
		ConfigValue: types.StringNull(),
	}
	freshPrivate(t, &req.Private, nil)
	if hosted {
		if diags := clusterHostedControlPlaneKey.set(context.Background(), req.Private, true); diags.HasError() {
			t.Fatal(diags)
		}
	}
	resp := planmodifier.StringResponse{PlanValue: req.PlanValue}
	for _, modifier := range attribute.PlanModifiers {
		req.PlanValue = resp.PlanValue
		modifier.PlanModifyString(context.Background(), req, &resp)
	}
	if resp.Diagnostics.HasError() || resp.RequiresReplace {
		t.Fatalf("plan: %v, replace %v", resp.Diagnostics, resp.RequiresReplace)
	}
	if !resp.PlanValue.Equal(want) {
		t.Errorf("planned %s, want %s", resp.PlanValue, want)
	}
}

func TestClusterCreateRecordsHostedControlPlaneBeforeRefresh(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.body["controlPlane"] = map[string]any{
		"hosted":   map[string]any{},
		"endpoint": map[string]any{"url": "https://cluster.example:6443"},
	}
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{nameDisplayName: str("acceptance")}, nil)
	null := tftypes.NewValue(run.obj, nil)
	platform.createState = "active"
	created := run.apply(context.Background(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}

	renamed := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{nameDisplayName: str("renamed")}, nil)
	planned := renamed.plan(created.state, created.private)
	var attrs map[string]tftypes.Value
	if err := planned.state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	ca := attrs[nameClusterCACertificate]
	if !ca.IsKnown() || !ca.IsNull() {
		t.Errorf("post-create rename plans CA %v, want a known null without a refresh", ca)
	}
	var private map[string][]byte
	if err := json.Unmarshal(created.private, &private); err != nil {
		t.Fatal(err)
	}
	if !hasHostedControlPlane(context.Background(), memPrivate(private)) {
		t.Error("create did not record the hosted control plane in private state")
	}
}

func TestClusterReadRecordsHostedControlPlane(t *testing.T) {
	for _, tc := range []struct {
		name         string
		controlPlane map[string]any
		wantHosted   bool
	}{
		{
			name: "hosted",
			controlPlane: map[string]any{
				"hosted":   map[string]any{},
				"endpoint": map[string]any{"url": "https://cluster.example:6443"},
			},
			wantHosted: true,
		},
		{
			name: "standalone",
			controlPlane: map[string]any{
				"endpoint": map[string]any{"url": "https://cluster.example:6443", "caCertificate": testClusterCAPEM},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform := hardwarePlatform(t, "cluster")
			platform.settle()
			platform.body["controlPlane"] = tc.controlPlane
			run := hardwareRun(t, "cluster", platform, nil, nil)
			uid, ok := platform.body["uid"].(string)
			if !ok {
				t.Fatal("expected a string cluster UID")
			}
			state, _ := testValue(t, &clusterResource{}, existingCluster(map[string]tftypes.Value{"project": str("elsewhere"), "uid": str(uid)}))
			_, raw := run.read(state, nil)
			var private map[string][]byte
			if err := json.Unmarshal(raw, &private); err != nil {
				t.Fatal(err)
			}
			if got := hasHostedControlPlane(context.Background(), memPrivate(private)); got != tc.wantHosted {
				t.Errorf("hosted marker = %v, want %v", got, tc.wantHosted)
			}
		})
	}
}

func TestHostedControlPlaneObservationIsSticky(t *testing.T) {
	hosted := decodeInto[k0rdent.Cluster](t, `{"controlPlane":{"hosted":{}}}`)
	standalone := decodeInto[k0rdent.Cluster](t, `{"controlPlane":{"endpoint":{"url":"https://cluster.example:6443"}}}`)
	private := memPrivate{}
	if diags := recordHostedControlPlane(context.Background(), private, hosted.ControlPlane); diags.HasError() {
		t.Fatal(diags)
	}
	if !hasHostedControlPlane(context.Background(), private) {
		t.Fatal("hosted observation wasn't recorded")
	}
	if diags := recordHostedControlPlane(context.Background(), private, standalone.ControlPlane); diags.HasError() {
		t.Fatal(diags)
	}
	if !hasHostedControlPlane(context.Background(), private) {
		t.Fatal("an absent hosted block erased the earlier observation")
	}
	if hasHostedControlPlane(context.Background(), memPrivate{}) {
		t.Fatal("a cluster with no hosted observation read as hosted")
	}
	fresh := memPrivate{}
	if diags := recordHostedControlPlane(context.Background(), fresh, standalone.ControlPlane); diags.HasError() {
		t.Fatal(diags)
	}
	if hasHostedControlPlane(context.Background(), fresh) {
		t.Fatal("a standalone control plane was recorded as hosted")
	}
}
