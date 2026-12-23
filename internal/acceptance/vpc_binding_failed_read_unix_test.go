//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// One read answers 500 after the platform accepted the binding.
func TestAccVPCSecurityGroups_FailedReadKeepsTheBinding(t *testing.T) {
	fakeOnly(t, "it changes the fake's answer to a read")
	t.Parallel()
	t.Run("another VPC", func(t *testing.T) {
		t.Parallel()
		anotherVPCGetsNoKeepAdvice(t)
	})
	const cluster = "acc-bind-read"
	c := newCLIRun(t)
	vpc := generatedProjectPath + accProject + "/networking/vpcs/vpc-" + cluster
	var armed, failed atomic.Bool
	var writes atomic.Int32
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if !armed.Load() || !strings.HasPrefix(r.URL.Path, vpc) {
			return false
		}
		if r.Method != http.MethodGet {
			writes.Add(1)
			return false
		}
		if r.URL.Path != vpc || writes.Load() == 0 || !failed.CompareAndSwap(false, true) {
			return false
		}
		answerServerError(t, w)
		return true
	})
	c.destroyOnCleanup()
	c.write(vpcBindingConfig(cluster, "acc-bind-read-group", true))
	c.must("apply", "-auto-approve", "-target="+clusterType+".test", "-target="+securityGroupType+".test")
	armed.Store(true)
	out, ok := c.run("apply", "-auto-approve")
	if ok || c.cliInstance(vpcBindingAddr).Status != "tainted" {
		t.Fatalf("the failed read didn't taint the binding:\n%s", out)
	}
	requireKeepAdvice(t, out)
	sent := writes.Load()
	c.must("untaint", vpcBindingAddr)
	c.must("apply", "-auto-approve")
	if n := writes.Load(); n != sent {
		t.Errorf("the advised steps sent %d more writes to the VPC", n-sent)
	}
	armed.Store(false)
}

// The VPC is another object by the time the accepted binding is read back.
func anotherVPCGetsNoKeepAdvice(t *testing.T) {
	const cluster = "acc-bind-other"
	c := newCLIRun(t)
	vpc := generatedProjectPath + accProject + "/networking/vpcs/vpc-" + cluster
	var armed, written atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if armed.Load() && strings.HasPrefix(resp.Request.URL.Path, vpc) && resp.Request.Method != http.MethodGet {
			written.Store(true)
		}
		if !armed.Load() || !written.Load() || !pipelineResponseIs(resp, http.MethodGet, vpc, http.StatusOK) {
			return nil
		}
		return editPipelineResponseBody(resp, func(row map[string]any) { loseObject(row, "another UID") })
	}, nil)
	c.destroyOnCleanup()
	c.write(vpcBindingConfig(cluster, "acc-bind-other-group", true))
	c.must("apply", "-auto-approve", "-target="+clusterType+".test", "-target="+securityGroupType+".test")
	armed.Store(true)
	out, ok := c.run("apply", "-auto-approve")
	armed.Store(false)
	if ok || !written.Load() {
		t.Fatalf("the binding passed on another VPC:\n%s", out)
	}
	if strings.Contains(out, "terraform untaint") {
		t.Errorf("the error gives steps to keep a binding on another VPC:\n%s", out)
	}
}
