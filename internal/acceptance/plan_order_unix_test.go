//go:build unix

package acceptance

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// planOrder holds back the reads of one object until Terraform is done with other
// addresses. Terraform's own log says when that is.
type planOrder struct{ gate atomic.Pointer[planGate] }

type planGate struct {
	held, log string
	addresses []string
	reads     atomic.Int64
}

// plan gates reads of the object at `held`. The first read waits for the first
// address, the second for the second address, and subsequent reads for the last address.
func (o *planOrder) plan(c *cliRun, held string, addresses []string, args ...string) (out string, code int) {
	c.t.Helper()
	gate := &planGate{held: held, log: filepath.Join(c.t.TempDir(), "core.log"), addresses: addresses}
	c.addEnv("TF_LOG_CORE", "TRACE")
	c.addEnv("TF_LOG_PATH", gate.log)
	o.gate.Store(gate)
	defer func() {
		o.gate.Store(nil)
		c.addEnv("TF_LOG_CORE", "")
		c.addEnv("TF_LOG_PATH", "")
	}()
	return c.runCode(append([]string{"plan"}, args...)...)
}

func (o *planOrder) holds(t *testing.T, req *http.Request) {
	gate := o.gate.Load()
	if gate == nil || req.Method != http.MethodGet || req.URL.Path != gate.held {
		return
	}
	line := "vertex \"" + gate.addresses[min(int(gate.reads.Add(1)), len(gate.addresses))-1] + "\": visit complete"
	holdUntil(t, req, "Terraform's log never showed "+line, func() bool {
		log, err := os.ReadFile(gate.log)
		// The validation before the plan logs the same line.
		_, planning, _ := strings.Cut(string(log), "Starting graph walk: walkPlan")
		return err == nil && strings.Contains(planning, line)
	})
}

// holdUntil keeps a request waiting until seen reports true.
func holdUntil(t *testing.T, req *http.Request, otherwise string, seen func() bool) {
	if !testwait.Within(req.Context(), gateLimit, 20*time.Millisecond, func(context.Context) bool { return seen() }) {
		t.Error(otherwise)
	}
}
