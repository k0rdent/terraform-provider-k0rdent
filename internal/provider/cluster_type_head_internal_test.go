package provider

import (
	"io"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterTypeDraftHeadUsesLatestAvailable(t *testing.T) {
	got := readDraftHead(t, `{"versions":[
		{"versionId":"22222222-2222-2222-2222-222222222222","version":2,"status":"available","displayName":"Training v2","createdAt":"2026-02-01T00:00:00Z"},
		{"versionId":"33333333-3333-3333-3333-333333333333","version":3,"status":"available","displayName":"Training v3","createdAt":"2026-03-01T00:00:00Z"}
	]}`)
	if got.Version.ValueInt64() != 3 || got.Status.ValueString() != "available" ||
		got.K8sVersion.ValueString() != "v1.35.1+k0s.0" || got.NetworkOperatorProfile.ValueString() != "fabric-v3" {
		t.Errorf("expected available v3 settings, got %+v", got)
	}
}

func TestClusterTypeDraftHeadWithoutAvailable(t *testing.T) {
	got := readDraftHead(t, `{"versions":[]}`)
	if got.Version.ValueInt64() != 4 || got.Status.ValueString() != "draft" ||
		got.K8sVersion.ValueString() != "v1.36.0+k0s.0" || !got.NetworkOperatorProfile.IsNull() {
		t.Errorf("expected draft v4 settings, got %+v", got)
	}
}

func readDraftHead(t *testing.T, history string) clusterTypeModel {
	t.Helper()
	const pin = testHeadRef + "/versions/33333333-3333-3333-3333-333333333333"
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case testHeadRef:
			writeDraftResponse(t, w, `{"id":"gpu-training","selfLink":"`+testHeadRef+`","version":4,"status":"draft","displayName":"Training v4","nodePools":[],"k8s":{"k0sVersion":"v1.36.0+k0s.0"}}`)
		case testHeadRef + "/versions":
			if r.URL.Query().Get("status") != "available" {
				t.Errorf("expected available history, got %s", r.URL)
			}
			writeDraftResponse(t, w, history)
		case pin:
			writeDraftResponse(t, w, `{"id":"gpu-training","selfLink":"`+pin+`","version":3,"status":"available","displayName":"Training v3","nodePools":[],"k8s":{"k0sVersion":"v1.35.1+k0s.0","networkOperatorProfile":"fabric-v3"}}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	ds := &clusterTypeDataSource{dataSourceBase: dataSourceBase{meta: &Meta{Client: client, Region: "us-texas-1"}}}
	resp := readTestDataSource(t, ds, map[string]tftypes.Value{"id": str("gpu-training")})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	var got clusterTypeModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	if got.SelfLink.ValueString() != testHeadRef {
		t.Errorf("self_link = %s, want %s", got.SelfLink, testHeadRef)
	}
	return got
}

func writeDraftResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write response: %v", err)
	}
}
