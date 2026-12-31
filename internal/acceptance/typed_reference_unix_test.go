//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// lateGroup holds back requests, so that a plan comes to the group before or
// after the cluster that names it, and an apply creates the group after the
// cluster's delete has looked for it.
type lateGroup struct {
	order          planOrder
	cluster, group string
	refuses        atomic.Bool
	deletes, looks atomic.Int64
}

func (l *lateGroup) proxy(t *testing.T, c *cliRun) {
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		l.order.holds(t, req)
		switch {
		case req.Method == http.MethodGet && req.URL.Path == l.group:
			l.looks.Add(1)
		case req.Method == http.MethodDelete && req.URL.Path == l.cluster:
			l.deletes.Add(1)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/security-groups"):
			// The row that creates the group doesn't read it now, so this look is the delete's.
			before := l.looks.Load()
			holdUntil(t, req, "the cluster's delete didn't look for the group", func() bool { return l.looks.Load() > before })
			if l.refuses.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				if _, err := w.Write([]byte(`{"error":{"code":"forbidden","message":"no groups today"}}`)); err != nil {
					t.Error(err)
				}
				return true
			}
		}
		return false
	})
}

// A security group that the configuration names by its ID gives Terraform no
// order, so the replacement can look for it before the same apply creates it.
func TestAccReplacement_ATypedGroupOfTheSameApply(t *testing.T) {
	fakeOnly(t, "it delays requests through a proxy")
	t.Parallel()
	for _, tc := range []struct {
		name                string
		groupFirst, refuses bool
	}{{"created", false, false}, {"refused", false, true}, {"first-created", true, false}, {"first-refused", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-typed-" + tc.name
			scope := "/v1/regions/" + accRegion + "/projects/" + accProject
			c := newCLIRun(t)
			kept := typedGroup("kept", name+"-kept", "")
			c.write(kept + replaceableCluster(name+"-old", ""))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			clusterUID, keptUID := c.heldUID(clusterAddr), c.heldUID(securityGroupType+".kept")

			groups := scope + "/networking/security-groups/" + name
			late := &lateGroup{cluster: scope + "/compute/clusters/" + name + "-old", group: groups + "-new"}
			late.refuses.Store(tc.refuses)
			first, held := clusterAddr, groups+"-kept"
			if tc.groupFirst {
				first, held = securityGroupType+".new", late.cluster
			}
			late.proxy(t, c)
			c.write(kept + replaceableCluster(name+"-new", "  security_groups = [\""+name+"-new\"]\n") +
				typedGroup("new", name+"-new", "  depends_on = ["+securityGroupType+".kept]\n"))
			if out, code := late.order.plan(c, held, []string{first}, "-out=tfplan"); code != 0 {
				t.Fatalf("plan exited %d:\n%s", code, out)
			}
			out, code := c.runCode("apply", "tfplan")
			if tc.refuses {
				if code != 1 || late.deletes.Load() != 0 || c.heldUID(clusterAddr) != clusterUID {
					t.Fatalf("apply exited %d and sent %d deletes for the cluster, whose row has UID %q, want %q:\n%s",
						code, late.deletes.Load(), c.heldUID(clusterAddr), clusterUID, out)
				}
				mustSay(t, "apply", out, "Destination security group not found", "nothing was sent", "apply again")
				late.refuses.Store(false)
				out, code = c.runCode("apply", "-auto-approve")
			}
			if code != 0 || late.deletes.Load() != 1 {
				t.Fatalf("apply exited %d and sent %d deletes for the cluster:\n%s", code, late.deletes.Load(), out)
			}
			c.step("plan after the apply", 0, "No changes", "plan", "-detailed-exitcode")
			if got := c.heldUID(securityGroupType + ".kept"); got != keptUID {
				t.Errorf("the other group has UID %q, want %q", got, keptUID)
			}
			// The typed ID gives the destroy no order either.
			c.must("destroy", "-auto-approve", "-target="+clusterAddr)
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}

func typedGroup(label, id, extra string) string {
	return fmt.Sprintf("resource %q %q {\n  id = %q\n%s}\n", securityGroupType, label, id, extra)
}

func replaceableCluster(id, extra string) string {
	return fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  cluster_type = %q\n  allow_replace = true\n%s}\n", clusterType, id, clusterTypeRef, extra)
}

// The advice is to refer to the group. It holds one step at a time too, where the
// cluster's delete can't wait for the group's create.
func TestAccReplacement_AReferencedGroupOneStepAtATime(t *testing.T) {
	fakeOnly(t, "it only needs the order of the steps")
	t.Parallel()
	const name = "acc-referenced"
	c := newCLIRun(t)
	kept := typedGroup("kept", name+"-kept", "")
	c.write(kept + replaceableCluster(name+"-old", ""))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	keptUID := c.heldUID(securityGroupType + ".kept")
	c.write(kept + replaceableCluster(name+"-new", "  security_groups = ["+securityGroupType+".new.id]\n") + typedGroup("new", name+"-new", ""))
	c.must("apply", "-auto-approve", "-parallelism=1")
	c.step("plan after the apply", 0, "No changes", "plan", "-detailed-exitcode")
	if got := c.heldUID(securityGroupType + ".kept"); got != keptUID {
		t.Errorf("the other group has UID %q, want %q", got, keptUID)
	}
	c.must("destroy", "-auto-approve", "-parallelism=1")
	requireNoManagedState(t, c)
}

// A replacement that stops at a group it can't read or find leaves a row that a
// destroy deletes, with the same configuration and nothing repaired.
func TestAccReplacement_DestroyAfterAGroupStoppedIt(t *testing.T) {
	fakeOnly(t, "it answers for a group through a proxy")
	t.Parallel()
	for _, tc := range []struct {
		name, says string
		forbidden  bool
	}{
		{"forbidden", "Could not check whether the cluster can be replaced", true},
		{"missing", "Destination security group not found", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-stopped-" + tc.name
			scope := "/v1/regions/" + accRegion + "/projects/" + accProject
			c := newCLIRun(t)
			kept := typedGroup("kept", name+"-kept", "")
			c.write(kept + replaceableCluster(name+"-old", ""))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			clusterUID, keptUID := c.heldUID(clusterAddr), c.heldUID(securityGroupType+".kept")

			var looks, writes atomic.Int64
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == scope+"/networking/security-groups/"+name+"-other":
					looks.Add(1)
					if tc.forbidden {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusForbidden)
						if _, err := w.Write([]byte(`{"error":{"code":"forbidden","message":"no groups today"}}`)); err != nil {
							t.Error(err)
						}
					}
					return tc.forbidden
				case req.Method != http.MethodGet && strings.HasPrefix(req.URL.Path, scope):
					writes.Add(1)
				}
				return false
			})
			c.write(kept + replaceableCluster(name+"-new", "  security_groups = [\""+name+"-other\"]\n"))
			c.must("plan", "-out=tfplan")
			looks.Store(0)
			out, code := c.runCode("apply", "tfplan")
			if code != 1 || writes.Load() != 0 || c.heldUID(clusterAddr) != clusterUID {
				t.Fatalf("apply exited %d after %d writes and holds the cluster %q, want %q:\n%s", code, writes.Load(), c.heldUID(clusterAddr), clusterUID, out)
			}
			mustSay(t, "apply", out, tc.says, "othing was sent", "the row stays in state")
			if tc.forbidden && looks.Load() != 1 {
				t.Errorf("apply read the group %d times, want once", looks.Load())
			}
			c.must("destroy", "-auto-approve", "-target="+clusterAddr)
			if got := c.heldUID(securityGroupType + ".kept"); got != keptUID {
				t.Errorf("the other group has UID %q, want %q", got, keptUID)
			}
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}

// The new cluster needs a group that the same apply creates, and the platform
// can't answer for the group. The old cluster stays until a later apply.
func TestAccReplacement_AnOutageOfTheGroupKeepsTheCluster(t *testing.T) {
	fakeOnly(t, "it answers for a group through a proxy")
	t.Parallel()
	const name = "acc-unserved"
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject
	c := newCLIRun(t)
	other := strings.Replace(replaceableCluster(name+"-other", ""), `"test"`, `"other"`, 1)
	kept := typedGroup("kept", name+"-kept", "") + other
	c.write(kept + replaceableCluster(name+"-old", ""))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uids := map[string]string{}
	for _, addr := range []string{clusterAddr, clusterType + ".other", securityGroupType + ".kept"} {
		uids[addr] = c.heldUID(addr)
	}

	var down atomic.Bool
	var refused, deletes atomic.Int64
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, scope) {
			deletes.Add(1)
		}
		if !down.Load() || req.Method != http.MethodGet || req.URL.Path != scope+"/networking/security-groups/"+name+"-new" {
			return false
		}
		refused.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	c.write(kept + typedGroup("new", name+"-new", "") + replaceableCluster(name+"-new", "  security_groups = [\""+name+"-new\"]\n"))
	c.must("plan", "-out=tfplan")
	down.Store(true)
	out, code := c.runCode("apply", "tfplan")
	down.Store(false)
	if code != 1 || refused.Load() == 0 || deletes.Load() != 0 {
		t.Fatalf("apply exited %d after %d refused reads and %d deletes:\n%s", code, refused.Load(), deletes.Load(), out)
	}
	mustSay(t, "apply", out, "Could not check whether the cluster can be replaced", "the row stays in state", "Once the platform answers, apply again.")
	for addr, uid := range uids {
		if got := c.heldUID(addr); got != uid {
			t.Errorf("%s has UID %q after the refused apply, want %q", addr, got, uid)
		}
	}
	if got := fakeUID(t, scope+"/compute/clusters/"+name+"-old"); got != uids[clusterAddr] {
		t.Errorf("the platform has UID %q for the old cluster, want %q", got, uids[clusterAddr])
	}

	c.must("apply", "-auto-approve")
	if got := c.heldUID(clusterAddr); got == uids[clusterAddr] || got == "" {
		t.Errorf("the cluster has UID %q after the second apply, want a new one", got)
	}
	awaitFakeGone(t, scope+"/compute/clusters/"+name+"-old")
	delete(uids, clusterAddr)
	for addr, uid := range uids {
		if got := c.heldUID(addr); got != uid {
			t.Errorf("%s has UID %q after the replacement, want %q", addr, got, uid)
		}
	}
	if c.heldUID(securityGroupType+".new") == "" {
		t.Error("the new group isn't in state")
	}
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

// The platform never answers for a group that the replacement needs. The steps
// in the refusal and in the guide keep the cluster, without another request for
// that group.
func TestAccReplacement_AnOutageThatNeverEndsHasAWayBack(t *testing.T) {
	fakeOnly(t, "it answers for a group through a proxy")
	t.Parallel()
	for _, tc := range []string{"text", "in state", "tainted"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			name := "acc-never-" + strings.ReplaceAll(tc, " ", "-")
			scope := "/v1/regions/" + accRegion + "/projects/" + accProject
			c := newCLIRun(t)
			kept := typedGroup("kept", name+"-kept", "")
			before := replaceableCluster(name+"-old", "  security_groups = ["+securityGroupType+".kept.id]\n")
			silent := name + "-kept"
			var down atomic.Bool
			var refused, deletes atomic.Int64
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, scope) {
					deletes.Add(1)
				}
				if !down.Load() || req.Method != http.MethodGet || req.URL.Path != scope+"/networking/security-groups/"+silent {
					return false
				}
				refused.Add(1)
				w.WriteHeader(http.StatusBadGateway)
				return true
			})
			c.write(kept + before)
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			cluster, group := c.heldUID(clusterAddr), c.heldUID(securityGroupType+".kept")

			added := typedGroup("new", name+"-new", "")
			switch tc {
			case "tainted":
				c.must("taint", clusterAddr)
			case "text":
				silent, added = name+"-new", ""
				c.write(kept + replaceableCluster(name+"-new", "  security_groups = [\""+silent+"\"]\n"))
			default:
				silent = name + "-new"
				c.write(kept + added + before)
				c.must("apply", "-auto-approve")
				c.write(kept + added + replaceableCluster(name+"-new", "  security_groups = [\""+silent+"\"]\n"))
			}
			c.must("plan", "-refresh=false", "-out=tfplan")
			down.Store(true)
			out, code := c.runCode("apply", "tfplan")
			if code != 1 || refused.Load() == 0 || deletes.Load() != 0 {
				t.Fatalf("apply exited %d after %d refused reads and %d deletes:\n%s", code, refused.Load(), deletes.Load(), out)
			}
			mustSay(t, "apply", out, "Could not check whether the cluster can be replaced", "If it never does, put the changed arguments back",
				"or run `terraform untaint '<address>'` if it's tainted")

			switch tc {
			case "tainted":
				c.must("untaint", clusterAddr)
				c.must("plan", "-refresh=false", "-detailed-exitcode")
				// The plan of a tainted row carries no private state, so a
				// refresh records the UID again.
				down.Store(false)
				c.must("apply", "-refresh-only", "-auto-approve")
			case "in state":
				c.write(kept + added + before)
				if out, code := c.runCode("plan"); code != 1 {
					t.Fatalf("the plan that refreshes the silent group exits %d, want 1:\n%s", code, out)
				}
				c.must("state", "rm", securityGroupType+".new")
				t.Cleanup(func() { removeSettledFixture(t, scope+"/networking/security-groups/"+silent) })
				fallthrough
			default:
				c.write(kept + before)
				c.must("apply", "-auto-approve")
				c.must("plan", "-detailed-exitcode")
			}
			held, live := c.heldUID(clusterAddr), fakeUID(t, scope+"/compute/clusters/"+name+"-old")
			if deletes.Load() != 0 || held != cluster || live != cluster {
				t.Errorf("after %d deletes the state has UID %q and the platform %q, want %q", deletes.Load(), held, live, cluster)
			}
			if got := c.heldUID(securityGroupType + ".kept"); got != group {
				t.Errorf("the other group has UID %q, want %q", got, group)
			}
			down.Store(false)
			c.must("destroy", "-auto-approve")
		})
	}
}
