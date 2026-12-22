//go:build darwin || linux

package createrun

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestOpenUsesCLIDataDirectory(t *testing.T) {
	for _, mode := range []string{"default", "relative", "sibling", "absolute"} {
		t.Run(mode, func(t *testing.T) {
			launch := physicalTempDir(t)
			work := filepath.Join(launch, "checkout")
			mustDo(t, os.Mkdir(work, 0o700))
			t.Chdir(work)
			legacy := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", legacy)
			t.Setenv("XDG_CACHE_HOME", legacy)
			t.Setenv("HOME", legacy)
			var override, dataDir string
			switch mode {
			case "default":
				dataDir = filepath.Join(work, ".terraform")
			case "relative":
				override = "nested/data"
				dataDir = filepath.Join(work, override)
			case "sibling", "absolute":
				dataDir = filepath.Join(launch, "data")
				override = dataDir
				if mode == "sibling" {
					override = "../data"
				}
				mustDo(t, os.Chmod(work, 0o500))
				t.Cleanup(func() { mustDo(t, os.Chmod(work, 0o700)) })
			}
			t.Setenv("TF_DATA_DIR", override)

			first, err := openCreateRun(t.Context(), createRunHost)
			mustDo(t, err)
			t.Cleanup(func() { _ = first.lease.Close() })
			second, err := openCreateRun(t.Context(), createRunHost)
			mustDo(t, err)
			t.Cleanup(func() { _ = second.lease.Close() })
			parent := filepath.Join(dataDir, createRunChild)
			want := filepath.Join(parent, predictedRunName(t))
			if first.dir != want || second.dir != want {
				t.Fatalf("run directories = %q and %q, want both at %q", first.dir, second.dir, want)
			}
			info, err := os.Lstat(parent)
			mustDo(t, err)
			if !privateRunEntry(parent, info) {
				t.Fatalf("provider reservation directory %s is not private", parent)
			}
			const endpoint, id = "https://api.example.test", "tf-123"
			if duplicate, reserveErr := first.ReservePlan(endpoint, id); reserveErr != nil || duplicate {
				t.Fatalf("first reservation = (%t, %v), want (false, nil)", duplicate, reserveErr)
			}
			if duplicate, reserveErr := second.ReservePlan(endpoint, id); reserveErr != nil || !duplicate {
				t.Fatalf("second reservation = (%t, %v), want (true, nil)", duplicate, reserveErr)
			}
			if _, statErr := os.Lstat(filepath.Join(launch, ".terraform")); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("reservation wrote in the launch directory: %v", statErr)
			}
			if override != "" {
				if _, statErr := os.Lstat(".terraform"); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("reservation used the default directory with TF_DATA_DIR set: %v", statErr)
				}
			}
			entries, err := os.ReadDir(legacy)
			mustDo(t, err)
			if len(entries) != 0 {
				t.Fatalf("Open wrote to the old reservation locations: %v", entries)
			}
		})
	}
}

func TestOpenFromGroupWritableWorkingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, override string
		workMode       fs.FileMode
		dataMode       fs.FileMode
	}{
		{name: "default", workMode: 0o775},
		{name: "relative", override: "nested/data", workMode: 0o775},
		{name: "world-writable", workMode: 0o777, dataMode: 0o777},
		{name: "shared data directory", override: "data", workMode: 0o700, dataMode: 0o770},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := physicalTempDir(t)
			t.Setenv("TMPDIR", tmp)
			work := physicalTempDir(t)
			mustDo(t, os.Chmod(work, tc.workMode))
			t.Chdir(work)
			t.Setenv("TF_DATA_DIR", tc.override)
			if tc.dataMode != 0 {
				data := tc.override
				if data == "" {
					data = ".terraform"
				}
				mustDo(t, os.Mkdir(data, 0o700))
				mustDo(t, os.Chmod(data, tc.dataMode))
			}
			run, err := Open()
			if run != nil {
				t.Cleanup(func() { mustDo(t, run.Close()) })
				t.Errorf("Open used a fallback reservation directory: %s", run.dir)
			}
			if err == nil || !strings.Contains(err.Error(), "Set TF_DATA_DIR to a writable directory owned by this user with existing, protected parent directories") {
				t.Errorf("Open should explain how to set a protected TF_DATA_DIR, got %v", err)
			}
			entries, err := os.ReadDir(tmp)
			mustDo(t, err)
			if len(entries) != 0 {
				t.Errorf("Open created entries under TMPDIR: %v", entries)
			}

			data := physicalTempDir(t)
			t.Setenv("TF_DATA_DIR", data)
			verifyPrivateSharedRun(t, filepath.Join(data, createRunChild))
		})
	}
}

func verifyPrivateSharedRun(t *testing.T, parent string) {
	t.Helper()
	first, err := openCreateRun(t.Context(), createRunHost)
	mustDo(t, err)
	t.Cleanup(func() { _ = first.lease.Close() })
	second, err := openCreateRun(t.Context(), createRunHost)
	mustDo(t, err)
	t.Cleanup(func() { _ = second.lease.Close() })
	if !filepath.IsAbs(first.dir) || first.dir != second.dir {
		t.Fatalf("provider paths differ or are relative: %q, %q", first.dir, second.dir)
	}
	relative, err := filepath.Rel(parent, first.dir)
	if err != nil || !filepath.IsLocal(relative) {
		t.Fatalf("reservation directory %q is outside the protected CLI data directory", first.dir)
	}
	for _, dir := range []string{first.dir, filepath.Dir(first.dir)} {
		info, err := os.Lstat(dir)
		mustDo(t, err)
		if !privateRunEntry(dir, info) {
			t.Fatalf("reservation directory %q is accessible to other users", dir)
		}
	}
	const endpoint, id = "https://api.example.test", "tf-group-workspace"
	if duplicate, err := first.ReservePlan(endpoint, id); err != nil || duplicate {
		t.Fatalf("first plan reservation: duplicate=%v, err=%v", duplicate, err)
	}
	if duplicate, err := second.ReservePlan(endpoint, id); err != nil || !duplicate {
		t.Fatalf("second plan reservation: duplicate=%v, err=%v", duplicate, err)
	}
}

func TestOpenRefusesUnsafeCLIDataDirectories(t *testing.T) {
	cases := map[string]func(t *testing.T, data, target string){
		"data symlink": func(t *testing.T, data, target string) {
			mustDo(t, os.Symlink(target, data))
		},
		"ancestor symlink": func(t *testing.T, data, target string) {
			mustDo(t, os.Symlink(target, data))
			t.Setenv("TF_DATA_DIR", filepath.Join(data, "nested"))
		},
		"data file": func(t *testing.T, data, _ string) {
			mustDo(t, os.WriteFile(data, nil, 0o600))
		},
		"foreign owner": func(t *testing.T, data, _ string) {
			mustDo(t, os.Mkdir(data, 0o700))
			createRunUID = func() int { return os.Getuid() + 1 }
			t.Cleanup(func() { createRunUID = os.Getuid })
		},
		"provider child symlink": func(t *testing.T, data, target string) {
			mustDo(t, os.Mkdir(data, 0o700))
			mustDo(t, os.Symlink(target, filepath.Join(data, createRunChild)))
		},
		"shared provider child": func(t *testing.T, data, _ string) {
			child := filepath.Join(data, createRunChild)
			mustDo(t, os.MkdirAll(child, 0o700))
			mustDo(t, os.Chmod(child, 0o750))
		},
		"missing external ancestor": func(t *testing.T, _, target string) {
			t.Setenv("TF_DATA_DIR", filepath.Join(target, "missing", "data"))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Chdir(physicalTempDir(t))
			target, legacy := t.TempDir(), t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", legacy)
			t.Setenv("XDG_CACHE_HOME", legacy)
			t.Setenv("HOME", legacy)
			t.Setenv("TF_DATA_DIR", "data")
			t.Setenv("TMPDIR", legacy)
			setup(t, "data", target)

			run, err := openCreateRun(t.Context(), createRunHost)
			if run != nil {
				_ = run.lease.Close()
			}
			if err == nil {
				t.Fatal("Open accepted an unsafe reservation directory")
			}
			for _, dir := range []string{target, legacy} {
				entries, readErr := os.ReadDir(dir)
				mustDo(t, readErr)
				if len(entries) != 0 {
					t.Fatalf("Open wrote outside the CLI data directory: %v in %s", entries, dir)
				}
			}
			if _, statErr := os.Lstat(".terraform"); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("Open fell back to the default data directory: %v", statErr)
			}
		})
	}
}

func physicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustDo(t, err)
	return dir
}

func testCreateRunParent(t *testing.T) string {
	t.Helper()
	data := physicalTempDir(t)
	t.Setenv("TF_DATA_DIR", data)
	parent := filepath.Join(data, createRunChild)
	mustDo(t, os.Mkdir(parent, 0o700))
	return parent
}

func predictedRunName(t *testing.T) string {
	t.Helper()
	pid := os.Getppid()
	start, err := createRunProcessStart(pid)
	mustDo(t, err)
	return createRunName(os.Getuid(), pid, start)
}

func TestOpenRemovesOnlyRunsWhoseCLIExited(t *testing.T) {
	parent := testCreateRunParent(t)
	self := os.Getpid()
	selfStart, err := createRunProcessStart(self)
	mustDo(t, err)
	exited, exitedStart := exitedProcess(t)
	host := reservationTestHost

	// Each run carries an unlocked lease, as a live run does between plan and apply.
	makeRun := func(parent string, pid int, start string, mode os.FileMode, marked bool) string {
		t.Helper()
		dir := filepath.Join(parent, createRunName(os.Getuid(), pid, start))
		mustDo(t, os.Mkdir(dir, 0o700))
		mustDo(t, os.WriteFile(filepath.Join(dir, "provider-1"), nil, 0o600))
		if marked {
			mustDo(t, recordCreateRunOwner(dir, createRunOwner{PID: pid, Start: start, Host: host}))
		}
		mustDo(t, os.Chmod(dir, mode))
		return dir
	}
	removed := []string{
		makeRun(parent, exited, exitedStart, 0o700, true),
		makeRun(parent, self, "reused PID", 0o700, true),
	}
	orphanDir := makeRun(parent, exited, "live provider", 0o700, true)
	orphan := newTestRun(t, orphanDir)
	linkTarget := makeRun(t.TempDir(), self, "linked", 0o700, true)
	link := filepath.Join(parent, filepath.Base(linkTarget))
	mustDo(t, os.Symlink(linkTarget, link))
	kept := []string{
		makeRun(parent, self, selfStart, 0o700, true),
		orphanDir,
		makeRun(parent, self, "unmarked", 0o700, false),
		makeRun(parent, self, "readable", 0o750, true),
		link,
		filepath.Join(linkTarget, createRunOwnerFile),
	}

	run, err := openCreateRun(t.Context(), reservationTestHostIdentity)
	mustDo(t, err)
	t.Cleanup(func() { _ = run.lease.Close() })
	for _, dir := range removed {
		if _, statErr := os.Lstat(dir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("the exited run %s was kept: %v", dir, statErr)
		}
	}
	for _, path := range kept {
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Errorf("%s was removed: %v", path, statErr)
		}
	}
	mustDo(t, orphan.lease.Close())
	removeExitedCreateRuns(parent, filepath.Base(run.dir), createRunOwner{Host: host}, time.Now())
	if _, statErr := os.Stat(orphanDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("the exited run stayed after its provider released the lease: %v", statErr)
	}
	raw, err := os.ReadFile(filepath.Join(run.dir, createRunOwnerFile))
	mustDo(t, err)
	var owner createRunOwner
	mustDo(t, json.Unmarshal(raw, &owner))
	if want := os.Getppid(); owner.PID != want || createRunName(os.Getuid(), owner.PID, owner.Start) != filepath.Base(run.dir) {
		t.Fatalf("owner record %+v doesn't name the CLI process %d", owner, want)
	}
	if owner.Host != host {
		t.Fatalf("owner record host = %q, want %q", owner.Host, host)
	}
}

func TestRunCleanupKeepsAnotherUsersRun(t *testing.T) {
	parent := t.TempDir()
	host := reservationTestHost
	dir := exitedRun(t, parent, host)
	uid := os.Getuid() + 1
	createRunUID = func() int { return uid }
	t.Cleanup(func() { createRunUID = os.Getuid })

	removeExitedCreateRuns(parent, "", createRunOwner{Host: host}, time.Now())
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("another user's run was removed: %v", err)
	}
	createRunUID = os.Getuid
	removeExitedCreateRuns(parent, "", createRunOwner{Host: host}, time.Now())
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("this user's exited run was kept: %v", err)
	}
}

// A shared CLI data directory, or containers sharing a volume, can hold a live
// run whose PID reads as gone here.
func TestRunCleanupKeepsRunsFromAnotherHostOrNamespace(t *testing.T) {
	parent := t.TempDir()
	host := reservationTestHost
	for _, other := range []string{"other-host/1700000000.0", host + "-other-namespace", ""} {
		dir := exitedRun(t, parent, other)
		removeExitedCreateRuns(parent, "", createRunOwner{Host: host}, time.Now())
		if _, err := os.Lstat(dir); err != nil {
			t.Fatalf("the run recorded on host %q was removed on %q: %v", other, host, err)
		}
		mustDo(t, os.RemoveAll(dir))
	}
	dir := exitedRun(t, parent, host)
	removeExitedCreateRuns(parent, "", createRunOwner{Host: host}, time.Now())
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("this host's exited run was kept: %v", err)
	}
}

func TestRunCleanupWaitsSevenDaysForAnotherBoot(t *testing.T) {
	parent := t.TempDir()
	currentBoot, otherBoot := "cloned-host/2000.0", "cloned-host/1000.0"
	if goruntime.GOOS == "linux" {
		currentBoot, otherBoot = "current-boot/pid:1", "other-boot/pid:1"
	}
	// Older records can contain the same machine key on cloned machines.
	record := func(t *testing.T, host, start string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"pid": os.Getpid(), "start": start, "host": host, "machine": "same-machine-key",
		})
		mustDo(t, err)
		return raw
	}
	var local createRunOwner
	mustDo(t, json.Unmarshal(record(t, currentBoot, "local CLI"), &local))
	now := time.Now()
	tests := []struct {
		name               string
		dirDays, leaseDays int
		remove             bool
	}{
		{name: "recent directory", dirDays: 1, leaseDays: 8},
		{name: "recent lease", dirDays: 8, leaseDays: 1},
		{name: "stale directory and lease", dirDays: 8, leaseDays: 8, remove: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := record(t, otherBoot, tc.name)
			var owner createRunOwner
			mustDo(t, json.Unmarshal(raw, &owner))
			dir, err := createRunDir(parent, createRunName(os.Getuid(), owner.PID, owner.Start), owner)
			mustDo(t, err)
			mustDo(t, os.WriteFile(filepath.Join(dir, createRunOwnerFile), raw, 0o600))
			lease := filepath.Join(dir, "provider-1")
			mustDo(t, os.WriteFile(lease, nil, 0o600))
			dirTime := now.Add(-time.Duration(tc.dirDays) * 24 * time.Hour)
			leaseTime := now.Add(-time.Duration(tc.leaseDays) * 24 * time.Hour)
			mustDo(t, os.Chtimes(dir, dirTime, dirTime))
			mustDo(t, os.Chtimes(lease, leaseTime, leaseTime))

			removeExitedCreateRuns(parent, "", local, now)
			_, err = os.Lstat(dir)
			if tc.remove {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("cleanup kept an eight-day-old run: %v", err)
				}
			} else if err != nil {
				t.Fatalf("cleanup removed a recently used run from another boot: %v", err)
			}
		})
	}
}

func TestRunCleanupKeepsALockedRunFromAClonedMachine(t *testing.T) {
	parent := t.TempDir()
	currentBoot, otherBoot := "cloned-host/2000.0", "cloned-host/1000.0"
	if goruntime.GOOS == "linux" {
		currentBoot, otherBoot = "current-boot/pid:1", "other-boot/pid:1"
	}
	owner := createRunOwner{PID: os.Getpid(), Start: "remote CLI", Host: otherBoot}
	dir, err := createRunDir(parent, createRunName(os.Getuid(), owner.PID, owner.Start), owner)
	mustDo(t, err)
	lease, err := os.CreateTemp(dir, "provider-")
	mustDo(t, err)
	defer lease.Close()
	mustDo(t, lockCreateFile(lease))

	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	mustDo(t, os.Chtimes(lease.Name(), old, old))
	mustDo(t, os.Chtimes(dir, old, old))
	removeExitedCreateRuns(parent, "", createRunOwner{Host: currentBoot}, now)
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("cleanup removed the cloned machine's live run: %v", err)
	}
}

func TestRunCleanupIgnoresAnotherCleanupsCheck(t *testing.T) {
	parent := t.TempDir()
	owner := createRunOwner{Host: reservationTestHost}
	dir := exitedRun(t, parent, owner.Host)
	exited, live := newTestRun(t, dir), newTestRun(t, dir)
	closeLease(t, exited)

	exitedCheck := holdLeaseCheck(t, exited, false)
	liveCheck := holdLeaseCheck(t, live, true)
	removeExitedCreateRuns(parent, "", owner, time.Now())
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("cleanup removed a run with a live provider: %v", err)
	}
	closeCheck(t, liveCheck)
	closeLease(t, live)
	removeExitedCreateRuns(parent, "", owner, time.Now())
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cleanup kept an exited run while another cleanup checked it: %v", err)
	}
	closeCheck(t, exitedCheck)
}

func TestAnOpenRunRefreshesItsLease(t *testing.T) {
	testCreateRunParent(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		run, err := openCreateRun(ctx, createRunHost)
		mustDo(t, err)
		t.Cleanup(func() { _ = run.lease.Close() })
		old := time.Now().Add(-8 * 24 * time.Hour)
		mustDo(t, os.Chtimes(run.lease.Name(), old, old))

		synctest.Wait()
		<-time.After(createRunLeaseRefresh)
		synctest.Wait()
		info, err := run.lease.Stat()
		mustDo(t, err)
		if !info.ModTime().After(old) {
			t.Fatalf("an open run's lease still has its stale mtime %s", info.ModTime())
		}
	})
}

func TestOpenBuildsTheRunAsideAndRemovesOnlyOldHalfBuiltOnes(t *testing.T) {
	parent := testCreateRunParent(t)
	old := time.Now().Add(-createRunTempAge - time.Hour)
	halfBuilt := func(name string, mode os.FileMode, modified time.Time) string {
		t.Helper()
		dir := filepath.Join(parent, createRunTempPrefix+name)
		mustDo(t, os.Mkdir(dir, 0o700))
		mustDo(t, os.Chmod(dir, mode))
		mustDo(t, os.Chtimes(dir, modified, modified))
		return dir
	}
	crashed := halfBuilt("1", 0o700, old)
	kept := []string{
		halfBuilt("2", 0o700, time.Now()),
		halfBuilt("3", 0o750, old),
	}
	// An earlier version could leave the run's own directory without a record.
	unmarked := filepath.Join(parent, predictedRunName(t))
	mustDo(t, os.Mkdir(unmarked, 0o700))

	run, err := openCreateRun(t.Context(), reservationTestHostIdentity)
	mustDo(t, err)
	t.Cleanup(func() { _ = run.lease.Close() })
	if run.dir != unmarked {
		t.Fatalf("run directory = %s, want %s", run.dir, unmarked)
	}
	if _, statErr := os.Lstat(filepath.Join(run.dir, createRunOwnerFile)); statErr != nil {
		t.Fatalf("the run has no owner record: %v", statErr)
	}
	if _, statErr := os.Lstat(crashed); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("the old half-built run %s was kept: %v", crashed, statErr)
	}
	for _, dir := range kept {
		if _, statErr := os.Lstat(dir); statErr != nil {
			t.Errorf("%s was removed: %v", dir, statErr)
		}
	}
	entries, err := os.ReadDir(parent)
	mustDo(t, err)
	if len(entries) != 1+len(kept) {
		t.Fatalf("Open left %d entries in %s, want the run and %d kept", len(entries), parent, len(kept))
	}

	// A second provider of the same CLI joins the run it finds in place.
	second, err := openCreateRun(t.Context(), reservationTestHostIdentity)
	mustDo(t, err)
	t.Cleanup(func() { _ = second.lease.Close() })
	if second.dir != run.dir {
		t.Fatalf("second run directory = %s, want %s", second.dir, run.dir)
	}
	if entries, err = os.ReadDir(parent); err != nil || len(entries) != 1+len(kept) {
		t.Fatalf("the second Open left %d entries: %v", len(entries), err)
	}
}

const reservationTestHost = "local-fixture/1"

func reservationTestHostIdentity() (string, error) {
	return reservationTestHost, nil
}

// exitedRun makes a marked run for an exited CLI process recorded on host.
func exitedRun(t *testing.T, parent, host string) string {
	t.Helper()
	exited, exitedStart := exitedProcess(t)
	dir := filepath.Join(parent, createRunName(os.Getuid(), exited, exitedStart))
	mustDo(t, os.Mkdir(dir, 0o700))
	mustDo(t, recordCreateRunOwner(dir, createRunOwner{PID: exited, Start: exitedStart, Host: host}))
	return dir
}

// exitedProcess returns the PID and start time of a reaped child process.
func exitedProcess(t *testing.T) (int, string) {
	t.Helper()
	child := exec.Command("sleep", "60")
	mustDo(t, child.Start())
	start, err := createRunProcessStart(child.Process.Pid)
	mustDo(t, err)
	mustDo(t, child.Process.Kill())
	var exit *exec.ExitError
	if err := child.Wait(); !errors.As(err, &exit) {
		t.Fatalf("waiting for the killed child: got %v, want an exit error", err)
	}
	return child.Process.Pid, start
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
