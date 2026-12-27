package createrun

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsCreateRunStore(t *testing.T) {
	for _, mode := range []string{"default", "relative", "absolute"} {
		t.Run(mode, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)
			var dataDir, wantData string
			switch mode {
			case "absolute":
				wantData = filepath.Join(t.TempDir(), "data")
				dataDir = wantData
			case "default":
				wantData = filepath.Join(cwd, ".terraform")
				if err := os.Mkdir(wantData, 0o700); err != nil {
					t.Fatal(err)
				}
			case "relative":
				dataDir = `nested\data`
				wantData = filepath.Join(cwd, dataDir)
			}
			t.Setenv("TF_DATA_DIR", dataDir)
			first, second := openWindowsTestRun(t), openWindowsTestRun(t)
			host, err := createRunHost()
			if err != nil {
				t.Fatal(err)
			}
			wantParent := filepath.Join(wantData, createRunChild, host)
			if !strings.EqualFold(filepath.Dir(first.dir), wantParent) || first.dir != second.dir {
				t.Fatalf("reservation directories = %q and %q, want one run in %q", first.dir, second.dir, wantParent)
			}
			const endpoint, id = "https://api.example.test", "tf-123"
			if duplicate, err := first.ReservePlan(endpoint, id); err != nil || duplicate {
				t.Fatalf("first reservation = (%t, %v), want (false, nil)", duplicate, err)
			}
			if duplicate, err := second.ReservePlan(endpoint, id); err != nil || !duplicate {
				t.Fatalf("second reservation = (%t, %v), want (true, nil)", duplicate, err)
			}
			if dataDir != "" {
				assertWindowsCreateMissing(t, filepath.Join(cwd, ".terraform"))
			}
		})
	}
}

func TestWindowsCreateRunRejectsJunctions(t *testing.T) {
	cwd := t.TempDir()
	for _, dir := range []string{"target", "data"} {
		if err := os.Mkdir(filepath.Join(cwd, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{"linked", `data\` + createRunChild} {
		cmd := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", "mklink", "/J", link, "target")
		cmd.Dir = cwd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("creating junction %q: %v\n%s", link, err, out)
		}
	}
	for _, data := range []string{`linked\missing`, "data"} {
		t.Setenv("TF_DATA_DIR", filepath.Join(cwd, data))
		if _, err := openCreateRunParent(); err == nil || !strings.Contains(err.Error(), "reparse points") {
			t.Fatalf("createRunParent with %q = %v, want reparse-point error", data, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(cwd, "target"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("junction target entries = %v, %v, want empty directory", entries, err)
	}
}

func TestWindowsCreateRunRejectsAnExistingPublicStore(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	t.Setenv("TF_DATA_DIR", data)
	if _, err := openCreateRunParent(); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(data, createRunChild)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + user.User.Sid.String() + ")(A;;FR;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(store, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := openCreateRunParent(); err == nil || !strings.Contains(err.Error(), "unsafe permissions") {
		t.Fatalf("createRunParent = %v, want an unsafe ACL error", err)
	}
}

func TestWindowsCreateRunCleansOnlyItsOwnHost(t *testing.T) {
	t.Setenv("TF_DATA_DIR", filepath.Join(t.TempDir(), "data"))
	parent, err := openCreateRunParent()
	if err != nil {
		t.Fatal(err)
	}
	host, err := createRunHost()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-2 * sharedCreateRunAge)
	seed := func(host, start string) string {
		t.Helper()
		pid := os.Getpid()
		dir, err := createRunDir(parent, createRunName(os.Getuid(), pid, start), createRunOwner{Host: host, PID: pid, Start: start})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	local := seed(host, "stale-process-start")
	foreign := seed("another-host", "foreign-start")
	removeExitedCreateRuns(parent, "", createRunOwner{Host: host}, now)
	assertWindowsCreateMissing(t, local)
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign reservation directory was changed: %v", err)
	}
}

func openWindowsTestRun(t *testing.T) *Run {
	t.Helper()
	run, err := openCreateRun(t.Context(), createRunHost)
	if err != nil || run == nil {
		t.Fatalf("openCreateRun = (%v, %v), want a live run", run, err)
	}
	t.Cleanup(func() { _ = run.lease.Close() })
	return run
}

func assertWindowsCreateMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Lstat(%q) = %v, want a missing path", path, err)
	}
}
