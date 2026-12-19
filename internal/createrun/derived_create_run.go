package createrun

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Run coordinates derived-ID reservations among one CLI process’s providers.
type Run struct {
	dir       string
	lease     *os.File
	stopLease context.CancelFunc
}

// Open joins the parent CLI’s reservation directory. It returns nil on unsupported platforms.
func Open() (*Run, error) {
	return openCreateRun(context.Background(), createRunHost)
}

func openCreateRun(ctx context.Context, hostIdentity func() (string, error)) (*Run, error) {
	pid := os.Getppid()
	start, err := createRunProcessStart(pid)
	if err != nil || start == "" {
		return nil, err
	}
	parent, err := openCreateRunParent()
	if err != nil {
		return nil, err
	}
	name := createRunName(os.Getuid(), pid, start)
	// Without the host identity, cleanup can't tell this machine's runs from
	// another's, so it keeps them all.
	host, hostErr := hostIdentity()
	owner := createRunOwner{PID: pid, Start: start, Host: host}
	dir, err := createRunDir(parent, name, owner)
	if err != nil {
		return nil, err
	}
	if hostErr == nil && host != "" {
		removeExitedCreateRuns(parent, name, owner, time.Now())
	}
	lease, err := os.CreateTemp(dir, "provider-")
	if err != nil {
		return nil, err
	}
	// The operating system releases the lock when the provider process exits,
	// including between the CLI's initial plan and its apply-time replan.
	if err := lockCreateFile(lease); err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	leaseCtx, stopLease := context.WithCancel(ctx)
	go refreshCreateRunLease(leaseCtx, lease)
	return &Run{dir: dir, lease: lease, stopLease: stopLease}, nil
}

// Close releases this provider's lease. The reservation files remain available
// to other providers of the same CLI, including between plan and apply.
func (run *Run) Close() error {
	run.stopLease()
	return run.lease.Close()
}

const createRunLeaseRefresh = time.Hour

func refreshCreateRunLease(ctx context.Context, lease *os.File) {
	ticker := time.NewTicker(createRunLeaseRefresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Update mtime through the held descriptor. If a write fails
			// transiently, try again on the next tick.
			if _, err := lease.WriteAt([]byte{0}, 0); errors.Is(err, os.ErrClosed) {
				return
			}
		}
	}
}

// createRunName names the directory for one CLI invocation. The start time
// separates a fresh invocation from a reused PID.
func createRunName(uid, pid int, start string) string {
	run := sha256.Sum256(fmt.Appendf(nil, "%d/%d/%s", uid, pid, start))
	return fmt.Sprintf("k0rdent-create-%x", run[:12])
}

// createRunOwnerFile records which CLI process a run directory belongs to.
const createRunOwnerFile = "cli"

type createRunOwner struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
	// Host identifies the machine and PID namespace the PID belongs to. A
	// shared CLI data directory can hold runs from several.
	Host string `json:"host"`
}

// createRunTempPrefix names a run directory that's still being built.
const createRunTempPrefix = ".k0rdent-create-new-"

// createRunTempAge is how long a directory being built can stay before
// cleanup takes it as left by a crash. Building one takes milliseconds.
const createRunTempAge = 24 * time.Hour

// createRunDir creates the run directory with its owner record already in
// it, by building it under a temporary name and renaming it into place. A
// crash can then leave only a temporary directory, which no run reserves in
// and cleanup removes once it's old, never an unmarked run directory.
func createRunDir(parent, name string, owner createRunOwner) (string, error) {
	dir := filepath.Join(parent, name)
	temp, err := os.MkdirTemp(parent, createRunTempPrefix)
	if err != nil {
		return "", err
	}
	renamed := false
	defer func() {
		if !renamed {
			if cleanupErr := os.RemoveAll(temp); cleanupErr != nil {
				slog.Warn("could not remove a temporary create reservation", "error", cleanupErr)
			}
		}
	}()
	if err = recordCreateRunOwner(temp, owner); err != nil {
		return "", err
	}
	// Another provider of the same CLI may have renamed its copy into place
	// first. The rename then fails, and this one joins that directory.
	renameErr := os.Rename(temp, dir)
	renamed = renameErr == nil
	info, err := os.Lstat(dir)
	if err != nil {
		return "", errors.Join(renameErr, err)
	}
	if !privateRunEntry(dir, info) {
		return "", fmt.Errorf("the create reservation directory %s is not private", dir)
	}
	// A directory an earlier version created may lack the record.
	return dir, recordCreateRunOwner(dir, owner)
}

// recordCreateRunOwner writes the owner record once, by rename, so another
// provider never reads half of it.
func recordCreateRunOwner(dir string, owner createRunOwner) (err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if _, err = root.Lstat(createRunOwnerFile); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	raw, err := json.Marshal(owner)
	if err != nil {
		return err
	}
	temp := fmt.Sprintf("%s.%d", createRunOwnerFile, os.Getpid())
	if err = root.WriteFile(temp, raw, 0o600); err != nil {
		return err
	}
	if err = root.Rename(temp, createRunOwnerFile); err != nil {
		return errors.Join(err, root.Remove(temp))
	}
	return nil
}
