package execpath

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestPinPreservesExecutableAcrossChildDirectoryChange(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(executable))
	relative := "." + string(os.PathSeparator) + filepath.Base(executable)
	resolved, err := Resolve(relative)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), relative, "-test.run=^$")
	if err := Pin(cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Path != resolved || !filepath.IsAbs(cmd.Path) || cmd.Args[0] != relative {
		t.Fatalf("pinned path = %q, argv[0] = %q, want %q and %q", cmd.Path, cmd.Args[0], resolved, relative)
	}
	cmd.Dir = t.TempDir()
	if body, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run pinned executable in another directory: %v\n%s", err, body)
	}
}

func TestTerraformCLIRejectsReplacement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "terraform")
	if err := os.WriteFile(bin, []byte("selected"), 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(bin, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	cli, pinErr := PinTerraformCLI(bin)
	if pinErr != nil {
		t.Fatal(pinErr)
	}
	checkRestored := func() {
		t.Helper()
		if err := cli.Check(); err != nil {
			t.Fatalf("rejected the selected executable with its original metadata: %v", err)
		}
	}
	checkRestored()
	if runtime.GOOS != "windows" {
		for _, change := range []struct {
			mode os.FileMode
			name string
		}{{0o720, "group-writable"}, {0o600, "non-executable"}} {
			if err := os.Chmod(bin, change.mode); err != nil {
				t.Fatal(err)
			}
			if err := cli.Check(); err == nil {
				t.Errorf("accepted the selected executable after it became %s", change.name)
			}
			if err := os.Chmod(bin, cli.file.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
			checkRestored()
		}
	}

	f, openErr := os.OpenFile(bin, os.O_WRONLY|os.O_APPEND, 0)
	if openErr != nil {
		t.Fatal(openErr)
	}
	_, writeErr := f.WriteString("!")
	if err := errors.Join(writeErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	// Keep the pinned modification time so only the size check can reject this.
	if err := os.Chtimes(bin, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := cli.Check(); err == nil {
		t.Error("accepted the selected executable after a byte was appended with its modification time preserved")
	}
	if err := os.Truncate(bin, cli.file.Size()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(bin, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	checkRestored()

	later := stamp.Add(time.Hour)
	if err := os.Chtimes(bin, stamp, later); err != nil {
		t.Fatal(err)
	}
	if err := cli.Check(); err == nil {
		t.Error("accepted the selected executable after only its modification time changed")
	}
	if err := os.Chtimes(bin, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	checkRestored()

	replacement := filepath.Join(dir, "replacement")
	if err := os.WriteFile(replacement, []byte("replaced"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, bin); err != nil {
		t.Fatal(err)
	}
	info, statErr := os.Stat(bin)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if info.Size() != cli.file.Size() || info.Mode() != cli.file.Mode() || !info.ModTime().Equal(cli.file.ModTime()) {
		t.Fatal("replacement must preserve the original size, mode, and modification time")
	}
	if err := cli.Check(); err == nil {
		t.Fatal("accepted a different executable at the selected path")
	}
}
