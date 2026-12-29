//go:build unix

package acceptance

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	oldClusterFixturePath = "/v1/regions/east/projects/demo/compute/clusters/up-walkthrough"
	oldClusterTagsChild   = "OLD_CLUSTER_TAGS_CHILD"
)

func TestOldClusterChecksUIDBeforeSettingTags(t *testing.T) {
	if os.Getenv(oldClusterTagsChild) != "" {
		landscapePause = time.Millisecond
		o := oldCluster{madeByPrevious: madeByPrevious{path: oldClusterFixturePath, madeUID: "owned"}}
		o.setTags(t, nil)
		return
	}
	t.Parallel()
	api := oldClusterTestPlatform(t, `{"uid":"replacement","state":"active"}`)
	out := failedChild(t, "TestOldClusterChecksUIDBeforeSettingTags", "TF_ACC=", oldClusterTagsChild+"=1",
		provider.EnvVar("ENDPOINT")+"="+api.URL)
	for _, want := range []string{"refused to set tags: " + oldClusterFixturePath + " is ", "UID:replacement ", `want UID "owned"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("the child didn't report the replacement UID, %q is missing:\n%s", want, out)
		}
	}
}

func oldClusterTestPlatform(t *testing.T, cluster string) *httptest.Server {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/regions/global/auth/token":
			if _, err := w.Write([]byte(`{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)); err != nil {
				t.Error(err)
			}
		case "GET " + oldClusterFixturePath:
			if cluster == "" {
				answerCluster(t, w, "", "")
				return
			}
			if _, err := w.Write([]byte(cluster)); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected platform request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(api.Close)
	return api
}
