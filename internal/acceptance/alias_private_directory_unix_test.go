//go:build unix

package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/hashicorp/go-plugin"
)

func TestAccAliasTakeover_UsesAnotherPrivateDirectory(t *testing.T) {
	fakeOnly(t, "it orders a takeover and a delete against the fake")
	t.Parallel()
	tmp := filepath.Join(t.TempDir(), "temporary-files-for-provider-alias-coordination")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, fmt.Sprintf("k0rdent-plans-%d", os.Getuid()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	c := newCLIRun(t)
	c.addEnv("TMPDIR", tmp)
	// The CLI and providers share this workspace. A relative socket path
	// fits even when the fixture's temporary path is too long for AF_UNIX.
	c.addEnv(plugin.EnvUnixSocketDir, ".")
	k := adoptingKinds()[0]
	const id = "acc-alias-claim-private-fallback"
	r := startRename(t, c, k, id, "", oldAddressWaits(k, 1))
	writeAliased(c, k.block("b", id, inAlias+renamedField), oldAddressWaits(k, 0), saysClaimed(k))
	c.must("plan", "-out=rename.tfplan")
	end := r.apply(t, orderGates{}, "rename.tfplan")
	end.ended(t, r.claimWasFinished(r.claims(renamedField)))
	end.settled(t)
	if mode := directoryMode(t, dir); mode != 0o755 {
		t.Errorf("the original directory has mode %04o, want 0755", mode)
	}
	if mode := directoryMode(t, dir+"-private"); mode != 0o700 {
		t.Errorf("the fallback directory has mode %04o, want 0700", mode)
	}
}

func directoryMode(t *testing.T, dir string) os.FileMode {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}
