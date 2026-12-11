package sdk_test

import (
	"errors"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestClusterTemplateHistorySnapshotChecksTheVersionNumber(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name string
		body string
		want *int32
	}{
		{"matching", `"version":2,`, new(int32(2))},
		{"omitted", "", nil},
		{"different", `"version":9,`, new(int32(9))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/regions/r/compute/cluster-types/type-a/versions/"+id {
					t.Fatalf("read %s", req.URL.Path)
				}
				response := sdkJSONReply(http.StatusOK, `{"id":"type-a",`+tc.body+`"versionId":"`+id+`","status":"deprecated"}`)
				response.Header.Set("X-Request-ID", "version-number")
				return response, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			reader := template.Reader{Wire: wire.ClientInterface}
			got, err := reader.ReadVersionSnapshot(t.Context(), "r", "type-a", template.SnapshotRef{ID: uuid.MustParse(id), Number: new(int32(2))})
			if tc.name == "different" {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.StatusCode != http.StatusOK || failure.Operation != "getClusterTypeVersion" ||
					failure.RequestID != "version-number" || failure.Message != "response reports a different cluster type version number" ||
					!reflect.DeepEqual(got, template.ClusterType{}) {
					t.Fatalf("snapshot = %+v, error = %v", got, err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got.Version, tc.want) || got.Status != k0rdent.ClusterTypeVersionStatusDeprecated {
				t.Fatalf("snapshot = %+v, error = %v", got, err)
			}
		})
	}
}

func TestClusterTemplateReadsCheckReportedIdentity(t *testing.T) {
	const requested = "00000000-0000-4000-8000-000000000001"
	const other = "00000000-0000-4000-8000-000000000002"
	for _, tc := range []struct {
		name, body string
		snapshot   bool
		reject     bool
	}{
		{name: "head link", body: `{"id":"type-a","selfLink":"/v1/regions/r/compute/cluster-types/type-a"}`},
		{name: "different ID", body: `{"id":"type-b"}`, reject: true},
		{name: "different region", body: `{"id":"type-a","selfLink":"/v1/regions/other/compute/cluster-types/type-a"}`, reject: true},
		{name: "snapshot link", body: `{"selfLink":"https://example.test/proxy/v1/regions/r/compute/cluster-types/type-a/versions/` + requested + `"}`, snapshot: true},
		{name: "snapshot UID mismatch", body: `{"versionId":"` + other + `"}`, snapshot: true, reject: true},
		{name: "snapshot link mismatch", body: `{"selfLink":"/v1/regions/r/compute/cluster-types/type-a/versions/` + other + `"}`, snapshot: true, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
				reply := sdkJSONReply(http.StatusOK, tc.body)
				reply.Header.Set("X-Request-Id", "template-read")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var got sdk.ClusterType
			operation := "getClusterType"
			if tc.snapshot {
				operation = "getClusterTypeVersion"
				got, err = client.GetClusterTypeVersion(t.Context(), "r", "type-a", uuid.MustParse(requested))
			} else {
				got, err = client.GetClusterType(t.Context(), "r", "type-a")
			}
			if !tc.reject {
				if err != nil || got.SelfLink == nil {
					t.Fatalf("%s returned %+v, %v", operation, got, err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != operation || failure.StatusCode != http.StatusOK || failure.RequestID != "template-read" ||
				!reflect.DeepEqual(got, sdk.ClusterType{}) {
				t.Fatalf("%s accepted conflicting identity: %+v, %v", operation, got, err)
			}
		})
	}
}

func TestAllClusterTypesStopsBeforeYieldingADifferentRegionsTemplate(t *testing.T) {
	var offsets []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		offset := req.URL.Query().Get("offset")
		offsets = append(offsets, offset)
		if offset == "0" {
			return sdkJSONReply(http.StatusOK, `{"clusterTypes":[{"id":"local"}],"offset":0,"limit":1,"totalCount":3}`), nil
		}
		answer := sdkJSONReply(http.StatusOK, `{"clusterTypes":[{"id":"remote","selfLink":"/v1/regions/other/compute/cluster-types/remote"}],"offset":1,"limit":1,"totalCount":3}`)
		answer.Header.Set("X-Request-Id", "catalog-scope")
		return answer, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	var problems []error
	for row, err := range client.AllClusterTypes(t.Context(), "region", &k0rdent.ListClusterTypesParams{Offset: new(int32(0)), Limit: new(int32(1))}) {
		if err != nil {
			problems = append(problems, err)
		} else if row.Id != nil {
			ids = append(ids, *row.Id)
		}
	}
	if !slices.Equal(ids, []string{"local"}) || !slices.Equal(offsets, []string{"0", "1"}) || len(problems) != 1 {
		t.Fatalf("catalog IDs %v, offsets %v, errors %v", ids, offsets, problems)
	}
	errorWithMetadata, ok := errors.AsType[*k0rdent.APIError](problems[0])
	if !ok || errorWithMetadata.Operation != "listClusterTypes" || errorWithMetadata.RequestID != "catalog-scope" {
		t.Fatalf("catalog error %v", problems[0])
	}
}
