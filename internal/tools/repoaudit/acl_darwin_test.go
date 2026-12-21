package main

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestACLReadRetryResults(t *testing.T) {
	path := t.TempDir()
	pause := aclRetryPause
	t.Cleanup(func() { aclRetryPause = pause })
	for _, tc := range []struct {
		name                 string
		from, terminal, want syscall.Errno
		failures, calls      int
		sleep                time.Duration
	}{
		{"legacy retry", 260, syscall.ENOENT, 0, 1, 2, 0},
		{"legacy unreadable", 260, syscall.EACCES, syscall.EACCES, 1, 2, 0},
		{"interrupted", syscall.EINTR, syscall.ENOENT, 0, 5, 6, 15 * time.Millisecond},
		{"timed out", syscall.ETIMEDOUT, syscall.ENOENT, 0, 5, 6, 15 * time.Millisecond},
		{"try again", syscall.EAGAIN, syscall.ENOENT, 0, 5, 6, 15 * time.Millisecond},
		{"persistent interruption", syscall.EINTR, syscall.EINTR, syscall.EINTR, 34, 34, 528 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var slept time.Duration
			aclRetryPause = func(wait time.Duration) { slept += wait }
			var errno uint32
			calls := 0
			api := darwinACLReader{
				errno: func() *uint32 { return &errno },
				get: func(string, int32) uintptr {
					calls++
					errno = uint32(tc.terminal)
					if calls <= tc.failures {
						errno = uint32(tc.from)
					}
					return 0
				},
			}
			_, err := api.read(path)
			var wantErr error
			if tc.want != 0 {
				wantErr = tc.want
			}
			if !errors.Is(err, wantErr) || calls != tc.calls || slept != tc.sleep {
				t.Fatalf("read returned %v after %d calls and %s of pauses, want %v, %d calls and %s", err, calls, slept, wantErr, tc.calls, tc.sleep)
			}
		})
	}
}

func grantWriteByACL(t *testing.T, dir string) {
	t.Helper()
	addACLEntry(t, dir, "user:nobody allow add_file,add_subdirectory,delete_child")
}

func addACLEntry(t *testing.T, path, entry string) {
	t.Helper()
	if out, err := exec.Command("/bin/chmod", "+a", entry, path).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %q %s: %v: %s", entry, path, err, out)
	}
	// A deny delete entry would stop the temporary directory's removal.
	t.Cleanup(func() {
		if out, err := exec.Command("/bin/chmod", "-N", path).CombinedOutput(); err != nil {
			t.Errorf("chmod -N %s: %v: %s", path, err, out)
		}
	})
}

// grantReuseWriteByACL lets user nobody write a saved reuse entry or a file in
// it. The run may remove the entry, so the cleanup skips a path that's gone.
func grantReuseWriteByACL(t *testing.T, path string) {
	t.Helper()
	rights := "write,append"
	if info, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if info.IsDir() {
		rights = "add_file,add_subdirectory,delete_child"
	}
	if out, err := exec.Command("/bin/chmod", "+a", "user:nobody allow "+rights, path).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %s: %v: %s", path, err, out)
	}
	t.Cleanup(func() {
		if _, err := os.Lstat(path); err != nil {
			return
		}
		if out, err := exec.Command("/bin/chmod", "-N", path).CombinedOutput(); err != nil {
			t.Errorf("chmod -N %s: %v: %s", path, err, out)
		}
	})
}

// An entry a file inherited from the Cargo home stays on the file after the
// home's own is removed, so the home passing says nothing about the files
// below it. The walk reads each one's list.
func TestZizmorBuildRefusesAnInheritedEntryLeftBelowTheCargoHome(t *testing.T) {
	f := newZizmorFixture(t)
	home := f.cargoHome()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	addACLEntry(t, home, "group:staff allow add_file,add_subdirectory,write,append,file_inherit,directory_inherit")
	source := filepath.Join(home, "registry", "src", "index.crates.io-0", "dep-1.0.0", "src", "lib.rs")
	f.writeFile(source, "pub fn dep() {}\n", 0o644)
	// The directories made under the home inherited the entry too. Removing
	// every directory's leaves it on the file alone.
	for dir := filepath.Dir(source); ; dir = filepath.Dir(dir) {
		if out, err := exec.Command("/bin/chmod", "-N", dir).CombinedOutput(); err != nil {
			t.Fatalf("chmod -N %s: %v: %s", dir, err, out)
		}
		if problem, err := aclProblem(dir); err != nil || problem != "" {
			t.Fatalf("the list of %s = %q, %v, want none", dir, problem, err)
		}
		if dir == home {
			break
		}
	}
	if problem, err := aclProblem(source); err != nil || !strings.Contains(problem, "group:staff") {
		t.Fatalf("the list of %s = %q, %v, want the inherited entry", source, problem, err)
	}
	out, err := f.run()
	want := source + " has an access control list that lets group:staff"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the run = %q, %v, want a refusal saying %q", out, err, want)
	}
	f.wantBuilds(0)
}

// macOS gives home directories a deny entry, and an entry for you or one
// that only lets others read changes nothing.
func TestZizmorBuildAcceptsAccessControlListsThatOnlyYouCanWriteThrough(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	root := privateCargoCache(t)
	cacheDir := mkdirs(t, root, "cache")
	for _, entry := range []string{
		"everyone deny delete",
		"user:" + me.Username + " allow add_file,add_subdirectory,delete_child",
		"user:nobody allow list,search,readattr,readextattr,readsecurity",
	} {
		addACLEntry(t, cacheDir, entry)
	}
	build, err := newZizmorBuildDir(cacheDir)
	var refusal unsafeCacheError
	if errors.As(err, &refusal) && strings.HasPrefix(refusal.path, root) {
		t.Fatalf("an access control list that gives no one else write was refused: %v", err)
	}
	if err == nil {
		removeOnCleanup(t, build)
	}
}

func TestFirstACLProblemKeepsWalkOrderAcrossBatches(t *testing.T) {
	dir := t.TempDir()
	first, last := mkdirs(t, dir, "first"), mkdirs(t, dir, "last")
	grantWriteByACL(t, first)
	grantWriteByACL(t, last)
	paths := make([]string, 2049)
	for i := range paths {
		paths[i] = dir
	}
	paths[1500], paths[2048] = first, last
	path, problem, err := firstACLProblem(paths)
	if err != nil || path != first || problem == "" {
		t.Fatalf("first ACL problem = %q, %q, %v, want a refusal for %s", path, problem, err, first)
	}
}
