//go:build unix

package acceptance

import (
	"runtime"
	"testing"
)

func TestAccAliasStoppedMove_PlainDestroyAfterMove(t *testing.T) {
	fakeOnly(t, "it fails a takeover against the fake")
	t.Parallel()
	r := stoppedAliasRename(t, "acc-stopped-plain-destroy")
	writeAliased(r.c, r.k.block("b", r.id, inAlias), aliasRenameMovedBlock(r.k.resource))
	r.c.must("apply", "-auto-approve")
	r.order.sentNothing("resolving the stopped move")
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
	awaitFakeGone(t, r.object())
}

func TestAccAliasStoppedMove_PlainDestroyAfterFailedTakeover(t *testing.T) {
	fakeOnly(t, "it fails a takeover against the fake")
	t.Parallel()
	if runtime.GOOS != "linux" {
		skipTest(t, "the provider verifies the parent CLI arguments through procfs")
	}
	r := stoppedAliasRename(t, "acc-failed-alias-destroy")
	r.c.leaves(r.object(), 1, "A move across provider aliases stopped",
		"destroy", "-auto-approve", "-target="+r.k.resource+".a")
	r.c.deletesOnce(r.object())
	requireNoManagedState(t, r.c)
}
