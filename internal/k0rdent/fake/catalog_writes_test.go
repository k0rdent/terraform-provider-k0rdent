package fake

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestClusterPoolTaintsSortedByKeyAndEffect(t *testing.T) {
	pool := typeCreatePool{ID: "workers", Taints: []fakeTaint{
		{Key: "z", Effect: "NoSchedule"},
		{Key: "a", Effect: "NoSchedule"},
		{Key: "a", Effect: "NoExecute"},
	}}.fake()
	out := map[string]any{}
	setPoolMetadata(out, pool, fakeVersion{})
	want := []any{
		map[string]any{"key": "a", "effect": "NoExecute"},
		map[string]any{"key": "a", "effect": "NoSchedule"},
		map[string]any{"key": "z", "effect": "NoSchedule"},
	}
	if !reflect.DeepEqual(out["taints"], want) {
		t.Fatalf("got %v, want %v", out["taints"], want)
	}
}

func TestCreateClusterTypeNetworkOperatorProfile(t *testing.T) {
	v, err := newTypeVersion(typeCreateRequest{NetworkSchema: json.RawMessage(`{}`), K8s: json.RawMessage(`{"networkOperatorProfile":"fabric-new"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if v.networkOperatorProfile != "fabric-new" {
		t.Fatalf("got profile %q, want fabric-new", v.networkOperatorProfile)
	}
}

func TestAddClusterTypeVersionNetworkOperatorProfile(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"change", `{"status":"available","k8s":{"networkOperatorProfile":"fabric-new"}}`, "fabric-new"},
		{"inherit", `{"displayName":"Updated"}`, "fabric-v3"},
		{"clear", `{"k8s":{"networkOperatorProfile":""}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &state{catalog: cloneCatalog(catalogFixture)}
			// Start from the published profile so clearing it must change the value.
			ct, index, found := s.findCatalogEntry("gpu-training")
			if !found {
				t.Fatal("missing gpu-training")
			}
			s.catalog[index].versions = slices.DeleteFunc(ct.versions, func(v fakeVersion) bool { return v.status == "draft" })
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			r.SetPathValue("id", "gpu-training")
			w := httptest.NewRecorder()
			s.addClusterTypeVersion(w, r)
			if w.Code != http.StatusCreated {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			ct, _ = s.findInCatalog("gpu-training")
			v := ct.versions[len(ct.versions)-1]
			k8s := clusterTypeJSON("test", ct, v)["k8s"].(map[string]any)
			got, present := k8s["networkOperatorProfile"]
			if present != (tc.want != "") || present && got != tc.want {
				t.Fatalf("got profile %v, want %q (empty means absent)", got, tc.want)
			}
		})
	}
}

func TestVersionNumbersIncludeUnpublishedDrafts(t *testing.T) {
	s := newState()
	const id = "gpu-training"
	for _, tc := range []struct {
		status          string
		number, visible float64
	}{
		{"draft", 5, 3}, {"draft", 6, 3}, {"available", 7, 7},
	} {
		code, row := call(t, s.addClusterTypeVersion, http.MethodPost, id, `{"displayName":"New version","status":"`+tc.status+`"}`)
		if code != http.StatusCreated || row["version"] != tc.number {
			t.Fatalf("create returned %d and version %v, want %v", code, row["version"], tc.number)
		}
		code, head := call(t, s.getClusterType, http.MethodGet, id, "")
		ct, ok := s.findInCatalog(id)
		if !ok || code != http.StatusOK || head["version"] != tc.visible || float64(ct.version) != tc.visible || ct.status != "available" {
			t.Fatalf("after version %v, read returned %v and list reports %d %s, want available version %v", tc.number, head["version"], ct.version, ct.status, tc.visible)
		}
		status, pin := call(t, func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("versionId", row["versionId"].(string))
			s.getClusterTypeVersion(w, r)
		}, http.MethodGet, id, "")
		if status != http.StatusOK || pin["version"] != tc.number || pin["status"] != tc.status {
			t.Fatalf("pinned version %v returned %d %v", tc.number, status, pin)
		}
	}
}

func TestVersionInheritsDraftProfileBeforePublication(t *testing.T) {
	s := newState()
	const id = "gpu-training"
	for _, tc := range []struct{ body, profile string }{
		{`{"displayName":"Carry forward the draft"}`, ""},
		{`{"k8s":{"networkOperatorProfile":"draft-profile"}}`, "draft-profile"},
		{`{"status":"available","displayName":"Published"}`, "draft-profile"},
	} {
		code, row := call(t, s.addClusterTypeVersion, http.MethodPost, id, tc.body)
		if code != http.StatusCreated {
			t.Fatalf("create returned %d %v", code, row)
		}
		got, present := row["k8s"].(map[string]any)["networkOperatorProfile"]
		if present != (tc.profile != "") || present && got != tc.profile {
			t.Fatalf("version %v inherited %v, want %q", row["version"], got, tc.profile)
		}
	}
}
