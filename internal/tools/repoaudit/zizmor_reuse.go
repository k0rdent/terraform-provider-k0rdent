package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// zizmorReuseDirName is the directory, beside the shared Cargo home, that
	// keeps one zizmor build for each set of build inputs.
	zizmorReuseDirName = "zizmor-reuse"
	// zizmorReuseLabel starts every reuse key. Change it when the build
	// changes in a way the key's inputs don't show, such as the arguments
	// zizmorCargoCommand gives Cargo or the variables zizmorBuildKeep names.
	// v1 builds got the caller's whole environment, RUSTFLAGS included.
	// v2 builds could reuse artifacts from the caller's CARGO_TARGET_DIR.
	// v3 builds could use a configured build-dir outside the private tree.
	// v4 builds could use included Cargo files the key didn't hash.
	// v5 builds inherited the caller's TMPDIR.
	// v6 missed retained variables, program identities and extracted sources.
	zizmorReuseLabel = "repoaudit zizmor reuse v7"
	zizmorReuseLock  = "lock"
	zizmorReuseTemp  = ".tmp-"
	zizmorSumFile    = "zizmor.sha256"
)

// zizmorReuse is the locked reuse directory for one run. The run holds the
// lock from its lookup until it has saved its own build, so a second run
// waits and then finds the first run's build instead of compiling beside it.
type zizmorReuse struct {
	dir, key, cargoHome string
	root                *os.Root
	lock                *os.File
	stderr              io.Writer
	build               *exec.Cmd
	inputs              *zizmorInputs
}

// reuseZizmor locks the reuse directory and checks the build inputs and
// extracted dependencies before looking for a matching saved build.
// It returns the path of a private copy of that build when its checksum
// holds, or "" when the caller has to build. Either way the caller must
// unlock the reuse.
func (a auditSystem) reuseZizmor(pin auditArchive) (*zizmorReuse, string, error) {
	if !filepath.IsAbs(a.cargoHome) {
		return nil, "", fmt.Errorf("the zizmor Cargo home %q isn't an absolute path", a.cargoHome)
	}
	r := &zizmorReuse{dir: filepath.Join(filepath.Dir(a.cargoHome), zizmorReuseDirName), cargoHome: a.cargoHome, stderr: a.stderr}
	var binary string
	err := r.open()
	if err == nil {
		err = a.copyZizmorBuildFiles()
	}
	if err == nil {
		err = refuseOtherUserWritableCargoSources(a.cargoHome)
	}
	if err == nil {
		r.build = zizmorCargoCommand(a.temp, a.cargoHome, os.Environ())
		r.inputs, err = a.zizmorBuildInputs(pin, r.build)
	}
	if err == nil && r.inputs == nil {
		return r, "", nil
	}
	if err == nil {
		r.key, err = r.inputs.key(a.cargoHome)
	}
	if err == nil {
		binary, err = r.load(a.temp)
	}
	if err != nil {
		r.unlock()
		return nil, "", err
	}
	return r, binary, nil
}

// open checks the reuse directory with the build directories' guards, takes
// its lock and checks again, since another run may have held the lock for a
// whole build. It clears temporary directories that a killed run left.
func (r *zizmorReuse) open() error {
	if err := r.guard(); err != nil {
		return err
	}
	var err error
	if r.root, err = os.OpenRoot(r.dir); err != nil {
		return err
	}
	if err = r.lockDirectory(); err != nil {
		return err
	}
	if err = r.guard(); err != nil {
		return err
	}
	return r.sweep(func(name string) bool { return strings.HasPrefix(name, zizmorReuseTemp) })
}

func (r *zizmorReuse) lockDirectory() error {
	var err error
	r.lock, err = openLockFile(r.root, zizmorReuseLock)
	if err != nil {
		return err
	}
	return flock(r.lock, true)
}

// cleanZizmorBuilds takes the same lock as a build. Leave the lock in
// place so a waiting builder and the next run still lock the same file.
func cleanZizmorBuilds() error {
	dir, err := zizmorCacheDir()
	if err != nil {
		return err
	}
	if err = checkPrivateDirectory(dir); err != nil {
		return err
	}
	if err = refuseOtherUserWritableCargoPaths(dir); err != nil {
		return err
	}
	cache, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer cache.Close()
	if _, err = cache.Lstat(zizmorReuseDirName); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	r := &zizmorReuse{dir: filepath.Join(dir, zizmorReuseDirName)}
	if err = checkPrivateDirectory(r.dir); err != nil {
		return err
	}
	// Root both opens and removals in the cache, even if a link changes.
	r.root, err = cache.OpenRoot(zizmorReuseDirName)
	if err != nil {
		return err
	}
	defer r.unlock()
	if err := r.lockDirectory(); err != nil {
		return err
	}
	return r.sweep(func(name string) bool {
		key, err := hex.DecodeString(name)
		return err == nil && len(key) == sha256.Size
	})
}

// guard refuses the reuse directory unless it's a directory you own that
// nobody else can write, under parents only you or root can write. These
// are the checks the build directories get. It checks the shared Cargo home
// and its configuration again too. The reuse key hashes that configuration,
// so checking it here, under the lock and before the key is made, keeps a
// file another user can write from choosing which saved build a hit runs,
// and refuses the run before it does any other work.
func (r *zizmorReuse) guard() error {
	if err := preparePrivateDirectory(r.dir); err != nil {
		return err
	}
	if err := refuseOtherUserWritableCargoPaths(r.dir); err != nil {
		return err
	}
	return refuseOtherUserWritableCargoHome(r.cargoHome)
}

func (r *zizmorReuse) sweep(remove func(string) bool) error {
	dir, err := r.root.Open(".")
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	if err = errors.Join(err, dir.Close()); err != nil {
		return err
	}
	for _, name := range names {
		if remove(name) {
			if err := r.root.RemoveAll(name); err != nil {
				return err
			}
		}
	}
	return nil
}

// unlock lets go of the lock. Closing the file releases it.
func (r *zizmorReuse) unlock() {
	if r == nil {
		return
	}
	if r.lock != nil {
		_ = r.lock.Close()
	}
	if r.root != nil {
		_ = r.root.Close()
	}
}

// openLockFile opens the lock file, creating it when it's missing. It
// creates with O_EXCL and opens with no O_CREATE. When three runs opened
// the same new file with O_CREATE at once on macOS, one got ENOENT in 3 of
// 20 tries, though the directory and the file were both there.
func openLockFile(root *os.Root, name string) (*os.File, error) {
	var err error
	for range 5 {
		var f *os.File
		if f, err = root.OpenFile(name, os.O_RDWR, 0); !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
		if f, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600); !errors.Is(err, os.ErrExist) {
			return f, err
		}
	}
	return nil, err
}

// load copies the saved build for r.key into the run's private directory and
// returns the copy's path. It returns "" when there's no saved build, when
// the entry or a file in it isn't yours alone to write, or when the build's
// recorded checksum is missing or doesn't match. Then it removes the entry so
// the caller's new build takes its place. Anyone who could write the binary
// could write its record to match, so the checksum alone can't vouch for a
// loose entry. The copy holds the bytes that were checked, so nothing runs
// from the shared directory.
func (r *zizmorReuse) load(private string) (string, error) {
	info, err := r.root.Lstat(r.key)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if !info.IsDir() {
		r.discard("isn't a directory")
		return "", nil
	}
	if err = r.refuseSharedEntry(r.key, info); err != nil {
		r.discard(fmt.Sprintf("can't be trusted (%v)", err))
		return "", nil
	}
	binary, binaryErr := r.readRegular(filepath.Join(r.key, "zizmor"))
	recorded, sumErr := r.readRegular(filepath.Join(r.key, zizmorSumFile))
	switch {
	case binaryErr != nil || sumErr != nil:
		r.discard(fmt.Sprintf("is incomplete or can't be trusted (%v)", errors.Join(binaryErr, sumErr)))
		return "", nil
	case strings.TrimSpace(string(recorded)) != fmt.Sprintf("%x", sha256.Sum256(binary)):
		r.discard("doesn't match its recorded SHA-256")
		return "", nil
	}
	dst, err := os.OpenRoot(private)
	if err != nil {
		return "", err
	}
	defer dst.Close()
	if err := dst.MkdirAll("bin", 0o700); err != nil {
		return "", err
	}
	if err := dst.WriteFile(filepath.Join("bin", "zizmor"), binary, 0o700); err != nil {
		return "", err
	}
	fmt.Fprintf(r.stderr, "zizmor: reusing the build in %s\n", filepath.Join(r.dir, r.key))
	return filepath.Join(private, "bin", "zizmor"), nil
}

// readRegular reads a saved file that's a regular file, not a link, and
// that only you can write. It checks the file it opened and reads that same
// file, so a swap between the check and the read can't slip in.
func (r *zizmorReuse) readRegular(name string) ([]byte, error) {
	if info, err := r.root.Lstat(name); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s isn't a regular file", name)
	}
	f, err := r.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s isn't a regular file", name)
	}
	if err == nil {
		err = r.refuseSharedEntry(name, info)
	}
	if err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

// refuseSharedEntry refuses a saved file or directory that another user
// owns, or that anyone else can write through its mode or its access control
// list. name is relative to the reuse directory.
func (r *zizmorReuse) refuseSharedEntry(name string, info os.FileInfo) error {
	owner, ok := fileOwner(info)
	if !ok || owner != os.Getuid() {
		return fmt.Errorf("%s isn't owned by the current user", name)
	}
	problem, err := otherWritersOf(filepath.Join(r.dir, name), info, owner)
	switch {
	case err != nil:
		return err
	case problem != "":
		return fmt.Errorf("%s %s", name, problem)
	default:
		return nil
	}
}

// discard removes a saved build that can't be used. When it can't be
// removed, such as one another user owns, the run still builds its own and
// never runs the saved one. Its save then fails with a warning.
func (r *zizmorReuse) discard(problem string) {
	entry := filepath.Join(r.dir, r.key)
	fmt.Fprintf(r.stderr, "zizmor: the saved build in %s %s, so this run builds it again\n", entry, problem)
	if err := r.root.RemoveAll(r.key); err != nil {
		fmt.Fprintf(r.stderr, "zizmor: couldn't remove %s, so it stays, unused: %v\n", entry, err)
	}
}

// save keeps the build in the run's private directory for later runs. It
// writes a temporary directory beside the entry and renames it into place, so
// no run ever finds half of one.
func (r *zizmorReuse) save(private string) error {
	if r.inputs == nil {
		return nil
	}
	if err := r.guard(); err != nil {
		return err
	}
	// Cargo can populate registry/src on a miss. Save with those packages
	// included so the very next run can reuse a cold build.
	key, err := r.inputs.key(r.cargoHome)
	if err != nil {
		return err
	}
	r.key = key
	src, err := os.OpenRoot(private)
	if err != nil {
		return err
	}
	defer src.Close()
	binary, err := src.ReadFile(filepath.Join("bin", "zizmor"))
	if err != nil {
		return err
	}
	staged := zizmorReuseTemp + rand.Text()
	if err = r.root.Mkdir(staged, 0o700); err != nil {
		return err
	}
	sum := fmt.Sprintf("%x\n", sha256.Sum256(binary))
	err = errors.Join(
		r.root.WriteFile(filepath.Join(staged, "zizmor"), binary, 0o700),
		r.root.WriteFile(filepath.Join(staged, zizmorSumFile), []byte(sum), 0o600),
	)
	if err == nil {
		err = r.root.RemoveAll(r.key)
	}
	if err == nil {
		err = r.root.Rename(staged, r.key)
	}
	if err != nil {
		return errors.Join(err, r.root.RemoveAll(staged))
	}
	return nil
}
