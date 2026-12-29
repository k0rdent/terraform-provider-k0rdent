//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// rowReads overlaps the refreshes of two rows for the same object. The provider
// counts each row before reading the object. For both reads to see a count of
// two, both requests must start before either response arrives. Terraform
// doesn't guarantee that order.
type rowReads struct {
	t    *testing.T
	path string

	mu     sync.Mutex
	armed  bool
	first  chan struct{} // Not nil while the first read waits for the second.
	paired bool
}

func pairRowReads(t *testing.T, c *cliRun, path string) *rowReads {
	t.Helper()
	r := &rowReads{t: t, path: path}
	proxyClusterRequests(t, c, nil, r.hold)
	return r
}

// overlap pairs the next two reads of the object while run runs.
func (r *rowReads) overlap(run func()) {
	r.t.Helper()
	r.mu.Lock()
	r.armed = true
	r.mu.Unlock()
	run()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.paired {
		r.t.Fatalf("the reads of %s for two rows never overlapped", r.path)
	}
}

func (r *rowReads) hold(_ http.ResponseWriter, req *http.Request) bool {
	if req.Method != http.MethodGet || req.URL.Path != r.path {
		return false
	}
	r.mu.Lock()
	if !r.armed {
		r.mu.Unlock()
		return false
	}
	if r.first != nil {
		close(r.first)
		r.armed, r.paired = false, true
		r.mu.Unlock()
		return false
	}
	second := make(chan struct{})
	r.first = second
	r.mu.Unlock()
	select {
	case <-second:
	case <-req.Context().Done():
		r.t.Errorf("the first read of %s ended before a second one came: %v", r.path, req.Context().Err())
	case <-time.After(time.Minute):
		r.t.Errorf("no second read of %s came within a minute of the first", r.path)
	}
	return false
}

// TestAccDestroyWithoutRefresh_KeepsTheOnlyRow removes a second address from
// state after refresh counted two rows. Without another refresh, the provider
// can't tell whether both rows remain. It must preserve the object and its last
// row.
func TestAccDestroyWithoutRefresh_KeepsTheOnlyRow(t *testing.T) {
	fakeOnly(t, "it takes an object over at a second address against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, tc := range []struct {
			name string
			plan []string
			args []string
		}{
			{name: "destroy", args: []string{"destroy", "-auto-approve", "-refresh=false"}},
			{name: "saved-destroy-plan", plan: []string{"plan", "-destroy", "-refresh=false", "-out=destroy.tfplan"}, args: []string{"apply", "destroy.tfplan"}},
			{name: "replace", args: []string{"apply", "-auto-approve", "-refresh=false", "-replace=" + k.resource + ".a"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				c.destroyOnCleanup()
				id := "acc-count-" + k.name + "-" + tc.name
				reads := pairRowReads(t, c, k.collection+"/"+id)
				first := k.block("a", id, "")
				writeAliased(c, first)
				c.must("apply", "-auto-approve")
				before := k.object(t, id)

				// Its ID is known only at apply, so the plan can't refuse it.
				second := strings.Replace(k.block("b", id, ""), fmt.Sprintf("%q", id), "terraform_data.id.output", 1) +
					fmt.Sprintf("resource \"terraform_data\" \"id\" {\n  input = %q\n}\n", id)
				writeAliased(c, first, second)
				c.must("apply", "-auto-approve")
				writeAliased(c, first)
				reads.overlap(func() { c.must("apply", "-auto-approve") })
				requireOneObject(t, c, k, id)

				if tc.plan != nil {
					c.must(tc.plan...)
				}
				out, code := c.runCode(tc.args...)
				if code != 1 {
					t.Errorf("%s exited %d, want 1:\n%s", tc.name, code, out)
				}
				mustSay(t, tc.name, out, "Another address may hold", id, "Nothing was deleted", "`-refresh=false`")
				if after := k.object(t, id); after != before {
					t.Errorf("%s changed the object from %s to %q", tc.name, before, after)
				}
				if list := k.addresses(c); len(list) != 1 {
					t.Errorf("state holds %v, want the row of the object", list)
				}

				c.must("destroy", "-auto-approve")
				if left := k.object(t, id); left != "" {
					t.Errorf("the destroy with a refresh left %s", left)
				}
				requireNoManagedState(t, c)
			})
		}
	})
}
