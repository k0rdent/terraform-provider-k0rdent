package fake

import (
	"net/http"
	"testing"
)

func TestKindCatalogNetworkProfile(t *testing.T) {
	local := cloneCatalog(catalogFixture)
	seedKindCatalog(local)
	check := func(catalog []fakeClusterType, want map[int]string) {
		t.Helper()
		for _, ct := range catalog {
			if ct.id != "gpu-training" {
				continue
			}
			for _, v := range ct.versions {
				expected, ok := want[int(v.version)]
				if !ok {
					continue
				}
				k8s := clusterTypeJSON("local", ct, v)["k8s"].(map[string]any)
				got, present := k8s["networkOperatorProfile"]
				if present != (expected != "") || (present && got != expected) {
					t.Errorf("version %d returned profile %v, want %q", v.version, got, expected)
				}
				delete(want, int(v.version))
			}
		}
		if len(want) > 0 {
			t.Fatalf("missing versions %v", want)
		}
	}
	check(local, map[int]string{2: "", 3: ""})
	check(catalogFixture, map[int]string{2: "fabric-v2", 3: "fabric-v3"})
}

func TestKindCatalogProfileAfterWrite(t *testing.T) {
	s := newState()
	seedKindCatalog(s.catalog)
	const id = "gpu-training"
	const body = `{"status":"available","k8s":{"networkOperatorProfile":"fabric-new"}}`
	code, created := call(t, s.addClusterTypeVersion, http.MethodPost, id, body)
	if code != http.StatusCreated {
		t.Fatalf("create returned %d %v", code, created)
	}
	check := func(t *testing.T, h http.HandlerFunc) {
		t.Helper()
		status, got := call(t, h, http.MethodGet, id, "")
		if status != http.StatusOK || got["versionId"] != created["versionId"] || got["k8s"].(map[string]any)["networkOperatorProfile"] != "fabric-new" {
			t.Fatalf("read after write returned %d %v", status, got)
		}
	}
	check(t, s.getClusterType)
	check(t, func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("versionId", created["versionId"].(string))
		s.getClusterTypeVersion(w, r)
	})
}

func TestKindVersionHistory(t *testing.T) {
	s := newState()
	seedKindCatalog(s.catalog)
	ct, ok := s.findInCatalog("gpu-training")
	if !ok || len(ct.versions) != 3 {
		t.Fatalf("expected three versions, got %d", len(ct.versions))
	}
	for i, v := range ct.versions {
		if int(v.version) != i+1 || v.status != "available" || v.k0sVersion != "v1.36.1+k0s.0" || v.networkOperatorProfile != "" {
			t.Fatalf("unexpected kind version %d: %+v", i+1, v)
		}
	}
	code, row := call(t, s.addClusterTypeVersion, http.MethodPost, ct.id, `{"description":"Version 4","status":"available"}`)
	if code != http.StatusCreated || row["version"] != float64(4) {
		t.Fatalf("version 4 returned %d %v", code, row)
	}
	k8s := row["k8s"].(map[string]any)
	if _, present := k8s["networkOperatorProfile"]; present || k8s["k0sVersion"] != "v1.36.1+k0s.0" {
		t.Fatalf("unexpected inherited settings %v", k8s)
	}
}
