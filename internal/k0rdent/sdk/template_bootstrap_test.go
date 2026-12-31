package sdk_test

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

const legacyTemplateVersion = "00000000-0000-4000-8000-000000000001"

const legacyTemplate = `{
  "id":"legacy", "status":"available", "version":2, "versionId":"` + legacyTemplateVersion + `",
  "k8s":{
    "k0sVersion":"v1.34.1+k0s.0", "clusterTemplateVersion":"v1-34-1",
    "controlPlane":{"bootstrapConfig":{
      "k0sConfig":{
        "api":{"extraArgs":{"max-requests-inflight":800}},
        "scheduler":{"extraArgs":{"kube-api-qps":50}},
        "controllerManager":{"extraArgs":{"concurrent-deployment-syncs":10}},
        "storage":{"etcd":{"extraArgs":{"quota-backend-bytes":10737418240}}}
      },
      "standalone":{"args":["--debug"]}
    }}
  },
  "nodePools":[
    {"id":"control", "nodeCountMin":1, "nodeCountDefault":1, "nodeCountMax":3},
    {"id":"workers", "nodeCountMin":2, "nodeCountDefault":4, "nodeCountMax":8}
  ]
}`

func TestClusterTemplateReadsLegacyBootstrap(t *testing.T) {
	version := uuid.MustParse(legacyTemplateVersion)
	client := legacyTemplateClient(t, legacyTemplate)
	for name, read := range map[string]func() (sdk.ClusterType, error){
		"head": func() (sdk.ClusterType, error) { return client.GetClusterType(t.Context(), "r", "legacy") },
		"snapshot": func() (sdk.ClusterType, error) {
			return client.GetClusterTypeVersion(t.Context(), "r", "legacy", version)
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := read()
			if err != nil {
				t.Fatal(err)
			}
			if got.Version == nil || *got.Version != 2 || got.VersionId == nil || *got.VersionId != version ||
				got.K8s == nil || got.K8s.K0sVersion != "v1.34.1+k0s.0" || got.K8s.ClusterTemplateVersion != "v1-34-1" {
				t.Fatalf("unexpected versions in %+v", got)
			}
			standalone := got.K8s.ControlPlane.BootstrapConfig.Standalone
			if standalone == nil || !reflect.DeepEqual(standalone.Args, new([]string{"--debug"})) {
				t.Errorf("unexpected standalone settings: %+v", standalone)
			}
			want := []struct {
				id            string
				min, def, max int32
			}{{"control", 1, 1, 3}, {"workers", 2, 4, 8}}
			if len(got.NodePools) != len(want) {
				t.Fatalf("pools = %+v, want %v", got.NodePools, want)
			}
			for i, pool := range got.NodePools {
				w := want[i]
				if pool.Id != w.id || !reflect.DeepEqual(pool.NodeCountMin, &w.min) ||
					!reflect.DeepEqual(pool.NodeCountDefault, &w.def) || !reflect.DeepEqual(pool.NodeCountMax, &w.max) {
					t.Errorf("pool %d = %+v, want %+v", i, pool, w)
				}
			}
		})
	}
}

func TestClusterTemplateKeepsTypeErrorsOutsideK0sConfig(t *testing.T) {
	for _, tc := range []struct {
		name, valid, invalid, value string
		kind                        reflect.Kind
	}{
		{"standalone args", `["--debug"]`, `12345`, `12345`, reflect.Slice},
		{"pool bounds", `"nodeCountMax":8`, `"nodeCountMax":"eight"`, `"eight"`, reflect.Int32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(legacyTemplate, tc.valid, tc.invalid, 1)
			client := legacyTemplateClient(t, body)
			_, err := client.GetClusterType(t.Context(), "r", "legacy")
			failure, ok := errors.AsType[*k0rdent.ResponseDecodeError](err)
			want := k0rdent.ResponseDecodeError{
				Kind: k0rdent.DecodeJSONType, ExpectedKind: tc.kind,
				Offset: int64(strings.Index(body, tc.value) + len(tc.value)),
			}
			if !ok || *failure != want {
				t.Fatalf("read error = %v, want %v", err, &want)
			}
		})
	}
}

func TestClusterTemplateRequiresAnObjectOrNullForK0sConfig(t *testing.T) {
	for _, value := range []string{`"text"`, `42`, `true`, `[1]`, `null`} {
		t.Run(value, func(t *testing.T) {
			body := `{"id":"legacy","k8s":{"controlPlane":{"bootstrapConfig":{"k0sConfig":` + value + `}}}}`
			client := legacyTemplateClient(t, body)
			got, err := client.GetClusterType(t.Context(), "r", "legacy")
			if value == "null" {
				if err != nil || got.K8s.ControlPlane.BootstrapConfig.K0sConfig != nil {
					t.Fatalf("read with null k0sConfig = %+v, %v", got, err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.ResponseDecodeError](err)
			if !ok || failure.Kind != k0rdent.DecodeJSONType || failure.ExpectedKind != reflect.Struct {
				t.Fatalf("read error = %v, want a JSON type mismatch for a struct", err)
			}
		})
	}
}

func legacyTemplateClient(t *testing.T, body string) *sdk.Client {
	t.Helper()
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusOK, body), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
