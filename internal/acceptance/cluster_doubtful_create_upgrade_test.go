package acceptance

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const needsRefresh = "This resource needs a refresh before it's replaced"

// v010Mirror installs the published v0.1.0, and is "" where that doesn't run.
func v010Mirror(t *testing.T) string {
	t.Helper()
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return ""
	}
	fakeOnly(t, "edits the platform's answers")
	return mirrorRelease(t, "0.1.0")
}

// underV010 runs f with the published v0.1.0 in place of this version.
func (b *builtCluster) underV010(mirror string, f func()) {
	b.t.Helper()
	now := b.rc
	defer func() { b.rc = now }()
	b.rc = mirror
	f()
}

// configureOld writes a configuration that v0.1.0 also takes.
func (b *builtCluster) configureOld(extras string) {
	b.t.Helper()
	b.write(importedFailed(b.id, "", extras) + besideNetwork(b.id))
}

// createUnderV010 applies with v0.1.0, and leaves the configuration without the
// create timeout that a create which never ends needs here.
func (b *builtCluster) createUnderV010(mirror string, want int, extras string) {
	b.t.Helper()
	b.underV010(mirror, func() {
		writeFile(b.t, filepath.Join(b.dir, "main.tf"), requirePrevious("0.1.0")+
			importedFailed(b.id, "", extras+"  timeouts {\n    create = \"20s\"\n  }\n")+besideNetwork(b.id))
		b.must("init", "-input=false")
		if out, code := b.runCode("apply", "-auto-approve"); code != want {
			b.t.Fatalf("v0.1.0 exited %d, want %d:\n%s", code, want, out)
		}
	})
	b.uid = fakeUID(b.t, b.path)
	b.configureOld(extras)
}

func stillCreating(row, operation map[string]any) {
	row["state"], operation["status"] = "creating", "running"
	delete(row, "stateReason")
	delete(row, "stateMessage")
	delete(operation, "reason")
	delete(operation, "completedAt")
	delete(operation, "stages")
}

// oldCreates describes state entries left after v0.1.0 stopped waiting for a
// create. The cluster becomes `active` after the `between` callback runs.
var oldCreates = map[string]struct {
	id      string
	reads   func(row, operation map[string]any)
	between func(b *builtCluster, mirror string)
	// saved is set if between saved the row's UID.
	saved bool
}{
	"it finishes after it failed": {"late", func(_, _ map[string]any) {}, nil, false},
	"it finishes after a timeout": {"slow", stillCreating, nil, false},
	"v0.1.0 read it while it ran": {"seen", stillCreating, func(b *builtCluster, mirror string) {
		b.underV010(mirror, func() { b.must("apply", "-refresh-only", "-auto-approve") })
	}, false},
	"this version read it while it ran": {"read", stillCreating, func(b *builtCluster, _ string) {
		b.must("apply", "-refresh-only", "-auto-approve")
	}, true},
	"the row lost its UID": {"lost", func(_, _ map[string]any) {}, func(b *builtCluster, _ string) {
		state := regexp.MustCompile(`"private": "[^"]*"`).ReplaceAllString(b.must("state", "pull"), `"private": "e30="`)
		writeFile(b.t, filepath.Join(b.dir, "lost"), strings.Replace(state, `"serial": `, `"serial": 9`, 1))
		b.must("state", "push", "lost")
	}, false},
}

func (b *builtCluster) requireNeedsRefresh(args ...string) {
	b.t.Helper()
	out, code := b.runCode(args...)
	if code != 1 {
		b.t.Fatalf("%v exited %d, want 1:\n%s", args, code, out)
	}
	b.requireNoDelete(out)
	mustSay(b.t, "the apply without a refresh", out, needsRefresh)
}

// A create that v0.1.0 stopped waiting for can finish later. The upgraded
// provider blocks automatic replacement of that cluster, and the steps in
// the diagnostic let the user keep or replace it.
func TestAccCluster_UpgradeFromV010KeepsADoubtfulCreate(t *testing.T) {
	t.Parallel()
	mirror := v010Mirror(t)
	if mirror == "" {
		return
	}
	ways := map[string]func(b *builtCluster){
		"keep": func(b *builtCluster) {
			b.configureOld(keepFailed)
			b.must("untaint", clusterAddr)
			b.requireKept(b.must("apply", "-auto-approve"))
			b.must("plan", "-detailed-exitcode")
			b.must("destroy", "-auto-approve")
		},
		"replace": func(b *builtCluster) {
			b.configureOld("  allow_replace = true\n")
			mustSay(b.t, "the replacement", b.must("apply", "-auto-approve"), "1 added, 0 changed, 1 destroyed")
			if fakeUID(b.t, b.path) == b.uid {
				b.t.Fatal("`allow_replace` didn't replace the cluster")
			}
			b.configureOld("")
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
	for name, tc := range oldCreates {
		for way, follow := range ways {
			t.Run(name+", "+way, func(t *testing.T) {
				t.Parallel()
				b := newBuiltCluster(t, "acc-old-"+tc.id+"-"+strings.ReplaceAll(way, " ", "-"))
				b.failAfter(0)
				b.editFirst(tc.reads)
				b.createUnderV010(mirror, 1, "")
				beside := fakeUID(t, besideNetworkPath(b.id))
				if tc.between != nil {
					tc.between(b, mirror)
				}
				b.failAfter(neverFails)
				if way == "destroy without a refresh" {
					follow(b) // The first command over the old row.
					return
				}
				if !tc.saved {
					b.requireNeedsRefresh("apply", "-auto-approve", "-refresh=false")
					b.must("plan", "-refresh=false", "-out=unread")
					b.requireNeedsRefresh("apply", "unread")
				}
				if tc.saved {
					b.requireNotReplaced("apply", "-auto-approve", "-refresh=false") // State still has `creating`.
				}
				b.must("plan", "-out=saved")
				b.requireNotReplaced("apply", "saved")
				b.requireNotReplaced("apply", "-auto-approve")
				b.requireNotReplaced("apply", "-auto-approve", "-refresh=false")
				if got := fakeUID(t, besideNetworkPath(b.id)); got != beside {
					t.Fatalf("the network beside the cluster is %q, want %q", got, beside)
				}
				follow(b)
			})
		}
	}
}

// What the upgrade replaced before, it still replaces.
func TestAccCluster_UpgradeFromV010StillReplaces(t *testing.T) {
	t.Parallel()
	mirror := v010Mirror(t)
	if mirror == "" {
		return
	}
	gaveUp := func(reads func(_, _ map[string]any)) func(b *builtCluster) {
		return func(b *builtCluster) {
			b.failAfter(0)
			b.editFirst(reads)
			b.createUnderV010(mirror, 1, "")
		}
	}
	failed := gaveUp(func(_, _ map[string]any) {})
	for name, tc := range map[string]struct {
		id, says string
		begin    func(b *builtCluster)
	}{
		"a failed create":          {"failed", "1 added, 0 changed, 1 destroyed", failed},
		"a create that still runs": {"running", "1 added, 0 changed, 1 destroyed", gaveUp(stillCreating)},
		"a failed create whose cluster is gone": {"gone", "1 added, 0 changed, 0 destroyed", func(b *builtCluster) {
			failed(b)
			cancelAndRemoveFromFake(b.t, b.id)
			awaitFakeGone(b.t, b.path)
		}},
		"a cluster the user tainted": {"taint", "1 added, 0 changed, 1 destroyed", func(b *builtCluster) {
			b.createUnderV010(mirror, 0, "")
			b.underV010(mirror, func() { b.must("taint", clusterAddr) })
		}},
	} {
		for _, saved := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", saved plan"}[saved], func(t *testing.T) {
				t.Parallel()
				b := newBuiltCluster(t, "acc-old-"+tc.id+map[bool]string{true: "-saved"}[saved])
				tc.begin(b)
				beside, args := fakeUID(t, besideNetworkPath(b.id)), []string{"apply", "-auto-approve"}
				if saved {
					b.must("plan", "-out=saved")
					args = []string{"apply", "saved"}
				}
				mustSay(t, "the replacement", b.must(args...), tc.says)
				if fakeUID(t, b.path) == b.uid {
					t.Fatal("the apply kept the cluster")
				}
				if got := fakeUID(t, besideNetworkPath(b.id)); got != beside {
					t.Fatalf("the network beside the cluster is %q, want %q", got, beside)
				}
				b.must("destroy", "-auto-approve")
			})
		}
	}
}

// Only the UID in the row's private data tells the row's cluster from another
// one under its ID. Terraform gives it to a refresh and to a destroy.
func TestAccCluster_UpgradeFromV010LeavesAnotherClusterAlone(t *testing.T) {
	t.Parallel()
	mirror := v010Mirror(t)
	if mirror == "" {
		return
	}
	for name, extras := range map[string]string{"plain": "", "allow": "  allow_replace = true\n", "last": replacesLast} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBuiltCluster(t, "acc-old-other-"+name)
			b.failAfter(0)
			b.editFirst(func(_, _ map[string]any) {})
			b.createUnderV010(mirror, 1, "")
			b.failAfter(neverFails)
			cancelAndRemoveFromFake(t, b.id)
			awaitFakeGone(t, b.path)
			b.uid = seedCluster(t, filepath.Dir(b.path), b.id, "theirs", "", "active")
			b.configureOld(extras)
			for _, args := range [][]string{
				{"apply", "-auto-approve", "-refresh=false"},
				{"destroy", "-auto-approve", "-refresh=false", "-target=" + clusterAddr},
				{"apply", "-auto-approve"},
				{"destroy", "-auto-approve"},
			} {
				out, code := b.runCode(args...)
				t.Logf("%v exited %d", args, code)
				b.requireKept(out)
				if args[0] == "apply" && code != 1 {
					t.Fatalf("%v exited %d, want 1:\n%s", args, code, out)
				}
			}
		})
	}
}

// A refresh that fails ends the apply before anything is deleted.
func TestAccCluster_UpgradeFromV010WithoutAnAnswerDeletesNothing(t *testing.T) {
	t.Parallel()
	mirror := v010Mirror(t)
	if mirror == "" {
		return
	}
	b := newBuiltCluster(t, "acc-old-unread")
	b.failAfter(0)
	b.editFirst(func(_, _ map[string]any) {})
	b.createUnderV010(mirror, 1, "")
	b.unreadable = true
	out, code := b.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("the apply exited %d, want 1:\n%s", code, out)
	}
	b.requireKept(out)
	b.failAfter(neverFails)
	b.requireNotReplaced("apply", "-auto-approve")
	mustSay(t, "the destroy", b.must("destroy", "-auto-approve"), "2 destroyed")
}
