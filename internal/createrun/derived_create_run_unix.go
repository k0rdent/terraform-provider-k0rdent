//go:build darwin || linux

package createrun

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const createRunChild = "k0rdent-provider"

var (
	errSharedCreatePath       = errors.New("another user can replace the reservation path")
	errCreateRunProcessExited = errors.New("the CLI process has exited")
)

func openCreateRunParent() (string, error) {
	dataDir, createBelow, err := createDataPath()
	if err != nil {
		return "", err
	}
	dir, err := privateCreateRunChild(dataDir, createBelow)
	if err != nil {
		return "", fmt.Errorf("cannot open create reservations for CLI data directory %q: %w. Set TF_DATA_DIR to a writable directory owned by this user with existing, protected parent directories", dataDir, err)
	}
	return dir, nil
}

func createDataPath() (dataDir, createBelow string, err error) {
	dataDir = os.Getenv("TF_DATA_DIR")
	if dataDir == "" {
		dataDir = ".terraform"
	}
	if filepath.IsAbs(dataDir) {
		return filepath.Clean(dataDir), "", nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	// The CLI has already applied -chdir. Use the physical directory so
	// provider aliases and relative paths with .. resolve in the same place.
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", "", err
	}
	if filepath.IsLocal(dataDir) {
		createBelow = strings.TrimPrefix(cwd, "/") + "/"
	}
	return filepath.Join(cwd, dataDir), createBelow, nil
}

func privateCreateRunChild(parent, createBelow string) (string, error) {
	root, err := os.OpenRoot("/")
	if err != nil {
		return "", err
	}
	defer root.Close()

	path := filepath.Clean(strings.TrimPrefix(parent, "/"))
	relative, err := prepareCreateDataDir(root, path, createBelow, true)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(relative, createRunChild)
	if mkdirErr := root.Mkdir(dir, 0o700); mkdirErr != nil && !errors.Is(mkdirErr, fs.ErrExist) {
		return "", mkdirErr
	}
	info, err := root.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !privateRunEntry(dir, info) {
		return "", fmt.Errorf("reservation directory %q must be owned by this user with mode 0700", filepath.Join("/", dir))
	}
	return filepath.Join("/", dir), nil
}

// A trusted sticky ancestor (such as /tmp) protects entries owned by root
// or this user. Create missing intermediate directories only beneath cwd.
func prepareCreateDataDir(root *os.Root, path, createBelow string, leaf bool) (string, error) {
	parent := filepath.Dir(path)
	if parent != path {
		dir, err := prepareCreateDataDir(root, parent, createBelow, false)
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, filepath.Base(path))
	}
	info, err := root.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) && (leaf || createBelow != "" && strings.HasPrefix(path, createBelow)) {
		if mkdirErr := root.Mkdir(path, 0o700); mkdirErr != nil && !errors.Is(mkdirErr, fs.ErrExist) {
			return "", mkdirErr
		}
		info, err = root.Lstat(path)
	}
	if err != nil {
		return "", err
	}
	return verifyCreateDataDir(root, path, info, leaf)
}

func verifyCreateDataDir(root *os.Root, path string, info fs.FileInfo, leaf bool) (string, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("cannot determine the owner of %q", path)
	}
	uid := int(stat.Uid)
	// macOS exposes /var and /tmp as root-owned aliases.
	if !leaf && filepath.Dir(path) == "." && uid == 0 && info.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(filepath.Join("/", path))
		if err != nil {
			return "", err
		}
		return prepareCreateDataDir(root, filepath.Clean(strings.TrimPrefix(target, "/")), "", false)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q must be a real directory", filepath.Join("/", path))
	}
	if !createDataModeAllowed(info, uid, leaf) {
		return "", fmt.Errorf("%q: %w", filepath.Join("/", path), errSharedCreatePath)
	}
	problem, err := createDataDirACLProblem(root, path, info)
	if err != nil {
		return "", err
	}
	if problem != "" {
		return "", fmt.Errorf("%q %s: %w", filepath.Join("/", path), problem, errSharedCreatePath)
	}
	return path, nil
}

func createDataModeAllowed(info fs.FileInfo, uid int, leaf bool) bool {
	owned := uid == createRunUID()
	writable := info.Mode().Perm()&0o022 != 0
	sticky := info.Mode()&os.ModeSticky != 0
	if !owned && uid != 0 || writable && (!sticky || leaf) {
		return false
	}
	return !leaf || owned
}

// createRunUID is the user that must own reservation directories. Tests
// replace it to stand in for another user.
var createRunUID = os.Getuid

func privateCreateRunDir(_ string, info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == createRunUID() && info.Mode().Perm() == 0o700
}

// createRunProcessGone reports whether the CLI process that owned a run has
// exited, either with no process left at its PID or with another in its place.
func createRunProcessGone(pid int, start string) bool {
	current, err := createRunProcessStart(pid)
	if err == nil {
		return current != start
	}
	// A missing stat file alone is ambiguous on a restricted /proc. ESRCH
	// from the kernel confirms absence, including an exit during the query.
	return errors.Is(err, errCreateRunProcessExited) || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// lockCreateFile waits for the exclusive lock.
func lockCreateFile(file *os.File) error {
	return flockCreateFile(file, syscall.LOCK_EX)
}

// tryLockCreateFile takes the exclusive lock only if it's free.
func tryLockCreateFile(file *os.File) (bool, error) {
	err := flockCreateFile(file, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// createFileLocked reports whether another descriptor holds the exclusive
// lock. The shared lock it takes lets any number of checks pass at once.
func createFileLocked(file *os.File) (bool, error) {
	err := flockCreateFile(file, syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func flockCreateFile(file *os.File, how int) error {
	for {
		if err := syscall.Flock(int(file.Fd()), how); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
