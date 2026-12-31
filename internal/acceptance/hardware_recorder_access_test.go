package acceptance

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwarePipelineRecorderRequiresTheChildEndpoint(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	list := filepath.Join(t.TempDir(), "names")
	if err := realapi.StartHardwareSweep(list, sweepFixtureRun, upstream.URL); err != nil {
		t.Fatal(err)
	}
	t.Setenv(realapi.HardwareSweepNames, list)
	recorder := newPipelineRecorder(t, upstream.URL)
	address, err := url.Parse(recorder.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := upstream.Client().Post("http://"+address.Host+"/v1/regions/global/auth/token", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || requests.Load() != 0 {
		t.Fatalf("request without the child endpoint got HTTP %d and reached the API %d times", resp.StatusCode, requests.Load())
	}
}
