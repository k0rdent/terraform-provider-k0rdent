package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/internal/gosecbuild"
)

type auditArchive struct {
	url, filename, sha string
}

type installedAudit struct {
	name, path string
}

func (a auditSystem) install(tool string) (installedAudit, error) {
	var path string
	var err error
	switch tool {
	case workflowAuditTool:
		path, err = a.buildZizmor()
	case "gitleaks":
		path, err = a.buildGoTool(tool, "github.com/zricethezav/gitleaks/v8")
	case gosecAudit:
		path, err = a.buildGoTool(tool, "github.com/securego/gosec/v2/cmd/gosec")
	case osvAudit:
		path, err = a.buildGoTool(tool, "github.com/google/osv-scanner/v2/cmd/osv-scanner")
	default:
		return installedAudit{}, fmt.Errorf("unknown scanner %q", tool)
	}
	if err != nil {
		return installedAudit{}, err
	}
	if err := execpath.CheckBuilt(path); err != nil {
		return installedAudit{}, err
	}
	return installedAudit{name: tool, path: path}, nil
}

const zizmorCrateFile = "zizmor-1.33.1.crate"

// zizmorCrate is the pinned zizmor release. The tests swap in a small crate.
var zizmorCrate = auditArchive{
	url:      "https://static.crates.io/crates/zizmor/" + zizmorCrateFile,
	filename: zizmorCrateFile,
	sha:      "82f8a58633fbe8fb57b45c54ff2e1a00b055c825716dab2230c7ee86f5d2c61e",
}

// buildZizmor reuses a saved build with a matching key or builds the pinned
// crate and saves the build.
func (a auditSystem) buildZizmor() (string, error) {
	pin := zizmorCrate
	cache, err := a.openCache()
	if err != nil {
		return "", err
	}
	defer cache.Close()
	archive, err := a.verifiedArchive(pin, cache)
	if err != nil {
		return "", err
	}
	reuse, binary, err := a.reuseZizmor(pin)
	if err != nil {
		return "", err
	}
	defer reuse.unlock()
	if binary != "" {
		return binary, nil
	}
	if err := unpackCrate(a.temp, archive); err != nil {
		return "", fmt.Errorf("couldn't unpack the zizmor crate: %w", err)
	}
	a.root = a.temp
	if code, err := a.command(reuse.build); code != 0 || err != nil {
		return "", fmt.Errorf("couldn't build zizmor with the pinned Rust toolchain: exit %d: %v", code, err)
	}
	if err := reuse.save(a.temp); err != nil {
		fmt.Fprintf(a.stderr, "zizmor: couldn't save this build for later runs, so the next run builds again: %v\n", err)
	}
	return filepath.Join(a.temp, "bin", "zizmor"), nil
}

// unpackCrate extracts the checksum-verified Cargo package into the private build tree.
func unpackCrate(dir string, archive []byte) error {
	zipped, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	defer zipped.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	const maxUnpackedSize = 64 << 20
	raw := &io.LimitedReader{R: zipped, N: maxUnpackedSize + 1}
	entries := tar.NewReader(raw)
	for {
		header, err := entries.Next()
		if errors.Is(err, io.EOF) {
			// Read through the gzip trailer so its checksum is checked as well.
			_, err = io.CopyN(io.Discard, raw, raw.N)
			if raw.N == 0 {
				return errors.New("unpacked zizmor crate exceeds 64 MiB")
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err != nil {
			return err
		}
		if err := unpackCrateEntry(root, entries, header); err != nil {
			return err
		}
	}
}

func unpackCrateEntry(root *os.Root, entries io.Reader, header *tar.Header) error {
	name := strings.TrimSuffix(header.Name, "/")
	if !fs.ValidPath(name) {
		return fmt.Errorf("invalid crate entry %q", header.Name)
	}
	_, name, hasChild := strings.Cut(name, "/")
	if !hasChild {
		return nil // strip the package's top-level directory
	}
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return fmt.Errorf("invalid crate entry %q", header.Name)
	}
	name = filepath.FromSlash(name)
	switch header.Typeflag {
	case tar.TypeDir:
		return root.MkdirAll(name, 0o755)
	case tar.TypeReg:
		// reuseZizmor copied and hashed the repository's build inputs.
		if name == "Cargo.lock" || name == "rust-toolchain.toml" {
			return nil
		}
		if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, header.FileInfo().Mode().Perm())
		if err != nil {
			return err
		}
		_, err = io.CopyN(file, entries, header.Size)
		return errors.Join(err, file.Close())
	default:
		return fmt.Errorf("unsupported crate entry %q", header.Name)
	}
}

// zizmorCacheEnv names a private directory that holds the zizmor builds and
// their Cargo home in place of the user cache directory. It gets the same
// checks: Cargo looks for configuration in every directory above its build.
const zizmorCacheEnv = "ZIZMOR_CACHE_DIR"

// cargoConfigDir is the directory, in the build directory and each one above
// it, where Cargo looks for config.toml and config.
const cargoConfigDir = ".cargo"

const (
	cargoDirectoryRisk = "Cargo looks for configuration above its build directory, so another user who can write here could make the zizmor build run their code"
	cargoConfigRisk    = "If Cargo uses this file, another user who can write it could make the zizmor build run their code"
	cargoConfigDirRisk = "Cargo looks for configuration in this directory, so another user who can write here could add a file that makes the zizmor build run their code"
)

// unsafeCacheError says which path failed which check, why that matters, and
// how to point the build somewhere safe.
type unsafeCacheError struct {
	path, problem, risk string
}

func (e unsafeCacheError) Error() string {
	return fmt.Sprintf("%s %s. %s. Set %s to a directory that only you can write, under parents that only you or root can write", e.path, e.problem, e.risk, zizmorCacheEnv)
}

func zizmorCacheDir() (string, error) {
	if dir := os.Getenv(zizmorCacheEnv); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("%s is %q, which isn't an absolute path. Set it to the absolute path of a directory that only you can write", zizmorCacheEnv, dir)
		}
		// checkPrivateDirectory refuses this directory if it's missing
		// rather than create it.
		return filepath.Clean(dir), nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("there is no user cache directory (%v), and the zizmor build needs a private one for Cargo. Set %s to a directory that only you can write", err, zizmorCacheEnv)
	}
	if err := createMissingDirectory(dir); err != nil {
		return "", err
	}
	return dir, nil
}

const (
	zizmorBuildPrefix = "repoaudit-zizmor."
	// zizmorBuildsLock is held while one run sweeps and makes its tree, so a
	// sweep never sees a tree that exists but isn't locked yet.
	zizmorBuildsLock = "zizmor-builds.lock"
	// zizmorTreeLock is held for a whole run, so another run's sweep leaves
	// the tree alone until the process that made it is gone.
	zizmorTreeLock = "lock"
	// zizmorLocklessAge is how old a tree with no lock must be before a sweep
	// removes it. Such trees come from a run killed between making the tree
	// and locking it, or from a repoaudit that predates the locks and may
	// still be running in another checkout.
	zizmorLocklessAge = 24 * time.Hour
)

// zizmorBuild is one run's build tree under the cache directory, and the
// Cargo home that every run shares. warnings name the trees the sweep left
// because it couldn't judge them safely.
type zizmorBuild struct {
	parent, dir, cargoHome string
	lock                   *os.File
	warnings               []string
}

// remove deletes the tree, then lets go of its lock.
func (b zizmorBuild) remove() error {
	err := os.RemoveAll(b.parent)
	if b.lock != nil {
		err = errors.Join(err, b.lock.Close())
	}
	return err
}

// sweepZizmorBuilds removes the trees that runs killed before their cleanup
// left behind: those whose lock is free, and old ones with no lock. It skips
// anything that isn't a directory this user owns with the tree prefix, and it
// works through cache, so it never follows a symlink out of the cache
// directory. A tree whose lock isn't a plain file it can open is left alone,
// and the returned warnings name it.
func sweepZizmorBuilds(cache *os.Root) (warnings []string, err error) {
	dir, err := cache.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	if closeErr := dir.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, zizmorBuildPrefix) || entry.Type() != os.ModeDir {
			continue
		}
		info, err := cache.Lstat(name)
		if err != nil {
			return nil, err
		}
		if owner, ok := fileOwner(info); !info.IsDir() || !ok || owner != os.Getuid() {
			continue
		}
		problem, err := sweepZizmorBuild(cache, name, info.ModTime())
		if err != nil {
			return nil, err
		}
		if problem != "" {
			warnings = append(warnings, fmt.Sprintf("left %s in place: its lock %s, so there's no safe way to tell whether a run still uses it. Remove it once no run does", filepath.Join(cache.Name(), name), problem))
		}
	}
	return warnings, nil
}

// sweepZizmorBuild removes the tree when no run holds it. When the tree's
// lock can't be judged safely it leaves the tree and says why.
func sweepZizmorBuild(cache *os.Root, name string, made time.Time) (problem string, err error) {
	path := filepath.Join(name, zizmorTreeLock)
	info, err := cache.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if time.Since(made) < zizmorLocklessAge {
			return "", nil
		}
		return "", cache.RemoveAll(name)
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("isn't a plain file (%s)", info.Mode().Type()), nil
	}
	lock, err := cache.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Sprintf("can't be opened (%v)", err), nil
	}
	defer lock.Close()
	switch err := flock(lock, false); {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return "", nil
	case err != nil:
		return "", err
	}
	return "", cache.RemoveAll(name)
}

// flock takes an exclusive lock on f, waiting for it or not.
func flock(f *os.File, wait bool) error {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func newZizmorBuildDir(cacheDir string) (zizmorBuild, error) {
	build, err := createZizmorBuildDir(cacheDir)
	if err == nil {
		err = refuseOtherUserWritableCargoPaths(build.dir)
		if err != nil {
			err = errors.Join(err, build.remove())
		}
	}
	if err != nil {
		return zizmorBuild{}, err
	}
	return build, nil
}

func createZizmorBuildDir(cacheDir string) (b zizmorBuild, err error) {
	if err = checkPrivateDirectory(cacheDir); err != nil {
		return zizmorBuild{}, err
	}
	// Nothing is locked, swept or made here until the directories above
	// pass. newZizmorBuildDir walks again from the new tree once it exists.
	if err = refuseOtherUserWritableCargoPaths(cacheDir); err != nil {
		return zizmorBuild{}, err
	}
	cache, err := os.OpenRoot(cacheDir)
	if err != nil {
		return zizmorBuild{}, err
	}
	defer cache.Close()
	builds, err := cache.OpenFile(zizmorBuildsLock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return zizmorBuild{}, err
	}
	// Closing the file releases the lock.
	defer builds.Close()
	if err = flock(builds, true); err != nil {
		return zizmorBuild{}, err
	}
	if b.warnings, err = sweepZizmorBuilds(cache); err != nil {
		return zizmorBuild{}, err
	}
	b.parent, err = os.MkdirTemp(cacheDir, zizmorBuildPrefix)
	if err != nil {
		return zizmorBuild{}, err
	}
	b.lock, err = cache.OpenFile(filepath.Join(filepath.Base(b.parent), zizmorTreeLock), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err == nil {
		err = flock(b.lock, false)
	}
	if err != nil {
		return zizmorBuild{}, errors.Join(err, b.remove())
	}
	b.dir, err = os.MkdirTemp(b.parent, "build.")
	if err == nil {
		err = os.Mkdir(filepath.Join(b.dir, "tmp"), 0o700)
	}
	if err == nil {
		b.cargoHome = filepath.Join(cacheDir, "zizmor-cargo-home")
		err = prepareCargoHome(b.cargoHome)
	}
	if err != nil {
		return zizmorBuild{}, errors.Join(err, b.remove())
	}
	return b, nil
}

// preparePrivateDirectory creates path if it's missing and then checks it.
func preparePrivateDirectory(path string) error {
	if err := createMissingDirectory(path); err != nil {
		return err
	}
	return checkPrivateDirectory(path)
}

// prepareCargoHome creates the shared Cargo home if it's missing and then
// checks it and the configuration Cargo reads from it.
func prepareCargoHome(path string) error {
	if err := createMissingDirectory(path); err != nil {
		return err
	}
	return refuseOtherUserWritableCargoHome(path)
}

// refuseOtherUserWritableCargoHome refuses the Cargo home unless it's a
// private directory, and checks config.toml and config in it as the .cargo
// files above the build are checked. Cargo prefers config when both exist.
// The directory may be 0755, so another user could reach a file in it.
func refuseOtherUserWritableCargoHome(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("the zizmor Cargo home %q isn't an absolute path", path)
	}
	if err := checkPrivateDirectory(path); err != nil {
		return err
	}
	return refuseOtherUserWritableFiles(path, cargoHomeConfigFiles)
}

// cargoSourceRisk is why a shared file in the Cargo home matters. Cargo
// builds the dependencies from the sources it once unpacked under
// registry/src, and never checks them against Cargo.lock again.
const cargoSourceRisk = "Cargo builds from the dependency sources it keeps in its home without checking them again, so another user who can write here could change what the zizmor build runs. Remove the Cargo home, under a umask such as 022, to have Cargo fetch them again"

// cargoDirectoryLinkRisk is why a link to a directory in the Cargo home is
// refused rather than followed.
const cargoDirectoryLinkRisk = "Cargo makes no links to directories in its home, and this check doesn't walk the tree behind one, so it can't vouch for the sources Cargo would build from there. Remove the Cargo home, under a umask such as 022, to have Cargo fetch them again"

// refuseOtherUserWritableCargoSources refuses the Cargo home if anything in
// it, such as an unpacked crate under registry/src, can be written by anyone
// besides you and root, going by owner, mode and access control list. A link
// to a file gets the lookup check on its target and the directories above
// it. A link to a directory is refused, since the walk doesn't follow it.
func refuseOtherUserWritableCargoSources(cargoHome string) error {
	var entries []string
	err := filepath.WalkDir(cargoHome, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return refuseCargoHomeLink(path)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		owner, ok := fileOwner(info)
		if !ok {
			return unsafeCacheError{path, "has an owner this system can't report", cargoSourceRisk}
		}
		if problem := otherWriters(info, owner); problem != "" {
			return unsafeCacheError{path, problem, cargoSourceRisk}
		}
		entries = append(entries, path)
		return nil
	})
	if err != nil {
		return err
	}
	// The lists are read in one pass after the walk, since on macOS that
	// takes a process for each batch of paths.
	path, problem, err := firstACLProblem(entries)
	if err != nil {
		return err
	}
	if problem != "" {
		return unsafeCacheError{path, problem, cargoSourceRisk}
	}
	return nil
}

// refuseCargoHomeLink checks a link the Cargo home walk reaches.
func refuseCargoHomeLink(path string) error {
	if target, err := os.Stat(path); err == nil && target.IsDir() {
		return unsafeCacheError{path, "is a link to a directory", cargoDirectoryLinkRisk}
	}
	return refuseOtherUserWritableLookup(path, cargoSourceRisk)
}

func createMissingDirectory(path string) error {
	if _, err := os.Lstat(path); err != nil {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("couldn't create %s for the zizmor build: %w. Set %s to a directory that only you can write", path, err, zizmorCacheEnv)
		}
	}
	return nil
}

// checkPrivateDirectory refuses path unless it's a directory, not a link,
// that you own and nobody else can write. It never creates path, so a missing
// ZIZMOR_CACHE_DIR is refused.
func checkPrivateDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("%s does not exist. %s must name a directory that only you can write. Create it with mkdir -m 700", path, zizmorCacheEnv)
	} else if err != nil {
		return err
	}
	owner, ok := fileOwner(info)
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return unsafeCacheError{path, "is a symbolic link", "Cargo builds under the link's target, so checking the directories above the link wouldn't cover the ones Cargo reads"}
	case !info.IsDir():
		return unsafeCacheError{path, "is not a directory", "The zizmor build needs a private directory here"}
	case !ok || owner != os.Getuid():
		return unsafeCacheError{path, "is not owned by you", cargoDirectoryRisk}
	}
	problem, err := otherWritersOf(path, info, owner)
	if err != nil {
		return err
	}
	if problem != "" {
		return unsafeCacheError{path, problem, cargoDirectoryRisk}
	}
	return nil
}

// otherWritersOf says who besides the current user and root can write path,
// going by its owner, its mode and its access control list, or returns ""
// when nobody else can.
func otherWritersOf(path string, info os.FileInfo, owner int) (string, error) {
	if problem := otherWriters(info, owner); problem != "" {
		return problem, nil
	}
	return aclProblem(path)
}

// otherWriters says who besides the current user and root can write a path
// with this mode and owner, or returns "" when nobody else can. An owner who
// is neither can chmod the path whenever they like, so they count whatever
// the mode.
func otherWriters(info os.FileInfo, owner int) string {
	mode := info.Mode().Perm()
	var who []string
	if mode&0o020 != 0 {
		who = append(who, "its group")
	}
	if mode&0o002 != 0 {
		who = append(who, "other users")
	}
	switch {
	case len(who) > 0:
		return fmt.Sprintf("is writable by %s (mode %04o)", strings.Join(who, " and "), mode)
	case owner != os.Getuid() && owner != 0:
		return fmt.Sprintf("is owned by user %d, who is neither you nor root and can change its mode at any time", owner)
	default:
		return ""
	}
}

// refuseOtherUserWritableCargoPaths checks every directory that looking up
// buildDir passes through, and the Cargo configuration in each. Cargo walks
// up from the real path of its working directory, and whoever can write a
// directory that holds a symlink on the way there can repoint the link at a
// tree of their own, so both count.
func refuseOtherUserWritableCargoPaths(buildDir string) error {
	dir, err := filepath.Abs(buildDir)
	if err != nil {
		return err
	}
	dirs, err := lookupPath(dir)
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		if err := refuseOtherUserWritable(dir, cargoDirectoryRisk); err != nil {
			return err
		}
		if err := refuseOtherUserWritableCargoConfig(dir); err != nil {
			return err
		}
	}
	return nil
}

// cargoConfigFile is a path, relative to a directory Cargo searches, that
// Cargo can read configuration from, and why another writer there matters.
type cargoConfigFile struct{ name, risk string }

var (
	// cargoConfigFiles are what Cargo looks for in the build directory and in
	// every directory above it.
	cargoConfigFiles = []cargoConfigFile{
		{cargoConfigDir, cargoConfigDirRisk},
		{filepath.Join(cargoConfigDir, "config.toml"), cargoConfigRisk},
		{filepath.Join(cargoConfigDir, "config"), cargoConfigRisk},
	}
	// cargoHomeConfigFiles are what Cargo looks for in CARGO_HOME itself.
	cargoHomeConfigFiles = []cargoConfigFile{
		{"config.toml", cargoConfigRisk},
		{"config", cargoConfigRisk},
	}
)

// refuseOtherUserWritableCargoConfig checks the .cargo directory in dir and
// the configuration files in it, with every directory their lookups pass
// through, so a .cargo that's a link counts the directories above its target.
func refuseOtherUserWritableCargoConfig(dir string) error {
	return refuseOtherUserWritableFiles(dir, cargoConfigFiles)
}

// refuseOtherUserWritableFiles checks each of files that exists in dir, with
// every directory its lookup passes through.
func refuseOtherUserWritableFiles(dir string, files []cargoConfigFile) error {
	for _, c := range files {
		path := filepath.Join(dir, c.name)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		} else if err != nil {
			return err
		}
		if err := refuseOtherUserWritableLookup(path, c.risk); err != nil {
			return err
		}
	}
	return nil
}

// refuseOtherUserWritableLookup checks path and every directory that looking
// it up passes through.
func refuseOtherUserWritableLookup(path, risk string) error {
	found, err := lookupPath(path)
	if err != nil {
		return err
	}
	for i, p := range found {
		r := cargoDirectoryRisk
		if i == 0 {
			r = risk
		}
		if err := refuseOtherUserWritable(p, r); err != nil {
			return err
		}
	}
	return nil
}

// maxPathLinks bounds the symlinks one lookup follows, as the kernel does.
const maxPathLinks = 255

// keepLookupDir says whether lookupPath keeps a directory, and keeps every
// one except in this package's tests. TestMain replaces it so that lookupPath
// leaves out the directories above the private root that holds every
// fixture. Those are the host's temp directory and its parents, such as a
// 1777 /tmp that the checks rightly refuse, and they'd otherwise decide
// whether the tests pass. Nothing outside the tests replaces it, and as a
// func rather than a string, -ldflags -X can't either, so a real cache path
// is always checked all the way up to /.
var keepLookupDir = func(string) bool { return true }

// lookupPath follows the absolute path one name at a time, the way the
// kernel does, splicing in each symlink's target. It returns the real path of
// every directory the lookup passes through and of what path names, each
// once, deepest first. That covers the directories on the path as written,
// those on the real path, and those holding a link that another link's
// target passes through.
func lookupPath(path string) ([]string, error) {
	found := []string{"/"}
	dest, rest, links := "/", path, 0
	for {
		rest = strings.TrimLeft(rest, "/")
		if rest == "" {
			break
		}
		var name string
		name, rest, _ = strings.Cut(rest, "/")
		switch name {
		case ".":
			continue
		case "..":
			dest = filepath.Dir(dest)
			continue
		}
		next := filepath.Join(dest, name)
		info, err := os.Lstat(next)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			dest = next
			found = append(found, next)
			continue
		}
		if links++; links > maxPathLinks {
			return nil, fmt.Errorf("%s: too many symbolic links", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return nil, err
		}
		if filepath.IsAbs(target) {
			dest = "/"
		}
		rest = target + "/" + rest
	}
	slices.Reverse(found)
	seen := map[string]bool{}
	return slices.DeleteFunc(found, func(p string) bool {
		dup := seen[p]
		seen[p] = true
		return dup || !keepLookupDir(p)
	}), nil
}

func refuseOtherUserWritable(path, risk string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	owner, ok := fileOwner(info)
	if !ok {
		return unsafeCacheError{path, "has an owner this system can't report", risk}
	}
	problem, err := otherWritersOf(path, info, owner)
	if err != nil {
		return err
	}
	if problem != "" {
		return unsafeCacheError{path, problem, risk}
	}
	return nil
}

func fileOwner(info os.FileInfo) (int, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(stat.Uid), true
}

func zizmorCargoCommand(buildDir, cargoHome string, environment []string) *exec.Cmd {
	build := exec.Command("cargo", "install", "--locked", "--no-track", "--bin", "zizmor", "--path", ".", "--root", ".")
	if build.Err == nil {
		build.Err = execpath.Pin(build)
	}
	build.Dir = buildDir
	build.Env = zizmorBuildEnv(buildDir, cargoHome, environment)
	return build
}

// zizmorBuildKeep names the variables the zizmor build keeps from the caller.
// The build refuses directories, Cargo configs and cache entries that other
// local users can write. It trusts the caller's environment, including PATH,
// the caller's Rust toolchain and the Cargo config files the caller owns.
// Build scripts can read even the network settings. The key hashes every
// retained name and value from the same environment the build will use.
var zizmorBuildKeep = []string{
	"PATH", "HOME", "RUSTUP_HOME", "RUSTUP_DIST_SERVER", "RUSTUP_UPDATE_ROOT",
	"CARGO_NET_OFFLINE", "CARGO_NET_RETRY",
	"CARGO_HTTP_CAINFO", "CARGO_HTTP_TIMEOUT", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

// zizmorBuildEnv shares the checked Cargo home across runs. Cargo's target
// and build directories and TMPDIR for rustc and Cargo are private to this run.
func zizmorBuildEnv(buildDir, cargoHome string, environment []string) []string {
	env := slices.DeleteFunc(slices.Clone(environment), func(value string) bool {
		key, _, _ := strings.Cut(value, "=")
		return !slices.Contains(zizmorBuildKeep, key)
	})
	slices.Sort(env)
	target := filepath.Join(buildDir, "target")
	return append(env, "CARGO_HOME="+cargoHome, "CARGO_TARGET_DIR="+target,
		"CARGO_BUILD_BUILD_DIR="+target, "TMPDIR="+filepath.Join(buildDir, "tmp"))
}

func (a auditSystem) copyZizmorBuildFiles() error {
	repo, err := os.OpenRoot(a.root)
	if err != nil {
		return err
	}
	defer repo.Close()
	private, err := os.OpenRoot(a.temp)
	if err != nil {
		return err
	}
	defer private.Close()
	for _, name := range []string{"Cargo.lock", "rust-toolchain.toml"} {
		data, err := repo.ReadFile("ci/zizmor/" + name)
		if err != nil {
			return err
		}
		if err := private.WriteFile(name, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (a auditSystem) buildGoTool(tool, pkg string) (string, error) {
	repo, err := os.OpenRoot(a.root)
	if err != nil {
		return "", err
	}
	defer repo.Close()
	version, err := repo.ReadFile(".go-release-version")
	if err != nil {
		return "", err
	}
	binary := filepath.Join(a.temp, tool)
	buildArgs, err := (execpath.GoBuild{
		Output: binary, Package: pkg, ReadOnly: true,
	}).Args()
	if err != nil {
		return "", fmt.Errorf("couldn't build %s: %w", tool, err)
	}
	// #nosec G204 -- GoBuild.Args validates the pinned scanner package and yields an absolute output path. Pin checks the selected Go path is an absolute regular file.
	build := exec.CommandContext(context.Background(), "go", buildArgs...)
	if err := execpath.Pin(build); err != nil {
		return "", fmt.Errorf("couldn't build %s: %w", tool, err)
	}
	build.Dir = filepath.Join(a.root, "ci", tool)
	build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOTOOLCHAIN=go"+strings.TrimSpace(string(version)))
	if tool == gosecAudit {
		if err := gosecbuild.Prepare(build, a.temp); err != nil {
			return "", fmt.Errorf("prepare gosec: %w", err)
		}
	}
	if code, err := a.command(build); code != 0 || err != nil {
		return "", fmt.Errorf("couldn't build %s: exit %d: %v", tool, code, err)
	}
	return binary, nil
}

func (a auditSystem) openCache() (*os.Root, error) {
	if override := os.Getenv("TOOLS_BIN"); override != "" {
		if !filepath.IsAbs(override) {
			override = filepath.Join(a.root, override)
		}
		return openCacheOverride(override)
	}
	repo, err := os.OpenRoot(a.root)
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	const cachePath = ".tools/bin"
	if err := repo.MkdirAll(cachePath, 0o750); err != nil {
		return nil, err
	}
	return repo.OpenRoot(cachePath)
}

// Preserve explicit cache paths outside the checkout, including paths whose
// parents still need creating. Anchor creation at the nearest existing parent.
func openCacheOverride(path string) (*os.Root, error) {
	for parent := path; ; parent = filepath.Dir(parent) {
		root, err := os.OpenRoot(parent)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) || parent == filepath.Dir(parent) {
				return nil, err
			}
			continue
		}
		defer root.Close()
		relative, err := filepath.Rel(parent, path)
		if err != nil {
			return nil, err
		}
		if relative == "." {
			return root.OpenRoot(".")
		}
		if err := root.MkdirAll(relative, 0o750); err != nil {
			return nil, err
		}
		return root.OpenRoot(relative)
	}
}

func (a auditSystem) verifiedArchive(pin auditArchive, cache *os.Root) ([]byte, error) {
	cached, err := cache.Open(pin.filename)
	if err == nil {
		defer cached.Close()
		payload, readErr := readArchive(cached)
		if readErr != nil {
			return nil, readErr
		}
		return payload, pin.verify(pin.filename, payload)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	payload, err := a.downloadArchive(pin.url)
	if err != nil {
		return nil, fmt.Errorf("couldn't download %s: %w", pin.filename, err)
	}
	if err := pin.verify(pin.filename, payload); err != nil {
		return nil, err
	}
	return payload, saveArchive(cache, pin.filename, payload)
}

func (p auditArchive) verify(name string, payload []byte) error {
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	if digest != p.sha {
		return fmt.Errorf("%s has checksum %s, want %s", name, digest, p.sha)
	}
	return nil
}

func saveArchive(cache *os.Root, name string, data []byte) error {
	staged := ".audit-download." + rand.Text()
	file, err := cache.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	if err = errors.Join(writeErr, file.Close()); err == nil {
		err = cache.Rename(staged, name)
	}
	if err != nil {
		return errors.Join(err, cache.Remove(staged))
	}
	return nil
}

const (
	pinnedDownloads = "ci/pinned-downloads.txt"
	terraformCLI    = "terraform"
	tofuCLI         = "tofu"
)

var cliPlatforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"}

type cliPin struct {
	name, version string
	sha256        map[string]string
}

func (c cliPin) filename(platform string) string {
	return fmt.Sprintf("%s_%s_%s.zip", c.name, c.version, platform)
}

func (c cliPin) url(platform string) string {
	if c.name == tofuCLI {
		return fmt.Sprintf("https://github.com/opentofu/opentofu/releases/download/v%s/%s", c.version, c.filename(platform))
	}
	return fmt.Sprintf("https://releases.hashicorp.com/terraform/%s/%s", c.version, c.filename(platform))
}

func readCLIPins(raw []byte) (map[string]cliPin, error) {
	pins := map[string]cliPin{}
	for n, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0 || strings.HasPrefix(fields[0], "#"):
			continue
		case len(fields) >= 2 && (fields[0] == terraformCLI || fields[0] == tofuCLI) && !cliPatchVersion.MatchString(fields[1]):
			return nil, fmt.Errorf("%s:%d: invalid %s version %q, want major.minor.patch", pinnedDownloads, n+1, fields[0], fields[1])
		case len(fields) == 4 && fields[2] == "released":
			if _, err := time.Parse(time.RFC3339, fields[3]); err != nil {
				return nil, fmt.Errorf("%s:%d: %w", pinnedDownloads, n+1, err)
			}
			continue
		case len(fields) != 4 || !sha256Hex.MatchString(fields[3]):
			return nil, fmt.Errorf("%s:%d isn't 'tool version platform sha256'", pinnedDownloads, n+1)
		}
		key := fields[0] + " " + fields[1]
		pin, ok := pins[key]
		if !ok {
			pin = cliPin{name: fields[0], version: fields[1], sha256: map[string]string{}}
		}
		if pin.sha256[fields[2]] != "" {
			return nil, fmt.Errorf("%s:%d pins %s %s for %s twice", pinnedDownloads, n+1, fields[0], fields[1], fields[2])
		}
		pin.sha256[fields[2]] = fields[3]
		pins[key] = pin
	}
	return pins, nil
}

var (
	sha256Hex       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	cliPatchVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
)

func (a auditSystem) installCLI(args []string) (int, error) {
	if len(args) != 2 || (args[0] != terraformCLI && args[0] != tofuCLI) {
		return 2, errors.New("usage: repoaudit install-cli terraform|tofu VERSION")
	}
	repo, err := os.OpenRoot(a.root)
	if err != nil {
		return 1, err
	}
	defer repo.Close()
	raw, err := repo.ReadFile(pinnedDownloads)
	if err != nil {
		return 1, err
	}
	pins, err := readCLIPins(raw)
	if err != nil {
		return 1, err
	}
	pin, ok := pins[args[0]+" "+args[1]]
	platform := runtime.GOOS + "_" + runtime.GOARCH
	if !ok || pin.sha256[platform] == "" {
		return 1, fmt.Errorf("%s has no checksum for %s %s on %s. Pin it with make cli-pin, as TESTING.md says", pinnedDownloads, args[0], args[1], platform)
	}
	dir := filepath.Join(".tools", "cli", pin.name+"-"+pin.version)
	cache, err := a.openCache()
	if err != nil {
		return 1, err
	}
	defer cache.Close()
	archive, err := a.verifiedArchive(auditArchive{url: pin.url(platform), filename: pin.filename(platform), sha: pin.sha256[platform]}, cache)
	if err != nil {
		return 1, errors.Join(err, cache.Remove(pin.filename(platform)))
	}
	if err = repo.MkdirAll(dir, 0o750); err != nil {
		return 1, err
	}
	target, err := repo.OpenRoot(dir)
	if err != nil {
		return 1, err
	}
	defer target.Close()
	if err := unpackBinary(archive, pin.name, target); err != nil {
		return 1, fmt.Errorf("%s: %w", pin.filename(platform), err)
	}
	fmt.Fprintf(a.stderr, "%s %s for %s, SHA-256 %s\n", pin.name, pin.version, platform, pin.sha256[platform])
	fmt.Fprintln(a.stdout, filepath.Join(a.root, dir))
	return 0, nil
}

func unpackBinary(archive []byte, name string, dir *os.Root) error {
	r, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return err
	}
	i := slices.IndexFunc(r.File, func(f *zip.File) bool { return f.Name == name })
	if i < 0 {
		return fmt.Errorf("no %s in the archive", name)
	}
	uncompressedSize := r.File[i].UncompressedSize64
	if uncompressedSize > math.MaxInt64 {
		return fmt.Errorf("%s in the archive is too large to extract", name)
	}
	size := int64(uncompressedSize)
	src, err := r.File[i].Open()
	if err != nil {
		return err
	}
	staged := ".audit-unpack." + rand.Text()
	dst, err := dir.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o750)
	if err != nil {
		return errors.Join(err, src.Close())
	}
	n, copyErr := io.Copy(dst, src)
	if copyErr == nil && n != size {
		copyErr = fmt.Errorf("%s is %d bytes, not %d", name, n, size)
	}
	if err := errors.Join(copyErr, src.Close(), dst.Close()); err != nil {
		return errors.Join(err, dir.Remove(staged))
	}
	if err := dir.Rename(staged, name); err != nil {
		return errors.Join(err, dir.Remove(staged))
	}
	return nil
}
