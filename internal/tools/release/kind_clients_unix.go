//go:build unix && !aix && !solaris

package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindclients"
)

// takeKindClient chooses under a file lock, since commands start at once.
func takeKindClient(path string, clients []kindclients.Client, tokens int) (_ kindclients.Client, _ time.Duration, err error) {
	var none kindclients.Client
	file, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_RDWR|hardwareJournalNoFollow, 0o600)
	if err != nil {
		return none, 0, err
	}
	// Closing the file releases the lock.
	defer func() { err = errors.Join(err, file.Close()) }()
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return none, 0, err
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return none, 0, err
	}
	ledger := kindclients.Ledger{}
	if len(raw) != 0 {
		if err = json.Unmarshal(raw, &ledger); err != nil {
			return none, 0, err
		}
	}
	client, wait, err := ledger.Take(clients, tokens, time.Now())
	if err != nil || wait > 0 {
		return none, wait, err
	}
	if raw, err = json.Marshal(ledger); err != nil {
		return none, 0, err
	}
	if err = file.Truncate(0); err != nil {
		return none, 0, err
	}
	_, err = file.WriteAt(raw, 0)
	return client, 0, err
}

// becomeCommand replaces this process, so a signal sent to the CLI reaches it.
func becomeCommand(path string, args, environment []string) error {
	resolved, err := execpath.Resolve(path)
	if err != nil {
		return err
	}
	// #nosec G204 -- Resolve checks that the pinned CLI is an absolute path to a regular executable. The arguments are the ones its caller gave the CLI.
	return syscall.Exec(resolved, append([]string{path}, args...), environment)
}
