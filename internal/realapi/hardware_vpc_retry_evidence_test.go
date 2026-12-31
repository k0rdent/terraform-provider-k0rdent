package realapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const retryVPCState = `{"values":{"root_module":{"resources":[{"address":"k0rdent_kubernetes_cluster.this[0]","mode":"managed","type":"k0rdent_kubernetes_cluster","values":{"id":"run-cluster","uid":"` + sweepTestUID + `","region":"east","project":"demo","vpc":"owned-vpc"}}]}}}`

func TestApplyNeedsPlatformEvidenceBeforeRepeatingAMissingVPC(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		status      int
	}{
		{"message alone", "", http.StatusOK},
		{"owner refused", retryVPCState, http.StatusForbidden},
		{"verified owner and VPC", retryVPCState, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "first"), vpcLags)
			write(t, filepath.Join(dir, "show"), tc.state)
			r := &tfRun{
				o: newOutput(io.Discard, io.Discard), dir: dir, hardware: true,
				bin: testTerraformCLI(t, stub(t, dir, "tf", `
if [ "$1" = show ]; then cat show; exit 0; fi
if [ -e called ]; then exit 0; fi
touch called
cat first
exit 1`)),
				env: retryVPCEnvironment(t, tc.status), readRetry: retryWindow{limit: time.Second, pause: time.Millisecond},
			}
			err := r.step(t.Context(), "walkthrough-apply", dir, tfAction{operation: tfApply})
			pass := tc.state != "" && tc.status == http.StatusOK
			if (err == nil) != pass {
				t.Errorf("apply returned %v, want pass %t", err, pass)
			}
			if pass && !strings.Contains(readText(filepath.Join(dir, "walkthrough-apply-vpc-retry.log")), "verified cluster run-cluster") {
				t.Error("the evidence for the retry was not kept")
			}
		})
	}
}

func retryVPCEnvironment(t *testing.T, ownerStatus int) []string {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/regions/global/auth/token":
			fmt.Fprint(w, `{"access_token":"test-access","token_type":"Bearer","expires_in":300}`)
		case "GET /v1/regions/east/projects/demo/compute/clusters/run-cluster":
			w.WriteHeader(ownerStatus)
			fmt.Fprintf(w, `{"uid":%q}`, sweepTestUID)
		case "GET /v1/regions/east/projects/demo/networking/vpcs":
			if r.URL.Query().Get("ownerId") != sweepTestUID || r.URL.Query().Get("ownerKind") != "cluster" {
				t.Errorf("unexpected VPC read: %s", r.URL)
			}
			fmt.Fprint(w, `{"vpcs":[]}`)
		default:
			t.Errorf("unexpected evidence request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	return []string{envVar("ENDPOINT") + "=" + api.URL, envVar("CLIENT_ID") + "=test", envVar("CLIENT_SECRET") + "=test-secret"}
}
