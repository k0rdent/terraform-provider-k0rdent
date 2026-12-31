package realapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

func TestSweepProxyRecordsTheCreateTokenBeforeSending(t *testing.T) {
	t.Parallel()
	const token = "fixture-create-request"
	body := fmt.Sprintf(`{"id":"ours","tags":{%q:%q}}`, recovery.CreateTokenTag, token)
	var list string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := os.ReadFile(list)
		if err != nil || !strings.Contains(string(raw), "create-proof\tcluster\tours\t") || strings.Contains(string(raw), token) {
			t.Errorf("the create reached the API before the journal had its token proof: %v", err)
		}
		if got, err := io.ReadAll(req.Body); err != nil || string(got) != body {
			t.Errorf("the API received %q, want %q: %v", got, body, err)
		}
		dropConnection(w)
	}))
	defer upstream.Close()
	list = newSweepTestList(t, upstream.URL)
	key := envVar("ENDPOINT")
	cmd := exec.Command("unused")
	cmd.Env = []string{HardwareSweepNames + "=" + list, HardwareSweepRun + "=" + sweepTestRun, key + "=" + upstream.URL}
	stop, err := startSweepProxy(cmd, tfAction{operation: tfApply}, upstream.URL, func(err error) { t.Error(err) }, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	childEndpoint := sweepEnvValue(cmd.Env, key)
	if resp, err := sweepTestClient().Post(childEndpoint+sweepTestScope+"/compute/clusters", "application/json", strings.NewReader(body)); err == nil {
		defer resp.Body.Close()
		t.Fatalf("the recorder returned HTTP %d after the API dropped the response", resp.StatusCode)
	}
}
