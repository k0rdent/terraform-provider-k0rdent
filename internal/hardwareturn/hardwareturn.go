// Package hardwareturn coordinates server reservations between hardware tests
// and the release runner. Each test identifies its clusters, starts with a
// reservation for its initial size, requests capacity before growth, and
// releases capacity after shrinking. Two clusters can share the project quota.
//
// The test and runner communicate through files in a private directory. Without
// the directory, calls succeed immediately, as in a standalone test or a run
// against the fake.
package hardwareturn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DirEnv names the directory the runner made for this test.
const DirEnv = "HARDWARE_TURN_DIR"

const (
	requestFile = "request"
	noticeFile  = "acknowledged"
	grantFile   = "granted"
	gateFile    = "gate-passed"
	madeFile    = "clusters"

	peak  = "peak"
	start = "start"

	refused = " refused"

	poll = 2 * time.Second

	// noticeLimit is how long the runner may take to notice a request. It looks
	// every few seconds, and slow readings of the landscape can hold it up.
	noticeLimit = 15 * time.Minute
)

// The runner and the tests use the same timeouts so a test doesn't stop waiting
// before the runner does.
const (
	// ReleaseLimit is how long the runner waits for a deleted cluster's servers to
	// stop counting against quota.
	ReleaseLimit = 2 * time.Hour

	// OutageLimit is how long the quota may stay unreadable.
	OutageLimit = time.Hour

	// ServerWait limits the wait for servers in use outside the run, including time
	// to wipe returned servers.
	ServerWait = 3 * time.Hour

	// CreateLimit is longer than any create on hardware that succeeded so far. A
	// cleanup waits that long for a cluster that's still being created.
	CreateLimit = 3 * time.Hour
)

// ErrRefused is Grow's answer when the servers never came free.
var ErrRefused = errors.New("the landscape has no server for this test to add")

// Turn is the test's side.
type Turn struct {
	dir string
	seq int
}

// FromEnv reads the directory the runner passed, if there's one.
func FromEnv() *Turn { return &Turn{dir: os.Getenv(DirEnv)} }

// Grow waits for the runner to reserve enough servers for the test's peak
// usage. It returns ErrRefused if the runner can't reserve them. A decision can
// take hours, so Grow repeats the request until the runner acknowledges it. If
// no acknowledgement arrives, the test fails while cleanup is still possible.
func (t *Turn) Grow(ctx context.Context) error {
	if t.dir == "" {
		return nil
	}
	if err := t.ask(peak); err != nil {
		return err
	}
	want, asked, noticed := strconv.Itoa(t.seq), time.Now(), false
	for {
		raw, err := os.ReadFile(filepath.Join(t.dir, grantFile))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		switch string(raw) {
		case want:
			return nil
		case want + refused:
			return ErrRefused
		}
		if !noticed {
			if noticed, err = t.repeat(want, asked); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the servers this test adds: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

// repeat writes a request again that the runner hasn't acknowledged.
func (t *Turn) repeat(want string, asked time.Time) (noticed bool, err error) {
	notice, err := os.ReadFile(filepath.Join(t.dir, noticeFile))
	switch {
	case string(notice) == want:
		return true, nil
	case time.Since(asked) < noticeLimit:
		return false, t.write(peak)
	}
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return false, errors.Join(fmt.Errorf("the runner didn't notice the request for servers within %s", noticeLimit), err)
}

// Shrink gives back what Grow got. Call it once the platform reports the
// servers gone from the cluster.
func (t *Turn) Shrink() error {
	if t.dir == "" {
		return nil
	}
	return t.ask(start)
}

func (t *Turn) ask(level string) error {
	t.seq++
	return t.write(level)
}

func (t *Turn) write(level string) error {
	return replace(filepath.Join(t.dir, requestFile), fmt.Sprintf("%d %s", t.seq, level))
}

// PassGate signals that the prerequisite check passed and other clusters may
// start.
func (t *Turn) PassGate() error {
	if t.dir == "" {
		return nil
	}
	return replace(filepath.Join(t.dir, gateFile), "passed")
}

// Made identifies a test's cluster to the runner by the UID in the create
// response. The project list alone can't establish ownership.
func (t *Turn) Made(uid string) error {
	if t.dir == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(t.dir, madeFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strings.ToLower(uid) + "\n")
	return errors.Join(err, f.Close())
}

// Desk is the runner's side of one test.
type Desk struct {
	Dir  string
	seen int
}

// Request is what a test asked for since the last look.
type Request struct {
	seq  int
	Peak bool
}

// Next returns a request that wasn't returned before, or nil. It acknowledges a
// request first, so the test knows that an answer will come.
func (d *Desk) Next() (*Request, error) {
	raw, err := os.ReadFile(filepath.Join(d.Dir, requestFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	number, level, _ := strings.Cut(string(raw), " ")
	seq, err := strconv.Atoi(number)
	if err != nil || level != peak && level != start {
		return nil, fmt.Errorf("unreadable server request %q", raw)
	}
	if seq == d.seen {
		return nil, nil
	}
	if err := replace(filepath.Join(d.Dir, noticeFile), number); err != nil {
		return nil, fmt.Errorf("acknowledge a server request: %w", err)
	}
	d.seen = seq
	return &Request{seq: seq, Peak: level == peak}, nil
}

// Grant lets the test go on.
func (d *Desk) Grant(r Request) error {
	return replace(filepath.Join(d.Dir, grantFile), strconv.Itoa(r.seq))
}

// Refuse tells the test to go on without the servers.
func (d *Desk) Refuse(r Request) error {
	return replace(filepath.Join(d.Dir, grantFile), strconv.Itoa(r.seq)+refused)
}

// Made lists the clusters the test has created so far.
func (d *Desk) Made() ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(d.Dir, madeFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return strings.Fields(string(raw)), err
}

// GatePassed is whether the test called PassGate.
func (d *Desk) GatePassed() (bool, error) {
	_, err := os.Stat(filepath.Join(d.Dir, gateFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// replace never leaves a half-written file for the other process to read.
func replace(path, body string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".turn-*")
	if err != nil {
		return err
	}
	_, err = f.WriteString(body)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// At is the test's side in a directory the caller knows.
func At(dir string) *Turn { return &Turn{dir: dir} }
