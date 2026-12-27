package createrun

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var (
	createRunNamePattern = regexp.MustCompile(`^k0rdent-create-[0-9a-f]{24}$`)
	createRunTempPattern = regexp.MustCompile(`^` + regexp.QuoteMeta(createRunTempPrefix) + `[0-9]+$`)
)

const sharedCreateRunAge = 7 * 24 * time.Hour

// removeExitedCreateRuns deletes run directories left by CLI processes on
// this host that have exited, inactive runs from other boots or hosts, and
// directories a crash left half built.
func removeExitedCreateRuns(parent, current string, local createRunOwner, now time.Time) {
	root, err := os.OpenRoot(parent)
	if err != nil {
		return
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		stale := false
		switch {
		case name == current:
		case createRunNamePattern.MatchString(name):
			stale = createRunExited(root, name, local, now)
		case createRunTempPattern.MatchString(name):
			info, err := root.Lstat(name)
			stale = err == nil && now.Sub(info.ModTime()) > createRunTempAge && privateRunEntry(filepath.Join(parent, name), info)
		}
		if stale {
			// Root confines the removal, and RemoveAll doesn't follow symlinks.
			if err := root.RemoveAll(name); err != nil {
				slog.Warn("could not remove a stale create reservation", "name", name, "error", err)
			}
		}
	}
}

func privateRunEntry(path string, info fs.FileInfo) bool {
	return info.IsDir() && privateCreateRunDir(path, info)
}

func createRunExited(root *os.Root, name string, local createRunOwner, now time.Time) bool {
	owner, runInfo, ok := readCreateRunOwner(root, name)
	if !ok {
		return false
	}
	if owner.Host == local.Host {
		return createRunProcessGone(owner.PID, owner.Start) && createRunLeasesIdle(root, name, time.Time{})
	}
	// Windows keeps the same host identity across boots.
	if runtime.GOOS == "windows" {
		return false
	}
	// Another boot or PID namespace can belong to a live CLI. Its
	// provider may release the lease between plan and apply.
	cutoff := now.Add(-sharedCreateRunAge)
	return runInfo.ModTime().Before(cutoff) && createRunLeasesIdle(root, name, cutoff)
}

func readCreateRunOwner(root *os.Root, name string) (createRunOwner, fs.FileInfo, bool) {
	runInfo, err := root.Lstat(name)
	if err != nil || !privateRunEntry(filepath.Join(root.Name(), name), runInfo) {
		return createRunOwner{}, nil, false
	}
	record := filepath.Join(name, createRunOwnerFile)
	info, err := root.Lstat(record)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return createRunOwner{}, nil, false
	}
	raw, err := root.ReadFile(record)
	if err != nil {
		return createRunOwner{}, nil, false
	}
	var owner createRunOwner
	if json.Unmarshal(raw, &owner) != nil || owner.PID <= 0 || createRunName(os.Getuid(), owner.PID, owner.Start) != name {
		return createRunOwner{}, nil, false
	}
	return owner, runInfo, true
}

// A zero cutoff checks the lease locks alone.
func createRunLeasesIdle(parent *os.Root, name string, cutoff time.Time) bool {
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return false
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "provider-") {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() || (!cutoff.IsZero() && !info.ModTime().Before(cutoff)) {
			return false
		}
		if active, lockErr := createLeaseActive(dir, entry.Name()); active || lockErr != nil {
			return false
		}
	}
	// Opening a new lease changes the directory mtime.
	info, err := dir.Stat(".")
	return err == nil && (cutoff.IsZero() || info.ModTime().Before(cutoff))
}
