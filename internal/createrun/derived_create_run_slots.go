package createrun

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ReservePlan reports whether a live provider already planned the ID.
func (run *Run) ReservePlan(endpoint, id string) (bool, error) {
	root, err := os.OpenRoot(run.dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	return reservePlannedCreateSlot(root, slotName(false, endpoint, id), filepath.Base(run.lease.Name()))
}

// ReleasePlan clears a slot only if this provider still owns its lease.
func (run *Run) ReleasePlan(endpoint, id string) (err error) {
	file, err := run.lockedSlot(slotName(false, endpoint, id), os.O_RDWR)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	prior, err := io.ReadAll(io.LimitReader(file, 64))
	if err != nil || string(prior) != filepath.Base(run.lease.Name()) {
		return err
	}
	return file.Truncate(0)
}

// PlannedCreate reports whether any provider in this CLI run planned a create
// of the ID. A provider can exit between its own plan and another's read.
func (run *Run) PlannedCreate(endpoint, id string) (bool, error) {
	file, err := run.lockedSlot(slotName(false, endpoint, id), os.O_RDWR)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	return err == nil && info.Size() > 0, err
}

// Creation identifies a managed instance within this CLI run. A reservation
// has a receipt before the provider knows the platform UID.
type Creation struct {
	UID, Receipt string
}

func slotName(creating bool, endpoint, id string) string {
	key := sha256.Sum256(fmt.Appendf(nil, "%t\x00%s\x00%s", creating, endpoint, id))
	return fmt.Sprintf("%x", key)
}

// ReadCreation returns the current reservation, or the zero value if vacant.
func (run *Run) ReadCreation(endpoint, id string) (Creation, error) {
	file, err := run.lockedSlot(slotName(true, endpoint, id), os.O_RDWR)
	if errors.Is(err, fs.ErrNotExist) {
		return Creation{}, nil
	}
	if err != nil {
		return Creation{}, err
	}
	defer file.Close()
	return readCreation(file)
}

// SwapCreation changes a reservation only if it still matches prior. A zero
// next value releases the reservation without unlinking the lock file.
func (run *Run) SwapCreation(endpoint, id string, prior, next Creation) (swapped bool, err error) {
	file, err := run.lockedSlot(slotName(true, endpoint, id), os.O_CREATE|os.O_RDWR)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	current, err := readCreation(file)
	if err != nil || current != prior {
		return false, err
	}
	if next == (Creation{}) {
		return true, file.Truncate(0)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	if _, err = file.WriteAt(raw, 0); err != nil {
		return false, err
	}
	return true, file.Truncate(int64(len(raw)))
}

func (run *Run) lockedSlot(name string, flags int) (*os.File, error) {
	root, err := os.OpenRoot(run.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := openSlot(root, name, flags&os.O_CREATE != 0)
	if err != nil {
		return nil, err
	}
	if err := lockCreateFile(file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func readCreation(file *os.File) (Creation, error) {
	var recorded Creation
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(raw) == 0 {
		return recorded, err
	}
	if len(raw) > 4096 {
		return recorded, errors.New("the create reservation is too large")
	}
	err = json.Unmarshal(raw, &recorded)
	return recorded, err
}

// slotCreateAttempts bounds openSlot. Slot files are never unlinked, so a
// create that loses a race finds the file on the next open.
const slotCreateAttempts = 64

// openSlot opens a slot for reading and writing, creating it when create is
// set. Two providers can create the same slot at once, and on macOS an
// O_CREATE open through os.Root can then fail with ENOENT. So a new slot is
// created with O_EXCL, and a create that finds it made or missing opens again.
func openSlot(root *os.Root, name string, create bool) (*os.File, error) {
	file, err := root.OpenFile(name, os.O_RDWR, 0)
	if !create || !errors.Is(err, fs.ErrNotExist) {
		return file, err
	}
	for range slotCreateAttempts {
		file, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil || !errors.Is(err, fs.ErrExist) && !errors.Is(err, fs.ErrNotExist) {
			return file, err
		}
		if file, err = root.OpenFile(name, os.O_RDWR, 0); !errors.Is(err, fs.ErrNotExist) {
			return file, err
		}
	}
	return nil, err
}

func reservePlannedCreateSlot(root *os.Root, name, lease string) (bool, error) {
	file, err := openSlot(root, name, true)
	if err != nil {
		return false, err
	}
	defer file.Close()
	if err = lockCreateFile(file); err != nil {
		return false, err
	}
	prior, err := io.ReadAll(io.LimitReader(file, 64))
	if err != nil {
		return false, err
	}
	if len(prior) > 0 {
		live, leaseErr := createLeaseActive(root, string(prior))
		if leaseErr != nil || live {
			return live, leaseErr
		}
	}
	if err = file.Truncate(0); err != nil {
		return false, err
	}
	_, err = file.WriteAt([]byte(lease), 0)
	return false, err
}

func createLeaseActive(root *os.Root, lease string) (bool, error) {
	file, live, err := checkCreateLease(root, lease)
	if err != nil {
		return false, err
	}
	defer file.Close()
	return live, nil
}

// checkCreateLease reports whether a provider still holds its lease. The check
// lasts until the caller closes the file.
func checkCreateLease(root *os.Root, lease string) (*os.File, bool, error) {
	owner, err := root.OpenFile(lease, os.O_RDWR, 0)
	if err != nil {
		return nil, false, err
	}
	live, err := createFileLocked(owner)
	if err != nil {
		return nil, false, errors.Join(err, owner.Close())
	}
	return owner, live, nil
}
