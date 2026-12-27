package acceptance

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

// writesOf collects the writes that c sends from now on.
func writesOf(t *testing.T, c *cliRun) func() string {
	t.Helper()
	var mu sync.Mutex
	var sent []string
	proxyClusterRequests(t, c, nil, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet && !strings.HasSuffix(req.URL.Path, "/auth/token") {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, req.Method+" "+req.URL.Path)
		}
		return false
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		got := strings.Join(sent, ", ")
		sent = nil
		return got
	}
}

// A teardown runs with `adopt_only = true` from start to end, and there may be
// nothing left to delete. Terraform plans the whole configuration before it
// plans the destroy, so the provider first sees the create of a missing
// cluster. The destroy ends well all the same, and sends nothing.
func TestAccCluster_AdoptOnlyDestroyWithNothingToDelete(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it removes and replaces the cluster on the platform")
	const extra = keepCreate + "  create_token = \"adopt-destroy-token\"\n"
	for _, left := range []string{"never made", "gone", "another in its place"} {
		for how, args := range map[string][]string{
			"saved plan": nil, "plan saved before": nil,
			"terraform destroy": {"destroy", "-auto-approve"}, "without a refresh": {"destroy", "-auto-approve", "-refresh=false"},
		} {
			t.Run(left+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := dashed("acc-adopt-destroy", left, how)
				path := clusterAPIPath(name)
				c := newCLIRun(t)
				sent := writesOf(t, c)
				if left != "never made" {
					t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
					c.write(importedFailed(name, "acceptance", extra))
					c.must("apply", "-auto-approve")
				}
				c.write(importedFailed(name, "acceptance", extra+"  adopt_only = true\n"))
				if how == "plan saved before" {
					c.must("plan", "-destroy", "-out=destroy.tfplan")
				}
				another := ""
				switch left {
				case "gone":
					cancelAndRemoveFromFake(t, name)
					awaitFakeGone(t, path)
				case "another in its place":
					another = replaceSeededCluster(t, name, "their-token")
				}
				sent()

				if how == "saved plan" {
					c.must("plan", "-destroy", "-out=destroy.tfplan")
				}
				if args == nil {
					args = []string{"apply", "destroy.tfplan"}
				}
				c.must(args...)
				if got := sent(); got != "" {
					t.Errorf("the destroy sent %s", got)
				}
				requireNoManagedState(t, c)
				status, _, err := readFake(path)
				if err != nil || another == "" && status != http.StatusNotFound || another != "" && fakeUID(t, path) != another {
					t.Errorf("the platform answers %d for the cluster (%v), want %q", status, err, another)
				}
			})
		}
	}
}
