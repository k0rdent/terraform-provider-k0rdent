//go:build unix

package acceptance

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// TestAccTokenEndpointUnreachable_InterruptedRunSaysSo checks that an error
// after Ctrl-C during a slow token request identifies the interruption without
// blaming the endpoint.
func TestAccTokenEndpointUnreachable_InterruptedRunSaysSo(t *testing.T) {
	fakeOnly(t, "it points the provider at an endpoint that never answers")
	t.Parallel()
	asked, stop := make(chan struct{}), make(chan struct{})
	var once sync.Once
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		once.Do(func() { close(asked) })
		<-stop
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(stop) })
	c := newCLIRun(t)
	c.addEnv(provider.EnvVar("ENDPOINT"), slow.URL)
	c.write(formatHCL(fmt.Sprintf("data %q \"x\" {}\ndata %q \"x\" {\nid = \"one\"\n}\n", provider.ResourceName("regions"), networkType)))
	cmd := c.command("plan", "-no-color")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-asked:
	case <-time.After(time.Minute):
		t.Error("the provider asked for no token")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Error(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("the interrupted plan passed")
	}
	mustSay(t, "the interrupted plan", out.String(), "because the run was interrupted")
	if strings.Contains(out.String(), "Check the configured endpoint") {
		t.Errorf("the interrupted plan blames the endpoint:\n%s", out.String())
	}
}
