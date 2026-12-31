//go:build unix && !aix && !solaris

package hardwaremint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// The API allows ten mints in a minute. Seven seconds leaves one slot for
// another caller and a margin for small differences in when the API sees them.
const spacing = 7 * time.Second

func Wait(ctx context.Context, path string) error {
	for ctx.Err() == nil {
		delay, err := take(path)
		if err != nil || delay == 0 {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	return ctx.Err()
}

func take(path string) (_ time.Duration, err error) {
	if !filepath.IsAbs(path) || filepath.Base(path) != "hardware-mints" {
		return 0, errors.New("invalid hardware sign-in schedule path")
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	file, err := root.OpenFile("hardware-mints", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	switch err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); {
	case errors.Is(err, unix.EWOULDBLOCK):
		return 10 * time.Millisecond, nil
	case err != nil:
		return 0, err
	}
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > 1 {
		return 0, errors.New("invalid hardware sign-in schedule file")
	}
	if delay := time.Until(info.ModTime().Add(spacing)); info.Size() != 0 && delay > 0 {
		return delay, nil
	}
	// Update the timestamp before releasing the lock. The file holds no
	// credentials and keeps the last turn if the release runner is stopped.
	_, err = file.WriteAt([]byte{1}, 0)
	return 0, err
}
