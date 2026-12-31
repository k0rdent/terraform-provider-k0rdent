package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccCompute_ApplyCatalogOutageDoesNotSendRenameBeforeRefusedScale(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, tc := range []struct{ kind, collection, count string }{
		{clusterType, "clusters", "node_count"},
		{instanceGroupType, "instance-groups", "size"},
	} {
		t.Run(tc.collection, func(t *testing.T) {
			t.Parallel()
			checkApplyCatalogOutage(t, tc.kind, tc.collection, tc.count)
		})
	}
}

func checkApplyCatalogOutage(t *testing.T, kind, collection, count string) {
	t.Helper()
	name := "acc-apply-catalog-outage-" + collection
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	ref := boundsVersion("gpu-poolgrow", "eeeeeeee", 1)
	config := func(size, more string) string {
		return editedObject(kind, name, ref, fmt.Sprintf("workers = { %s = %s }", count, size), more)
	}
	c.write(config("2", ""))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()

	var unavailable atomic.Bool
	var catalogReads, resizeWrites atomic.Int32
	object := poolComputeCollection(collection) + "/" + name
	proxyClusterRequestsTo(t, c, c.endpoint(), nil, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodGet && req.URL.Path == ref && unavailable.Load() {
			catalogReads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"error":{"code":403,"message":"catalog withheld by fixture"}}`)
			return true
		}
		if writesTo(req.Method, req.URL.Path, object) && req.Method != http.MethodDelete {
			resizeWrites.Add(1)
		}
		return false
	})
	c.write(config("tonumber(terraform_data.count.output)",
		`display_name = "renamed"`) + "\nresource \"terraform_data\" \"count\" { input = 20 }\n")
	c.must("plan", "-out=edit.tfplan")
	unavailable.Store(true)
	out, code := c.runCode("apply", "edit.tfplan")
	if code != 1 || catalogReads.Load() == 0 || resizeWrites.Load() != 0 {
		t.Errorf("apply exit %d, failed catalog reads %d, writes %d, want 1, at least one read and no writes:\n%s",
			code, catalogReads.Load(), resizeWrites.Load(), out)
	}
	mustSay(t, "apply", out, "Could not check the node pool bounds", "restore the previous pool counts", "Plan and apply again once the catalog returns the node pool bounds", "terraform destroy")
	if strings.Contains(strings.Join(strings.Fields(out), " "), "Run `terraform apply` again") {
		t.Errorf("the refusal recommends a retry for an unavailable catalog entry:\n%s", out)
	}
	c.write(config("2", `display_name = "renamed"`))
	c.must("apply", "-auto-approve")
	if got := resizeWrites.Load(); got != 1 {
		t.Fatalf("restoring the previous counts sent %d writes, want only the metadata update", got)
	}
	c.write(config("3", `display_name = "renamed"`))
	c.must("apply", "-auto-approve")
	if got := resizeWrites.Load(); got != 2 {
		t.Fatalf("separate resize sent %d total writes, want a metadata update and a resize", got)
	}
	requirePoolPlanExit(t, c, 2, "-destroy")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
