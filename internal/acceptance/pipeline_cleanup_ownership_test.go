package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPipelineCleanupRefusesTokenOnlyReplacement(t *testing.T) {
	const child = "PIPELINE_TOKEN_REPLACEMENT_FIXTURE"
	if os.Getenv(child) == "1" {
		var gone atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				t.Log("DELETE reached the replacement")
				gone.Store(true)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if gone.Load() {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, pipelineNotFound)
				return
			}
			fmt.Fprintf(w, `{"uid":"replacement","state":"active","tags":{%q:"run-token"}}`, createTokenKey)
		}))
		p := newPipelineDeletionFixture(t, server)
		p.token = "run-token"
		p.owned = map[string]bool{"original": true}
		p.cleanup()
		return
	}

	t.Parallel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPipelineCleanupRefusesTokenOnlyReplacement$", "-test.v")
	cmd.Env = append(quietEnviron(), child+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "cleanup refused unowned UID replacement") ||
		strings.Contains(string(out), "DELETE reached the replacement") {
		t.Fatalf("cleanup must report the replacement and leave it present: %v\n%s", err, out)
	}
}
