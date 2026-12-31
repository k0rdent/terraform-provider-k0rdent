package acceptance

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	keepsDoubtful  = "This apply doesn't replace cluster"
	recoveredSince = "isn't `failed` any more, so it"
	replacesLast   = "  lifecycle { create_before_destroy = true }\n"
)

// doubtfulCreates leave a tainted row over a cluster that was `active`.
// begin makes the cluster fail, and settle is what happens to it after the
// first apply.
var doubtfulCreates = map[string]struct {
	id            string
	begin, settle func(b *builtCluster)
}{
	"another operation makes it active": {"over", func(b *builtCluster) {
		b.failAfter(0)
		var failed atomic.Int64
		b.editFirst(func(row, operation map[string]any) {
			now := time.Now().UTC().Format(time.RFC3339Nano)
			if failed.Add(1) <= 2 {
				operation["completedAt"] = now // The platform can still recover it.
				return
			}
			readsActive(row, operation)
			operation["executionId"], operation["startedAt"] = "of-the-groups", now
		})
	}, func(*builtCluster) {}},
	"it fails after it was active": {"after", func(b *builtCluster) {
		b.failAfter(1)
		b.editFirst(func(_, _ map[string]any) {})
	}, func(*builtCluster) {}},
	"it finishes after it failed": {"late", func(b *builtCluster) {
		b.failAfter(0)
		b.editFirst(func(_, _ map[string]any) {})
	}, func(b *builtCluster) { b.failAfter(neverFails) }},
	"a read fails after it was active": {"unread", func(b *builtCluster) {
		b.failAfter(1)
		b.unreadable = true
	}, func(b *builtCluster) { b.failAfter(neverFails) }},
}

func readsActive(row, operation map[string]any) {
	row["state"], operation["status"] = "active", "succeeded"
	delete(row, "stateReason")
	delete(row, "stateMessage")
	delete(operation, "reason")
	delete(operation, "stages")
}

// editFirst edits the reads of the first cluster. The one that replaces it is
// `active`. Stages after a failed one read `pending`, as on the platform.
func (b *builtCluster) editFirst(edit func(row, operation map[string]any)) {
	var first atomic.Value
	b.edit = func(row, operation map[string]any) {
		first.CompareAndSwap(nil, row["uid"])
		if row["uid"] != first.Load() {
			readsActive(row, operation)
			return
		}
		operation["stages"] = []any{
			map[string]any{"key": "deploying-cluster", "status": "failed"},
			map[string]any{"key": "bootstrapping-cluster", "status": "pending"},
			map[string]any{"key": "waiting-for-nodes", "status": "pending"},
		}
		edit(row, operation)
	}
}

// requireNotReplaced runs an apply that has to fail and keep the cluster.
func (b *builtCluster) requireNotReplaced(args ...string) {
	b.t.Helper()
	out, code := b.runCode(args...)
	if code != 1 {
		b.t.Fatalf("%v exited %d, want 1:\n%s", args, code, out)
	}
	b.requireNoDelete(out)
	if strings.Contains(out, recoveredSince) && (slices.Contains(args, "-refresh=false") || slices.Contains(args, "unread")) {
		// The row still says `failed`, and only a refresh can mark it.
		mustSay(b.t, "the apply without a refresh", out, "Plan again, without `-refresh=false`", "its error says how to keep the cluster or replace it")
		return
	}
	mustSay(b.t, "the next apply", out, keepsDoubtful, "`on_failed = \"keep\"`", "terraform untaint '<address>'", "`allow_replace = true`")
}

func (b *builtCluster) requireNoDelete(out string) {
	b.t.Helper()
	b.requireKept(out)
	if sent := b.deletes.Load(); sent != 0 {
		b.t.Fatalf("%d deletes were sent, want none:\n%s", sent, out)
	}
}

// After a failed create, the provider blocks automatic replacement of a cluster
// that is or was `active`. The test follows the diagnostic's steps to keep or
// replace the cluster and also checks that an explicit destroy works.
func TestAccCluster_ADoubtfulCreateIsNotReplaced(t *testing.T) {
	t.Parallel()
	ways := map[string]func(b *builtCluster){
		"keep": func(b *builtCluster) {
			b.configure("", keepFailed)
			b.must("untaint", clusterAddr)
			b.requireKept(b.must("apply", "-auto-approve"))
			b.must("plan", "-detailed-exitcode")
			b.must("destroy", "-auto-approve")
		},
		"replace": func(b *builtCluster) {
			b.configure("", "  allow_replace = true\n")
			mustSay(b.t, "the replacement", b.must("apply", "-auto-approve"), "1 added, 0 changed, 1 destroyed")
			if fakeUID(b.t, b.path) == b.uid {
				b.t.Fatal("`allow_replace` didn't replace the cluster")
			}
			b.configure("", "")
			b.must("apply", "-auto-approve")
			b.must("plan", "-detailed-exitcode")
			b.must("destroy", "-auto-approve")
		},
		"destroy": func(b *builtCluster) {
			mustSay(b.t, "the destroy", b.must("destroy", "-auto-approve"), "2 destroyed")
		},
		"destroy without a refresh": func(b *builtCluster) {
			mustSay(b.t, "the destroy", b.must("destroy", "-auto-approve", "-refresh=false"), "2 destroyed")
		},
	}
	for name, tc := range doubtfulCreates {
		for way, follow := range ways {
			t.Run(name+", "+way, func(t *testing.T) {
				t.Parallel()
				b := newBuiltCluster(t, "acc-doubt-"+tc.id+"-"+strings.ReplaceAll(way, " ", "-"))
				tc.begin(b)
				b.configure("", "")
				out, code := b.runCode("apply", "-auto-approve")
				if code != 1 {
					t.Fatalf("the create exited %d, want 1:\n%s", code, out)
				}
				b.uid = fakeUID(t, b.path)
				beside := fakeUID(t, projectAPIPath("/networking/networks/"+b.id+"-net"))
				tc.settle(b)
				steps := []func(){
					func() { b.requireNotReplaced("apply", "-auto-approve", "-refresh=false") },
					func() { b.must("plan", "-out=saved"); b.requireNotReplaced("apply", "saved") },
					func() { b.requireNotReplaced("apply", "-auto-approve") },
					func() { b.must("plan", "-refresh=false", "-out=unread"); b.requireNotReplaced("apply", "unread") },
				}
				// Vary which apply mode runs first. Each apply can save the state
				// entry for the next step.
				for i := range steps {
					steps[(i+len(way))%len(steps)]()
				}
				if got := fakeUID(t, projectAPIPath("/networking/networks/"+b.id+"-net")); got != beside {
					t.Fatalf("the network beside the cluster is %q, want %q", got, beside)
				}
				follow(b)
			})
		}
	}
}

// recovered is a cluster that became `active` after its create failed, with the
// next apply refused.
func recovered(t *testing.T, id string) *builtCluster {
	t.Helper()
	b := newBuiltCluster(t, id)
	late := doubtfulCreates["it finishes after it failed"]
	late.begin(b)
	b.configure("", "")
	if out, code := b.runCode("apply", "-auto-approve"); code != 1 {
		t.Fatalf("the create exited %d, want 1:\n%s", code, out)
	}
	b.uid = fakeUID(t, b.path)
	late.settle(b)
	b.requireNotReplaced("apply", "-auto-approve")
	return b
}

// An update in place clears the mark, and `terraform taint` works as usual.
func TestAccCluster_AnUpdateClearsTheDoubt(t *testing.T) {
	t.Parallel()
	b := recovered(t, "acc-doubt-cleared")
	b.configure("", keepFailed)
	b.must("untaint", clusterAddr)
	b.requireKept(b.must("apply", "-auto-approve"))
	if out := b.must("state", "show", "-no-color", clusterAddr); strings.Contains(out, "doubtful_create") {
		t.Fatalf("the update left the mark:\n%s", out)
	}
	b.must("taint", clusterAddr)
	b.configure("", "")
	mustSay(t, "the taint", b.must("apply", "-auto-approve"), "1 added, 0 changed, 1 destroyed")
	b.must("destroy", "-auto-approve")
}

// A `terraform taint` of a cluster that still has the mark replaces it only
// with `allow_replace`, as the error says.
func TestAccCluster_ATaintOfAMarkedClusterAsksFirst(t *testing.T) {
	t.Parallel()
	b := recovered(t, "acc-doubt-taint")
	b.must("untaint", clusterAddr)
	b.requireKept(b.must("apply", "-auto-approve"))
	b.must("plan", "-detailed-exitcode")

	b.must("taint", clusterAddr)
	b.requireNotReplaced("apply", "-auto-approve")
	out, _ := b.runCode("apply", "-auto-approve")
	mustSay(t, "the refused taint", out, "If you marked it with `terraform taint`, this apply is refused for the same reason",
		"set `allow_replace = true` on this resource, apply again, then remove `allow_replace`")
	b.configure("", "  allow_replace = true\n")
	mustSay(t, "the replacement", b.must("apply", "-auto-approve"), "1 added, 0 changed, 1 destroyed")
	b.configure("", "")
	b.must("apply", "-auto-approve")
	b.must("plan", "-detailed-exitcode")
	b.must("destroy", "-auto-approve")
}

// A create that never read `active` is still replaced without a question.
func TestAccCluster_AFailedCreateIsStillReplaced(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"":                  {"apply", "-auto-approve"},
		"without a refresh": {"apply", "-auto-approve", "-refresh=false"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBuiltCluster(t, "acc-doubt-none"+map[bool]string{true: "-unread"}[len(args) == 3])
			b.failAfter(0)
			b.editFirst(func(_, _ map[string]any) {})
			b.configure("", "")
			if out, code := b.runCode("apply", "-auto-approve"); code != 1 {
				t.Fatalf("the create exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the next apply", b.must(args...), "1 added, 0 changed, 1 destroyed")
			b.must("destroy", "-auto-approve")
		})
	}
}

// A new run finds the failed create of a lost one. The platform shows that the
// cluster never came up, so nothing says it may be in use, and it's replaced.
func TestAccCluster_AFailedCreateOfALostRunIsReplaced(t *testing.T) {
	t.Parallel()
	b := newBuiltCluster(t, "acc-doubt-lost")
	b.failAfter(0)
	b.editFirst(func(row, _ map[string]any) { delete(row, "controlPlane") })
	b.configure("", "")
	if out, code := b.runCode("apply", "-auto-approve"); code != 1 {
		t.Fatalf("the create exited %d, want 1:\n%s", code, out)
	}
	b.uid = fakeUID(t, b.path)
	b.must("state", "rm", clusterAddr)
	out, code := b.runCode("apply", "-auto-approve")
	b.requireNoDelete(out)
	if code != 1 {
		t.Fatalf("the takeover exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the takeover", out, "The cluster's create failed", "the next plan replaces it")
	mustNotSay(t, "the takeover", out, "the next apply can delete it")
	mustSay(t, "the next apply", b.must("apply", "-auto-approve"), "1 added, 0 changed, 1 destroyed")
	if fakeUID(t, b.path) == b.uid {
		t.Fatal("the failed cluster wasn't replaced")
	}
	b.must("plan", "-detailed-exitcode")
	b.must("destroy", "-auto-approve")
}

// With `create_before_destroy` the new create finds the same cluster, so
// nothing is deleted. The plan says that the apply takes the cluster over.
func TestAccCluster_ADoubtfulCreateBeforeDestroy(t *testing.T) {
	t.Parallel()
	for name, tc := range doubtfulCreates {
		for _, keep := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", keep"}[keep], func(t *testing.T) {
				t.Parallel()
				b := newBuiltCluster(t, "acc-doubt-cbd-"+tc.id+map[bool]string{true: "-keep"}[keep])
				tc.begin(b)
				b.configure("", replacesLast)
				if out, code := b.runCode("apply", "-auto-approve"); code != 1 {
					t.Fatalf("the create exited %d, want 1:\n%s", code, out)
				}
				b.uid = fakeUID(t, b.path)
				tc.settle(b)
				mustSay(t, "the plan", b.must("plan"), "may be in use", "takes an `active` cluster over again without an error", "terraform untaint '<address>'")
				if keep {
					b.configure("", replacesLast+keepFailed)
					b.must("untaint", clusterAddr)
					b.must("apply", "-auto-approve")
				} else {
					for _, args := range [][]string{{"apply", "-auto-approve", "-refresh=false"}, {"apply", "-auto-approve"}} {
						if out, code := b.runCode(args...); code != 0 && tc.id != "after" {
							t.Fatalf("%v exited %d, want 0:\n%s", args, code, out)
						}
					}
				}
				b.requireNoDelete("")
				b.must("destroy", "-auto-approve")
			})
		}
	}
}

// A failed cluster that an import brought in gets the mark once it turns
// `active`, and stays until the user says otherwise.
func TestAccCluster_AnImportedFailureThatRecoversIsMarked(t *testing.T) {
	t.Parallel()
	b := newBuiltCluster(t, "acc-doubt-import")
	b.display = "imported"
	b.failAfter(0)
	b.editFirst(func(_, _ map[string]any) {})
	b.configure("", "")
	if out, code := b.runCode("apply", "-auto-approve"); code != 1 {
		t.Fatalf("the create exited %d, want 1:\n%s", code, out)
	}
	b.uid = fakeUID(t, b.path)
	b.must("state", "rm", clusterAddr)
	b.must("import", clusterAddr, b.id)
	if out := b.must("state", "show", "-no-color", clusterAddr); strings.Contains(out, "doubtful_create") {
		t.Fatalf("the import set the mark on a failed cluster:\n%s", out)
	}

	b.failAfter(neverFails)
	b.requireKept(b.must("plan", "-detailed-exitcode"))
	b.requireKept(b.must("apply", "-auto-approve", "-refresh-only"))
	mustSay(t, "the state", b.must("state", "show", "-no-color", clusterAddr), "doubtful_create", b.uid)
	b.must("taint", clusterAddr)
	b.requireNotReplaced("apply", "-auto-approve")
	mustSay(t, "the destroy", b.must("destroy", "-auto-approve"), "2 destroyed")
}

// An apply without a refresh finds that the cluster has recovered. Following
// its error leads to the one that says how to keep the cluster, also if the
// create went well and the user tainted the cluster while it was `failed`.
func TestAccCluster_ARecoveredClusterAsksForARefresh(t *testing.T) {
	t.Parallel()
	for name, begin := range map[string]func(b *builtCluster){
		"create": func(b *builtCluster) {
			tc := doubtfulCreates["it finishes after it failed"]
			tc.begin(b)
			b.configure("", "")
			if out, code := b.runCode("apply", "-auto-approve"); code != 1 {
				t.Fatalf("the create exited %d, want 1:\n%s", code, out)
			}
			b.uid = fakeUID(t, b.path)
			tc.settle(b)
		},
		"later": func(b *builtCluster) {
			b.create("")
			b.failAfter(0)
			b.must("apply", "-refresh-only", "-auto-approve")
			b.must("taint", clusterAddr)
			b.failAfter(neverFails)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBuiltCluster(t, "acc-doubt-refresh-"+name)
			begin(b)
			out, code := b.runCode("apply", "-auto-approve", "-refresh=false")
			b.requireNoDelete(out)
			if code != 1 {
				t.Fatalf("the apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the apply without a refresh", out, recoveredSince, "Plan again, without `-refresh=false`")
			b.must("plan", "-out=again")
			out, code = b.runCode("apply", "again")
			b.requireNoDelete(out)
			if code != 1 {
				t.Fatalf("the second apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the second apply", out, keepsDoubtful, "To keep the cluster, set `on_failed = \"keep\"`", "To delete it and create a new one, set `allow_replace = true`")
			b.configure("", keepFailed)
			b.must("untaint", clusterAddr)
			b.requireNoDelete(b.must("apply", "-auto-approve"))
			b.must("plan", "-detailed-exitcode")
			b.must("destroy", "-auto-approve")
		})
	}
}

// A cluster that failed after its create and recovered is in no doubt. It gets
// no mark, and `terraform taint` replaces it as usual.
func TestAccCluster_ALaterFailureThatRecoversIsNotMarked(t *testing.T) {
	t.Parallel()
	b := newBuiltCluster(t, "acc-doubt-day-two")
	b.display = "imported"
	b.failAfter(neverFails)
	b.editFirst(func(_, _ map[string]any) {})
	b.configure("", "")
	b.must("apply", "-auto-approve")
	b.uid = fakeUID(t, b.path)
	b.failAfter(0)
	b.must("apply", "-auto-approve", "-refresh-only")
	mustSay(t, "the state", b.must("state", "show", "-no-color", clusterAddr), `= "failed"`)

	b.failAfter(neverFails)
	b.requireKept(b.must("apply", "-auto-approve", "-refresh-only"))
	mustNotSay(t, "the state", b.must("state", "show", "-no-color", clusterAddr), "doubtful_create")
	b.must("taint", clusterAddr)
	mustSay(t, "the taint", b.must("apply", "-auto-approve"), "1 added, 0 changed, 1 destroyed")
	b.must("destroy", "-auto-approve")
}
