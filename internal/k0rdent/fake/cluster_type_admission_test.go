package fake

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postType(t *testing.T, h http.Handler, token, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:"+testPort+path, strings.NewReader(body))
	req.Header.Set("Authorization", bearer(token))
	rec := serve(h, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return rec.Code, out
}

func typeBody(metadata string) string {
	return `{"id":"ct-metadata","displayName":"Metadata","networkSchema":{},` +
		`"k8s":{"k0sVersion":"v1.35.0"},"nodePools":[{"id":"worker","role":"worker",` +
		`"machineType":"fake","networkAttachment":{}` + metadata + `}]}`
}

func TestTypeRejectsBadLabel(t *testing.T) {
	h, secrets := guardedFake(t)
	body := typeBody(`,"labels":{"node-role.kubernetes.io/gpu":"true"}`)
	code, out := postType(t, h, secrets.AccessToken, "/v1/regions/r/compute/cluster-types", body)
	want := `validation: nodePools[0].labels key "node-role.kubernetes.io/gpu": ` +
		`in the kubernetes.io and k8s.io namespaces a node may register only with keys in ` +
		`node.kubernetes.io or kubelet.kubernetes.io (or their subdomains) and the well-known ` +
		`hostname, os, arch, instance-type and topology labels; with any other the node never joins`
	if code != http.StatusUnprocessableEntity || errorMessage(out) != want {
		t.Fatalf("create: %d %v\nwant 422 %q", code, out, want)
	}
	if reason := object(t, out["error"])["reason"]; reason != nil {
		t.Errorf("error reason = %v, want the real validation shape without one", reason)
	}
}

func TestTypeMetadataRules(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata string
		want     string
	}{
		{"label key", `,"labels":{"Bad Prefix/key":"v"}`, `prefix before "/"`},
		{"label value", `,"labels":{"accelerator":"bad value"}`, `value "bad value"`},
		{"taint key", `,"taints":[{"key":"bad key","effect":"NoSchedule"}]`, `the name must be 1-63`},
		{"taint value", `,"taints":[{"key":"gpu","value":"bad value","effect":"NoSchedule"}]`, `.value "bad value"`},
		{"taint effect", `,"taints":[{"key":"gpu","effect":"Sometimes"}]`, `must be NoSchedule, PreferNoSchedule or NoExecute`},
		{"taint duplicate", `,"taints":[{"key":"gpu","effect":"NoSchedule"},{"key":"gpu","effect":"NoSchedule"}]`, `another taint has key "gpu" and effect NoSchedule`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, secrets := guardedFake(t)
			code, out := postType(t, h, secrets.AccessToken, "/v1/regions/r/compute/cluster-types", typeBody(tc.metadata))
			if code != http.StatusUnprocessableEntity || !strings.Contains(errorMessage(out), tc.want) {
				t.Errorf("create: %d %v, want 422 containing %q", code, out, tc.want)
			}
		})
	}
}

func TestTypeAcceptsMetadata(t *testing.T) {
	h, secrets := guardedFake(t)
	body := typeBody(`,"labels":{"accelerator":"gpu","node.kubernetes.io/gpu":"true"},` +
		`"taints":[{"key":"accelerator","effect":"NoExecute"},{"key":"gpu","value":"reserved","effect":"NoSchedule"}]`)
	code, out := postType(t, h, secrets.AccessToken, "/v1/regions/r/compute/cluster-types", body)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	pool := object(t, listOf(t, out["nodePools"])[0])
	labels := object(t, pool["labels"])
	if labels["accelerator"] != "gpu" || labels["node.kubernetes.io/gpu"] != "true" || len(listOf(t, pool["taints"])) != 2 {
		t.Errorf("created pool = %v", pool)
	}
}

func versionError(t *testing.T, body, want string) {
	t.Helper()
	h, secrets := guardedFake(t)
	path := "/v1/regions/r/compute/cluster-types/gpu-training/versions"
	code, out := postType(t, h, secrets.AccessToken, path, body)
	if code != http.StatusUnprocessableEntity || errorMessage(out) != want {
		t.Fatalf("version create: %d %v, want 422 %q", code, out, want)
	}
	if reason := object(t, out["error"])["reason"]; reason != nil {
		t.Errorf("error reason = %v, want the real validation shape without one", reason)
	}
}

func TestVersionPoolID(t *testing.T) {
	versionError(t, `{"nodePools":[{"displayName":"Worker"}]}`,
		"validation: nodePools[].id must not be empty")
}

func TestVersionPoolEmpty(t *testing.T) {
	versionError(t, `{"nodePools":[{"id":"gpu-workers"}]}`,
		`validation: nodePools[] entry "gpu-workers" has no fields to change`)
}

func TestVersionMachineType(t *testing.T) {
	for _, tc := range []struct{ name, value string }{{"value", `"other"`}, {"null", "null"}} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"nodePools":[{"id":"gpu-workers","machineType":` + tc.value + `}]}`
			versionError(t, body, `validation: nodePools["gpu-workers"].machineType cannot be changed after the ClusterType is created; it is invariant across versions`)
		})
	}
}

func TestVersionNetwork(t *testing.T) {
	for _, tc := range []struct{ name, value string }{{"value", `{}`}, {"null", "null"}} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"nodePools":[{"id":"gpu-workers","networkAttachment":` + tc.value + `}]}`
			versionError(t, body, `validation: nodePools["gpu-workers"].networkAttachment cannot be changed after the ClusterType is created; it is invariant across versions`)
		})
	}
}

func TestVersionNodeNetwork(t *testing.T) {
	for _, tc := range []struct{ name, value string }{{"value", `{}`}, {"null", "null"}} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"nodePools":[{"id":"gpu-workers","nodeNetwork":` + tc.value + `}]}`
			versionError(t, body, `validation: nodePools["gpu-workers"].nodeNetwork cannot be changed after the ClusterType is created; it is invariant across versions`)
		})
	}
}

func TestVersionUnknownPool(t *testing.T) {
	versionError(t, `{"nodePools":[{"id":"missing","displayName":"Missing"}]}`,
		`validation: node pool "missing" not found`)
}

func TestVersionEmptyK8s(t *testing.T) {
	versionError(t, `{"k8s":{}}`, "validation: nothing to add")
}

func TestHostedControlPlaneReportsThePostedClusterTypeVersion(t *testing.T) {
	s := newState()
	h, secrets := guardedFakeOf(t, s)
	const typePath = "/v1/regions/r/compute/cluster-types/gpu-training"
	code, posted := postType(t, h, secrets.AccessToken, typePath+"/versions", `{"status":"available"}`)
	if code != http.StatusCreated {
		t.Fatalf("version create: %d %v", code, posted)
	}
	versionID, ok := posted["versionId"].(string)
	if !ok || versionID == "" {
		t.Fatalf("version create did not return a version ID: %v", posted)
	}
	want, ok := object(t, posted["k8s"])["k0sVersion"].(string)
	if !ok || want == "" {
		t.Fatalf("version create did not return a k0s version: %v", posted)
	}
	body := `{"id":"c","clusterType":"` + typePath + "/versions/" + versionID + `"}`
	if code, out := postType(t, h, secrets.AccessToken, "/v1/regions/r/projects/p/compute/clusters", body); code != http.StatusCreated {
		t.Fatalf("cluster create: %d %v", code, out)
	}
	settled := settleNow(t, s)
	if settled["state"] != "active" {
		t.Fatalf("cluster did not settle active: %v", settled)
	}
	hosted := object(t, object(t, settled["controlPlane"])["hosted"])
	if got := hosted["version"]; got != want {
		t.Errorf("controlPlane.hosted.version = %q, want posted ClusterType version %q", got, want)
	}
}

func TestVersionKeepsMetadata(t *testing.T) {
	h, secrets := guardedFake(t)
	create := strings.Replace(typeBody(`,"labels":{"node.kubernetes.io/gpu":"true"},`+
		`"taints":[{"key":"gpu","effect":"NoSchedule"}]`), "ct-metadata", "ct-version-metadata", 1)
	code, out := postType(t, h, secrets.AccessToken, "/v1/regions/r/compute/cluster-types", create)
	if code != http.StatusCreated {
		t.Fatalf("type create: %d %v", code, out)
	}
	path := "/v1/regions/r/compute/cluster-types/ct-version-metadata/versions"
	for _, field := range []string{"labels", "taints"} {
		body := `{"nodePools":[{"id":"worker","` + field + `":[]}]}`
		if field == "labels" {
			body = `{"nodePools":[{"id":"worker","labels":{"node.kubernetes.io/gpu":"true"}}]}`
		}
		code, out = postType(t, h, secrets.AccessToken, path, body)
		want := `validation: nodePools["worker"].` + field +
			` cannot be changed after the ClusterType is created; it is invariant across versions`
		if code != http.StatusUnprocessableEntity || errorMessage(out) != want {
			t.Errorf("%s: %d %v, want 422 %q", field, code, out, want)
		}
	}
	code, out = postType(t, h, secrets.AccessToken, path, `{"status":"available","description":"next"}`)
	if code != http.StatusCreated {
		t.Fatalf("version create: %d %v", code, out)
	}
	pool := object(t, listOf(t, out["nodePools"])[0])
	if object(t, pool["labels"])["node.kubernetes.io/gpu"] != "true" || len(listOf(t, pool["taints"])) != 1 {
		t.Errorf("inherited pool = %v", pool)
	}
}
