package createrun

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"time"
)

const handoffRetry = 20 * time.Millisecond

// LockHandoff waits until no other provider of this CLI run is writing to the
// object, and keeps them out until unlock. The operating system releases the
// lock when a provider exits, so a killed run can't leave one behind.
func (run *Run) LockHandoff(ctx context.Context, endpoint, object string) (unlock func() error, err error) {
	root, err := os.OpenRoot(run.dir)
	if err != nil {
		return nil, err
	}
	file, err := openSlot(root, handoffName(endpoint, object), true)
	if err = errors.Join(err, root.Close()); err != nil {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
		return nil, err
	}
	ticker := time.NewTicker(handoffRetry)
	defer ticker.Stop()
	for {
		locked, err := tryLockCreateFile(file)
		if err != nil {
			return nil, errors.Join(err, file.Close())
		}
		if locked {
			return file.Close, nil
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), file.Close())
		case <-ticker.C:
		}
	}
}

func handoffName(endpoint, object string) string {
	key := sha256.Sum256(fmt.Appendf(nil, "handoff\x00%s\x00%s", endpoint, object))
	return fmt.Sprintf("%x", key)
}
