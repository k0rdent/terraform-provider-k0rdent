package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	os.Exit(runUnderTestRoot(m))
}

func TestCacheAcceptsOnlyThePinnedDownload(t *testing.T) {
	const content = "pinned archive fixture"
	pin := auditArchive{
		url: "https://unused.invalid/fixture.tar.gz", filename: "fixture.tar.gz",
		sha: fmt.Sprintf("%x", sha256.Sum256([]byte(content))),
	}
	var attempts atomic.Int32
	sys := auditSystem{root: t.TempDir(), temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard}
	sys.archiveClient = archiveFixture(t, pin.url, func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if _, err := io.WriteString(w, os.Getenv("REPOAUDIT_ARCHIVE_FIXTURE")); err != nil {
			t.Error(err)
		}
	})

	t.Run("changed download", func(t *testing.T) {
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", "different fixture")
		cache := fixtureToolCache(t, sys, t.TempDir())
		_, err := sys.verifiedArchive(pin, cache)
		if err == nil || !strings.Contains(err.Error(), "has checksum") {
			t.Fatalf("expected a checksum refusal, got %v", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Errorf("requests after a transient failure = %d, want 2", got)
		}
		if _, err := cache.Stat(pin.filename); !os.IsNotExist(err) {
			t.Fatalf("changed download created its cache entry: %v", err)
		}
	})
	t.Run("verified download", func(t *testing.T) {
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", content)
		cache := fixtureToolCache(t, sys, filepath.Join(t.TempDir(), "cache"))
		download, err := sys.verifiedArchive(pin, cache)
		if err != nil || string(download) != content {
			t.Fatalf("verified download was refused: %q, %v", download, err)
		}
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", "this must not be fetched")
		cached, err := sys.verifiedArchive(pin, cache)
		if err != nil || string(cached) != content {
			t.Fatalf("verified cache wasn't reused: %q, %v", cached, err)
		}
	})
}

type archiveTransport func(*http.Request) (*http.Response, error)

func (f archiveTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func archiveFixture(t *testing.T, wantURL string, handler http.HandlerFunc) *http.Client {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	local, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	transport := client.Transport
	client.Transport = archiveTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != wantURL {
			return nil, fmt.Errorf("requested %s %s, want GET %s", req.Method, req.URL, wantURL)
		}
		request := req.Clone(req.Context())
		request.URL.Host = local.Host
		request.Host = local.Host
		return transport.RoundTrip(request)
	})
	return client
}

func TestCacheRejectsArchiveOutsideItsDirectory(t *testing.T) {
	const content = "pinned archive outside the tool cache"
	pin := auditArchive{filename: "fixture.tar.gz", sha: fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
	outside := filepath.Join(t.TempDir(), pin.filename)
	if err := os.WriteFile(outside, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(directory, pin.filename)); err != nil {
		t.Fatal(err)
	}
	sys := auditSystem{root: t.TempDir(), temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard}
	cache := fixtureToolCache(t, sys, directory)
	if _, err := sys.verifiedArchive(pin, cache); err == nil {
		t.Fatal("a cache entry outside the tool cache directory was accepted")
	}
}

func TestToolCacheUsesDefaultAndExplicitLocations(t *testing.T) {
	sys := auditSystem{root: t.TempDir()}
	external := filepath.Join(t.TempDir(), "tool-cache")
	for _, tc := range []struct {
		name, override, want string
	}{
		{"default", "", filepath.Join(sys.root, ".tools", "bin")},
		{"relative", "tool-cache", filepath.Join(sys.root, "tool-cache")},
		{"absolute", external, external},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := fixtureToolCache(t, sys, tc.override)
			got, err := os.Stat(cache.Name())
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.Stat(tc.want)
			if err != nil || !os.SameFile(got, want) {
				t.Fatalf("tool cache is %q, want %q, stat error %v", cache.Name(), tc.want, err)
			}
		})
	}
}

func TestDefaultToolCacheStaysInTheRepository(t *testing.T) {
	t.Setenv("TOOLS_BIN", "")
	sys := auditSystem{root: t.TempDir()}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(sys.root, ".tools")); err != nil {
		t.Fatal(err)
	}
	if cache, err := sys.openCache(); err == nil {
		cache.Close()
		t.Fatal("the default cache resolved outside the repository")
	}
	if _, err := os.Stat(filepath.Join(outside, "bin")); !os.IsNotExist(err) {
		t.Fatalf("the escaping cache changed the outside directory: %v", err)
	}
}

func TestExplicitToolCacheCreatesMissingParents(t *testing.T) {
	owner := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(owner, alias); err != nil {
		t.Fatal(err)
	}

	cache := fixtureToolCache(t, auditSystem{root: t.TempDir()}, filepath.Join(alias, "new", "cache"))
	if err := cache.WriteFile("test", []byte("cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(owner, "new", "cache", "test")); err != nil {
		t.Fatal(err)
	}
}

func fixtureToolCache(t *testing.T, sys auditSystem, directory string) *os.Root {
	t.Helper()
	t.Setenv("TOOLS_BIN", directory)
	root, err := sys.openCache()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func TestZizmorBuildUsesPrivateCacheAndSharedCargoHome(t *testing.T) {
	cacheDir := privateCargoCache(t)
	first, err := createZizmorBuildDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	removeOnCleanup(t, first)
	parent, buildDir, cargoHome := first.parent, first.dir, first.cargoHome
	if filepath.Dir(buildDir) != parent || filepath.Dir(parent) != cacheDir || filepath.Dir(cargoHome) != cacheDir {
		t.Fatalf("unexpected Cargo paths: parent=%q build=%q home=%q cache=%q", parent, buildDir, cargoHome, cacheDir)
	}
	for name, dir := range map[string]string{"parent": parent, "build": buildDir, "Cargo home": cargoHome} {
		info, statErr := os.Stat(dir)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("%s directory mode is %04o, want 0700", name, got)
		}
	}
	marker := filepath.Join(cargoHome, "registry-cache")
	if writeErr := os.WriteFile(marker, []byte("reuse me"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	second, err := createZizmorBuildDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	removeOnCleanup(t, second)
	secondParent, secondHome := second.parent, second.cargoHome
	if secondHome != cargoHome || secondParent == parent {
		t.Fatalf("second build has parent=%q home=%q, want a new parent and the original home %q", secondParent, secondHome, cargoHome)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("reused Cargo home lost its cache: %v", err)
	}
	checkZizmorCargoEnvironment(t, buildDir, cargoHome)
}

func checkZizmorCargoEnvironment(t *testing.T, buildDir, cargoHome string) {
	t.Helper()
	userCargoHome := t.TempDir()
	cmd := zizmorCargoCommand(buildDir, cargoHome, []string{
		"CARGO_HOME=" + userCargoHome,
		"GH_TOKEN=secret",
		"GITHUB_TOKEN=secret",
		"ZIZMOR_GITHUB_TOKEN=secret",
		"RUSTUP_TOOLCHAIN=other",
		"RUSTUP_HOME=/private/rustup",
		"RUSTFLAGS=-C opt-level=0",
		"RUSTC=/private/rustc",
		"RUSTC_WRAPPER=/private/wrapper",
		"CARGO_PROFILE_RELEASE_LTO=false",
		"CC=/private/cc",
		"PATH=/private/bin",
	})
	if cmd.Dir != buildDir {
		t.Fatalf("Cargo directory is %q, want %q", cmd.Dir, buildDir)
	}
	environment := map[string]string{}
	for _, entry := range cmd.Env {
		key, value, _ := strings.Cut(entry, "=")
		environment[key] = value
	}
	if got := environment["CARGO_HOME"]; got != cargoHome || got == userCargoHome {
		t.Errorf("CARGO_HOME is %q, want shared private directory %q", got, cargoHome)
	}
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "ZIZMOR_GITHUB_TOKEN", "RUSTUP_TOOLCHAIN", "RUSTFLAGS", "RUSTC", "RUSTC_WRAPPER", "CARGO_PROFILE_RELEASE_LTO", "CC"} {
		if _, ok := environment[key]; ok {
			t.Errorf("Cargo environment still contains %s", key)
		}
	}
	for key, want := range map[string]string{"RUSTUP_HOME": "/private/rustup", "PATH": "/private/bin"} {
		if got := environment[key]; got != want {
			t.Errorf("%s is %q, want %q preserved", key, got, want)
		}
	}
}

func TestZizmorCargoCommandUsesPrivateTargetDir(t *testing.T) {
	build, err := newZizmorBuildDir(privateCargoCache(t))
	if err != nil {
		t.Fatal(err)
	}
	removeOnCleanup(t, build)
	tmp := filepath.Join(build.dir, "tmp")
	target := filepath.Join(build.dir, "target")
	for _, env := range [][]string{
		{
			"CARGO_TARGET_DIR=/outside/target", "CARGO_BUILD_BUILD_DIR=/outside/build",
			"TMPDIR=/outside", "TMPDIR=/another", "TMP=/outside", "TEMP=/outside",
		},
		nil,
	} {
		cmd := zizmorCargoCommand(build.dir, build.cargoHome, env)
		values := map[string][]string{}
		for _, entry := range cmd.Env {
			key, value, _ := strings.Cut(entry, "=")
			values[key] = append(values[key], value)
		}
		for key, want := range map[string][]string{
			"CARGO_TARGET_DIR": {target}, "CARGO_BUILD_BUILD_DIR": {target},
			"TMPDIR": {tmp}, "TMP": nil, "TEMP": nil,
		} {
			if !slices.Equal(values[key], want) {
				t.Errorf("with input %q, got %s values %q, want %q", env, key, values[key], want)
			}
		}
	}
	info, err := os.Lstat(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("%s has mode %v, want a private directory (0700)", tmp, info.Mode())
	}
}

func TestZizmorBuildRefusesOtherUserWritableCargoPaths(t *testing.T) {
	t.Run("group-writable ancestor", func(t *testing.T) {
		ancestor := filepath.Join(t.TempDir(), "ancestor")
		cacheDir := filepath.Join(ancestor, "cache")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(ancestor, 0o770); err != nil {
			t.Fatal(err)
		}
		assertZizmorBuildRefusal(t, cacheDir, ancestor)
	})
	for _, name := range []string{"config.toml", "config"} {
		t.Run("group-writable "+name, func(t *testing.T) {
			cacheDir := privateCargoCache(t)
			config := plantCargoConfig(t, cacheDir, name, 0o660)
			assertZizmorBuildRefusal(t, cacheDir, config)
		})
	}
	t.Run("foreign-owned config", func(t *testing.T) {
		if os.Getuid() != 0 {
			t.Skip("changing fixture ownership requires root")
		}
		cacheDir := privateCargoCache(t)
		config := plantCargoConfig(t, cacheDir, "config.toml", 0o600)
		if err := os.Chown(config, 1, -1); err != nil {
			t.Fatal(err)
		}
		assertZizmorBuildRefusal(t, cacheDir, config)
	})
}

// Cargo looks for config.toml and config in CARGO_HOME as well as in the
// .cargo directories above the build, and every run shares one Cargo home.
// Its directory may be 0755, so a file in it that others can write, or a link
// to a file another user owns, is a route into the build.
func TestZizmorBuildRefusesOtherUserWritableCargoHomeConfig(t *testing.T) {
	t.Run("shadowed config.toml", func(t *testing.T) {
		cacheDir := privateCargoCache(t)
		plantCargoHomeConfig(t, cacheDir, "config", 0o600)
		config := plantCargoHomeConfig(t, cacheDir, "config.toml", 0o660)
		_, err := newZizmorBuildDir(cacheDir)
		assertCacheRefusal(t, err, config+" is writable by its group", "Cargo reads this file")
	})
	for _, name := range []string{"config.toml", "config"} {
		t.Run("other-writable "+name, func(t *testing.T) {
			cacheDir := privateCargoCache(t)
			config := plantCargoHomeConfig(t, cacheDir, name, 0o666)
			_, err := newZizmorBuildDir(cacheDir)
			assertCacheRefusal(t, err, config+" is writable by its group and other users (mode 0666)", "")
		})
	}
	t.Run("link to a file another user owns", func(t *testing.T) {
		foreign := foreignOwnedFile(t)
		cacheDir := privateCargoCache(t)
		symlink(t, foreign, filepath.Join(mkdirs(t, cacheDir, "zizmor-cargo-home"), "config.toml"))
		_, err := newZizmorBuildDir(cacheDir)
		assertCacheRefusal(t, err, foreign+" is owned by user", "")
	})
}

// plantCargoHomeConfig writes name with mode in the Cargo home under cacheDir,
// whose directories are 0755, as Cargo makes them under umask 022.
func plantCargoHomeConfig(t *testing.T, cacheDir, name string, mode os.FileMode) string {
	t.Helper()
	home := mkdirs(t, cacheDir, "zizmor-cargo-home")
	path := filepath.Join(home, name)
	err := os.WriteFile(path, []byte("[build]\n"), mode)
	if err == nil {
		err = errors.Join(os.Chmod(path, mode), os.Chmod(home, 0o755))
	}
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// foreignOwnedFile finds a regular file owned by a user who is neither you nor
// root, since no test can give one away without root. It skips the test when
// the host has none a few levels into its system directories.
func foreignOwnedFile(t *testing.T) string {
	t.Helper()
	var found string
	for _, root := range []string{"/private/var", "/var", "/Library", "/usr", "/opt"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			switch {
			case found != "":
				return fs.SkipAll
			case err != nil || strings.Count(strings.TrimPrefix(p, root), "/") > 3:
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			case !d.Type().IsRegular():
				return nil
			}
			if info, err := d.Info(); err == nil {
				if owner, ok := fileOwner(info); ok && owner != 0 && owner != os.Getuid() {
					found = p
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found == "" {
		t.Skip("no file here is owned by a user who is neither you nor root")
	}
	return found
}

// An owner can chmod what they own, so a directory owned by anyone but you
// or root is as good as writable by them, whatever its mode says now.
func TestZizmorCacheRefusesAForeignOwnerWhateverTheMode(t *testing.T) {
	dir := t.TempDir()
	for _, mode := range []os.FileMode{0o555, 0o755, 0o500} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := otherWriters(info, os.Getuid()+1); !strings.Contains(got, fmt.Sprintf("user %d", os.Getuid()+1)) {
			t.Errorf("mode %04o owned by another user gave %q, want it refused naming the owner", mode, got)
		}
		if got := otherWriters(info, 0); got != "" {
			t.Errorf("mode %04o owned by root gave %q, want it accepted", mode, got)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

// Whoever can write a .cargo directory can add config.toml to it later.
func TestZizmorBuildRefusesAWritableCargoDirectory(t *testing.T) {
	t.Run("writable by its group", func(t *testing.T) {
		cacheDir := privateCargoCache(t)
		dir := mkdirs(t, cacheDir, ".cargo")
		if err := os.Chmod(dir, 0o770); err != nil {
			t.Fatal(err)
		}
		_, err := newZizmorBuildDir(cacheDir)
		assertCacheRefusal(t, err, dir+" is writable by its group (mode 0770)", "")
	})
	t.Run("a link under a writable directory", func(t *testing.T) {
		root := privateCargoCache(t)
		shared := mkdirs(t, root, "shared")
		cacheDir := mkdirs(t, root, "cache")
		symlink(t, mkdirs(t, shared, "cargo"), filepath.Join(cacheDir, ".cargo"))
		if err := os.Chmod(shared, 0o707); err != nil {
			t.Fatal(err)
		}
		_, err := newZizmorBuildDir(cacheDir)
		assertCacheRefusal(t, err, shared+" is writable by other users (mode 0707)", "")
	})
}

// An access control list can let another user write a directory whose mode
// bits look private.
func TestZizmorBuildRefusesAnAccessControlListThatLetsOthersWrite(t *testing.T) {
	root := privateCargoCache(t)
	ancestor := mkdirs(t, root, "ancestor")
	cacheDir := mkdirs(t, ancestor, "cache")
	grantWriteByACL(t, ancestor)
	_, err := newZizmorBuildDir(cacheDir)
	assertCacheRefusal(t, err, ancestor+" has an access control list that lets ", "")

	cacheDir = mkdirs(t, root, "own")
	grantWriteByACL(t, cacheDir)
	_, err = newZizmorBuildDir(cacheDir)
	assertCacheRefusal(t, err, cacheDir+" has an access control list that lets ", "")
}

func TestZizmorBuildSweepsOnlyTreesKilledRunsLeft(t *testing.T) {
	cacheDir := privateCargoCache(t)
	outside := t.TempDir()
	kept := filepath.Join(outside, "keep")
	if err := os.WriteFile(kept, []byte("not the cache's"), 0o600); err != nil {
		t.Fatal(err)
	}

	live := zizmorBuildFixture(t, cacheDir)
	killed, createErr := createZizmorBuildDir(cacheDir)
	if createErr != nil {
		t.Fatal(createErr)
	}
	if err := os.WriteFile(filepath.Join(killed.dir, "partial"), []byte("half built"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(killed.dir, "escape")); err != nil {
		t.Fatal(err)
	}
	// A killed run's lock goes when its process does, and its tree stays.
	if err := killed.lock.Close(); err != nil {
		t.Fatal(err)
	}

	lockless := func(name string, age time.Duration) string {
		dir := filepath.Join(cacheDir, name)
		if err := os.MkdirAll(filepath.Join(dir, "build.1"), 0o700); err != nil {
			t.Fatal(err)
		}
		then := time.Now().Add(-age)
		if err := os.Chtimes(dir, then, then); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	oldLockless := lockless("repoaudit-zizmor.111", 48*time.Hour)
	newLockless := lockless("repoaudit-zizmor.222", 0)
	other := lockless("not-ours", 48*time.Hour)
	link := filepath.Join(cacheDir, "repoaudit-zizmor.333")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	zizmorBuildFixture(t, cacheDir)

	for _, gone := range []string{killed.parent, oldLockless} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was left behind: %v", gone, err)
		}
	}
	for _, stays := range []string{live.dir, newLockless, other, link, kept, live.cargoHome} {
		if _, err := os.Lstat(stays); err != nil {
			t.Errorf("%s was removed: %v", stays, err)
		}
	}
}

// A tree whose lock isn't a plain file can't be judged safely, so the sweep
// leaves it, says so, and lets the run go on.
func TestZizmorBuildSweepSkipsATreeWithAStrangeLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, lock string)
	}{
		{"symlink out of the cache", func(t *testing.T, lock string) {
			outside := filepath.Join(t.TempDir(), "lock")
			if err := os.WriteFile(outside, []byte("not the cache's"), 0o600); err != nil {
				t.Fatal(err)
			}
			symlink(t, outside, lock)
			t.Cleanup(func() {
				if data, err := os.ReadFile(outside); err != nil || string(data) != "not the cache's" {
					t.Errorf("the file the lock points at changed: %q, %v", data, err)
				}
			})
		}},
		{"directory", func(t *testing.T, lock string) { mkdirs(t, lock, "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir := privateCargoCache(t)
			tree := mkdirs(t, cacheDir, "repoaudit-zizmor.555")
			tc.make(t, filepath.Join(tree, "lock"))
			for range 2 {
				build := zizmorBuildFixture(t, cacheDir)
				if !slices.ContainsFunc(build.warnings, func(w string) bool { return strings.Contains(w, tree) }) {
					t.Errorf("warnings %q don't name %s", build.warnings, tree)
				}
				if _, err := os.Lstat(filepath.Join(tree, "lock")); err != nil {
					t.Errorf("%s was touched: %v", tree, err)
				}
			}
		})
	}
}

func zizmorBuildFixture(t *testing.T, cacheDir string) zizmorBuild {
	t.Helper()
	build, err := createZizmorBuildDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	removeOnCleanup(t, build)
	return build
}

func removeOnCleanup(t *testing.T, build zizmorBuild) {
	t.Helper()
	t.Cleanup(func() {
		if err := build.remove(); err != nil {
			t.Error(err)
		}
	})
}

// Nothing is locked, swept or made in a cache directory until its parents
// pass, so a refused cache is left exactly as it was found.
func TestZizmorBuildRefusesAWritableParentBeforeTouchingTheCache(t *testing.T) {
	parent := mkdirs(t, privateCargoCache(t), "parent")
	cacheDir := mkdirs(t, parent, "cache")
	stale := mkdirs(t, cacheDir, zizmorBuildPrefix+"stale")
	old := time.Now().Add(-2 * zizmorLocklessAge)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o770); err != nil {
		t.Fatal(err)
	}
	_, err := newZizmorBuildDir(cacheDir)
	assertCacheRefusal(t, err, parent+" is writable by its group (mode 0770)", "")
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{filepath.Base(stale)}; !slices.Equal(names, want) {
		t.Fatalf("refused cache holds %q, want only the untouched %q", names, want)
	}
}

func TestZizmorCacheAllowsOthersToRead(t *testing.T) {
	cacheDir := t.TempDir()
	if err := os.Chmod(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	build, err := createZizmorBuildDir(cacheDir)
	if err != nil {
		t.Fatalf("a current-user cache that others can only read was refused: %v", err)
	}
	removeOnCleanup(t, build)
}

func TestZizmorCacheRefusesWorldWritableDirectory(t *testing.T) {
	cacheDir := t.TempDir()
	if err := os.Chmod(cacheDir, 0o777); err != nil {
		t.Fatal(err)
	}
	assertZizmorBuildRefusal(t, cacheDir, cacheDir)
}

func TestZizmorCacheMustBeOwnedByCurrentUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("changing fixture ownership requires root")
	}
	cacheDir := privateCargoCache(t)
	if err := os.Chown(cacheDir, 1, -1); err != nil {
		t.Fatal(err)
	}
	assertZizmorBuildRefusal(t, cacheDir, cacheDir)
}

func TestZizmorCacheRefusalNamesTheDirectoryAndTheCheck(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        os.FileMode
		ancestor    bool
		want, never string
	}{
		{"group-writable cache", 0o770, false, "is writable by its group (mode 0770)", "other users"},
		{"other-writable cache", 0o707, false, "is writable by other users (mode 0707)", "its group"},
		{"group- and other-writable cache", 0o777, false, "is writable by its group and other users (mode 0777)", ""},
		{"group-writable ancestor", 0o770, true, "is writable by its group (mode 0770)", "other users"},
		{"other-writable ancestor", 0o707, true, "is writable by other users (mode 0707)", "its group"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir := privateCargoCache(t)
			bad := cacheDir
			if tc.ancestor {
				cacheDir = filepath.Join(bad, "cache")
				if err := os.Mkdir(cacheDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(bad, tc.mode); err != nil {
				t.Fatal(err)
			}
			_, err := newZizmorBuildDir(cacheDir)
			assertCacheRefusal(t, err, bad+" "+tc.want, tc.never)
		})
	}
	t.Run("group-writable Cargo configuration", func(t *testing.T) {
		cacheDir := privateCargoCache(t)
		config := plantCargoConfig(t, cacheDir, "config.toml", 0o660)
		_, err := newZizmorBuildDir(cacheDir)
		assertCacheRefusal(t, err, config+" is writable by its group (mode 0660)", "other users")
	})
}

func TestZizmorCacheChecksTheParentsCargoReallyReads(t *testing.T) {
	root := privateCargoCache(t)
	shared := filepath.Join(root, "shared")
	target := filepath.Join(shared, "target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o770); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(link, "cache")
	if err := os.Mkdir(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := newZizmorBuildDir(cacheDir)
	assertCacheRefusal(t, err, shared+" is writable by its group (mode 0770)", "")

	_, err = newZizmorBuildDir(link)
	assertCacheRefusal(t, err, link+" is a symbolic link", "")
}

// Whoever can write the directory that holds a symlink can point it at a
// tree of their own, so the directories above every link count too.
func TestZizmorCacheChecksTheDirectoriesAboveALink(t *testing.T) {
	root := privateCargoCache(t)
	mine := mkdirs(t, root, "mine")
	shared := mkdirs(t, root, "shared")
	link := symlink(t, mine, filepath.Join(shared, "link"))
	cacheDir := mkdirs(t, link, "cache")
	if err := os.Chmod(shared, 0o775); err != nil {
		t.Fatal(err)
	}
	_, err := newZizmorBuildDir(cacheDir)
	assertCacheRefusal(t, err, shared+" is writable by its group (mode 0775)", "")
}

// A link whose target passes through another link puts a directory on
// neither the path as written nor the real path: the one holding the second
// link.
func TestZizmorCacheChecksTheDirectoryHoldingALinkInALinkTarget(t *testing.T) {
	root := privateCargoCache(t)
	target := mkdirs(t, root, "real")
	shared := mkdirs(t, root, "shared")
	symlink(t, target, filepath.Join(shared, "inner"))
	outer := symlink(t, "../shared/inner", filepath.Join(mkdirs(t, root, "mine"), "outer"))
	cacheDir := mkdirs(t, outer, "cache")
	if err := os.Chmod(shared, 0o707); err != nil {
		t.Fatal(err)
	}
	_, err := newZizmorBuildDir(cacheDir)
	assertCacheRefusal(t, err, shared+" is writable by other users (mode 0707)", "")
}

func TestZizmorCacheAcceptsALinkUnderPrivateDirectories(t *testing.T) {
	root := privateCargoCache(t)
	link := symlink(t, mkdirs(t, root, "real"), filepath.Join(mkdirs(t, root, "mine"), "link"))
	build, err := newZizmorBuildDir(mkdirs(t, link, "cache"))
	var refusal unsafeCacheError
	if errors.As(err, &refusal) && strings.HasPrefix(refusal.path, root) {
		t.Fatalf("a link between private directories was refused: %v", err)
	}
	if err == nil {
		removeOnCleanup(t, build)
	}
}

func TestZizmorCacheThatIsAFileSaysSoAndNamesTheSetting(t *testing.T) {
	root := privateCargoCache(t)
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("cache directory", func(t *testing.T) {
		_, err := newZizmorBuildDir(file)
		assertNotADirectory(t, err, file)
	})
	t.Run("Cargo home", func(t *testing.T) {
		cacheDir := mkdirs(t, root, "cache")
		home := filepath.Join(cacheDir, "zizmor-cargo-home")
		if err := os.WriteFile(home, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := newZizmorBuildDir(cacheDir)
		assertNotADirectory(t, err, home)
	})
	t.Run("setting under a file", func(t *testing.T) {
		t.Setenv("ZIZMOR_CACHE_DIR", filepath.Join(file, "cache"))
		cacheDir, err := zizmorCacheDir()
		if err == nil {
			_, err = newZizmorBuildDir(cacheDir)
		}
		if err == nil || !strings.Contains(err.Error(), filepath.Join(file, "cache")+" does not exist") || !strings.Contains(err.Error(), "ZIZMOR_CACHE_DIR") {
			t.Fatalf("setting under a file gave %v, want it to name the path and the setting", err)
		}
	})
}

func assertNotADirectory(t *testing.T, err error, path string) {
	t.Helper()
	if err == nil {
		t.Fatalf("a file at %s was accepted as a directory", path)
	}
	msg := err.Error()
	if !strings.Contains(msg, path+" is not a directory") || !strings.Contains(msg, "ZIZMOR_CACHE_DIR") || strings.Contains(msg, "mkdir") {
		t.Fatalf("file at %s gave %q, want it named as not a directory with the setting", path, msg)
	}
}

func mkdirs(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func symlink(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func TestZizmorCacheSettingMovesTheBuildAndIsChecked(t *testing.T) {
	moved := filepath.Join(privateCargoCache(t), "zizmor")
	if err := os.Mkdir(moved, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZIZMOR_CACHE_DIR", moved)
	got, err := zizmorCacheDir()
	if err != nil || got != moved {
		t.Fatalf("cache directory = %q, %v; want the setting %q", got, err, moved)
	}

	if err := os.Chmod(moved, 0o770); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := run([]string{"workflows"}, io.Discard, &stderr); code == 0 {
		t.Fatal("make zizmor ran with a group-writable ZIZMOR_CACHE_DIR")
	}
	assertCacheRefusal(t, errors.New(stderr.String()), moved+" is writable by its group (mode 0770)", "")

	if err := os.Chmod(moved, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(moved), 0o707); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := run([]string{"workflows"}, io.Discard, &stderr); code == 0 {
		t.Fatal("make zizmor ran under an other-writable parent of ZIZMOR_CACHE_DIR")
	}
	assertCacheRefusal(t, errors.New(stderr.String()), filepath.Dir(moved)+" is writable by other users (mode 0707)", "")
}

func TestZizmorCacheSettingMustExistAndBeAbsolute(t *testing.T) {
	missing := filepath.Join(privateCargoCache(t), "missing")
	t.Setenv("ZIZMOR_CACHE_DIR", missing)
	_, err := zizmorCacheDir()
	if err == nil {
		_, err = newZizmorBuildDir(missing)
	}
	if err == nil || !strings.Contains(err.Error(), missing+" does not exist") || !strings.Contains(err.Error(), "ZIZMOR_CACHE_DIR") {
		t.Fatalf("missing setting gave %v, want it to name %s as missing and the setting", err, missing)
	}
	if _, statErr := os.Stat(missing); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a missing ZIZMOR_CACHE_DIR was created: %v", statErr)
	}

	t.Setenv("ZIZMOR_CACHE_DIR", "relative/cache")
	if _, err := zizmorCacheDir(); err == nil || !strings.Contains(err.Error(), "relative/cache") || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative setting gave %v, want an error asking for an absolute path", err)
	}
}

func TestZizmorBuildWithNoCacheDirectorySaysWhatToSet(t *testing.T) {
	t.Setenv("ZIZMOR_CACHE_DIR", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("LocalAppData", "")
	_, err := zizmorCacheDir()
	if err == nil || !strings.Contains(err.Error(), "no user cache directory") || !strings.Contains(err.Error(), "ZIZMOR_CACHE_DIR") {
		t.Fatalf("no cache directory gave %v, want it to say so and name ZIZMOR_CACHE_DIR", err)
	}
}

func assertCacheRefusal(t *testing.T, err error, want, never string) {
	t.Helper()
	if err == nil {
		t.Fatalf("build was not refused, want %q", want)
	}
	msg := err.Error()
	for _, part := range []string{want, "Cargo", "ZIZMOR_CACHE_DIR"} {
		if !strings.Contains(msg, part) {
			t.Errorf("refusal %q doesn't say %q", msg, part)
		}
	}
	if never != "" && strings.Contains(msg, never) {
		t.Errorf("refusal %q wrongly says %q", msg, never)
	}
}

func TestCargoConfigurationOwnedByCurrentUserIsAccepted(t *testing.T) {
	config := plantCargoConfig(t, t.TempDir(), "config.toml", 0o644)
	if err := refuseOtherUserWritable(config, cargoConfigRisk); err != nil {
		t.Fatalf("the current user's own Cargo configuration was refused: %v", err)
	}
}

func privateCargoCache(t *testing.T) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func plantCargoConfig(t *testing.T, ancestor, name string, mode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(ancestor, ".cargo")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("[build]\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertZizmorBuildRefusal(t *testing.T, cacheDir, wantPath string) {
	t.Helper()
	_, err := newZizmorBuildDir(cacheDir)
	if err == nil || !strings.Contains(err.Error(), wantPath) {
		t.Fatalf("build refusal = %v, want an error naming %q", err, wantPath)
	}
}

func TestSecretRangeResolvesGitCommitRefs(t *testing.T) {
	root := t.TempDir()
	auditFixtureGit(t, root, "init", "-q", "-b", "main")
	auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "base fixture")
	base := auditFixtureGit(t, root, "rev-parse", "HEAD")
	auditFixtureGit(t, root, "tag", "-am", "base release", "base-fixture")
	auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "head fixture")
	head := auditFixtureGit(t, root, "rev-parse", "HEAD")
	sys := auditSystem{root: root}

	for _, tc := range []struct {
		input, want string
	}{
		{"base-fixture..HEAD", base + ".." + head},
		{"refs/heads/main~1..HEAD^0", base + ".." + head},
		{"base-fixture...HEAD", base + "..." + head},
		{"base-fixture..", base + ".." + head},
		{"..base-fixture", head + ".." + base},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := sys.secretArgs([]string{"--range", tc.input})
			want := secretScan{commitRange: tc.want}
			if err != nil || got != want {
				t.Fatalf("secret range arguments = %v, %v, want %v", got, err, want)
			}
		})
	}
}

func TestSecretRangeRejectsInputsThatDoNotNameTwoCommits(t *testing.T) {
	root := t.TempDir()
	auditFixtureGit(t, root, "init", "-q", "-b", "main")
	auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "fixture")
	sys := auditSystem{root: root}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing_separator", []string{"--range", "HEAD"}},
		{"unknown_ref", []string{"--range", "absent-ref..HEAD"}},
		{"option_like_ref", []string{"--range", "--fixture-option..HEAD"}},
		{"extra_argument", []string{"--range", "HEAD..HEAD", "extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := sys.secretArgs(tc.args); err == nil {
				t.Fatalf("invalid range produced scanner arguments: %v", got)
			}
		})
	}
}

func auditFixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	config := []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@localhost", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}
	cmd := exec.CommandContext(t.Context(), "git", append(config, args...)...)
	cmd.Dir = root
	cmd.Env = testutil.GitEnv("GIT_CONFIG_COUNT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestHCLPreservesTerraformPathAcrossMakeDirectoryChange(t *testing.T) {
	for _, relative := range []bool{true, false} {
		name := "absolute"
		if relative {
			name = "relative"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			auditFixtureGit(t, root, "init", "-q", "-b", "main")
			auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "fixture")
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0o750); err != nil {
				t.Fatal(err)
			}
			terraform := filepath.Join(bin, "terraform")
			if err := os.WriteFile(terraform, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			terrafmt := filepath.Join(bin, "terrafmt")
			if err := os.WriteFile(terrafmt, []byte("#!/bin/sh\ncat >/dev/null\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			tools := t.TempDir()
			makeStub := `#!/bin/sh
set -eu
mkdir fixture
cd fixture
printf '%s\n' "$PWD" > "$OBSERVED"
printf 'resource {}\n' > main.tf
"$K0RDENT_TEST_HCL_CLI" validate
printf 'resource {}\n' > "$K0RDENT_TEST_HCL_CAPTURE/main.tf"
`
			if err := os.WriteFile(filepath.Join(tools, "make"), []byte(makeStub), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
			observed := filepath.Join(t.TempDir(), "observed")
			t.Setenv("OBSERVED", observed)
			t.Chdir(root)
			arg := terraform
			if relative {
				arg = filepath.Join("bin", "terraform")
			}
			temp := filepath.Join(root, "tmp")
			if err := os.Mkdir(temp, 0o700); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			sys := auditSystem{root: root, temp: temp, stdout: &stdout, stderr: &stderr}
			code, err := sys.testHCL([]string{arg, terrafmt})
			if code != 0 || err != nil {
				t.Fatalf("testHCL exited %d, %v\nstdout: %s\nstderr: %s", code, err, stdout.String(), stderr.String())
			}
			raw, readErr := os.ReadFile(observed)
			if readErr != nil || strings.TrimSpace(string(raw)) != filepath.Join(root, "fixture") {
				t.Fatalf("Terraform ran in %q, %v, want the fixture directory", raw, readErr)
			}
			entries, readErr := os.ReadDir(filepath.Join(temp, "fixtures"))
			if readErr != nil || len(entries) != 1 || entries[0].Name() != "main.tf" {
				t.Fatalf("captured fixtures %v, %v, want only main.tf", entries, readErr)
			}
		})
	}
}

func osvFixtureReport(name, version string, vulnerable bool) string {
	vulnerabilities := "[]"
	if vulnerable {
		vulnerabilities = `[{"id":"GO-2021-0113"}]`
	}
	return fmt.Sprintf(`{"results":[{"source":{"path":"go.mod","type":"lockfile"},"packages":[{"package":{"name":%q,"version":%q,"ecosystem":"Go"},"vulnerabilities":%s}]}]}`,
		name, version, vulnerabilities)
}

func TestOSVSelfTestRequiresMatchingJSONReports(t *testing.T) {
	tools := t.TempDir()
	goStub := "#!/bin/sh\n[ \"$1 $2\" = \"mod tidy\" ]\n"
	if err := os.WriteFile(filepath.Join(tools, "go"), []byte(goStub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	scanner := filepath.Join(tools, "osv-scanner")
	scannerStub := `#!/bin/sh
set -eu
all_packages=false
for arg in "$@"; do
	[ "$arg" != "--all-packages" ] || all_packages=true
done
[ "$all_packages" = true ]
printf '%s' "$OSV_FIXTURE_OUTPUT"
exit "$OSV_FIXTURE_EXIT"
`
	if err := os.WriteFile(scanner, []byte(scannerStub), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, version, output string
		want                  int
		wantError             bool
	}{
		{name: "old message only", version: "v0.3.6", output: "\"GO-2021-0113\"\n", want: 1, wantError: true},
		{name: "fixed without report", version: "v0.43.0", output: "no vulnerabilities\n", wantError: true},
		{name: "old report", version: "v0.3.6", output: osvFixtureReport("golang.org/x/text", "0.3.6", true), want: 1},
		{name: "fixed report", version: "v0.43.0", output: osvFixtureReport("golang.org/x/text", "0.43.0", false)},
		{name: "old wrong package", version: "v0.3.6", output: osvFixtureReport("example.com/other", "0.3.6", true), want: 1, wantError: true},
		{name: "old wrong version", version: "v0.3.6", output: osvFixtureReport("golang.org/x/text", "0.3.5", true), want: 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OSV_FIXTURE_OUTPUT", tc.output)
			t.Setenv("OSV_FIXTURE_EXIT", fmt.Sprint(tc.want))
			sys := auditSystem{temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard}
			err := sys.testOSV(installedAudit{name: osvAudit, path: scanner}, tc.version, tc.want)
			if (err != nil) != tc.wantError {
				t.Fatalf("testOSV error %v, want error %t", err, tc.wantError)
			}
		})
	}
}

// CI sets VERIFIED_CLI_DIR, and the Makefile puts it first on PATH. The
// nested make must still find the capturing shim before that CLI, or it
// renders nothing and the check fails with "acceptance rendered no HCL".
func TestHCLShimComesBeforeTheVerifiedCLI(t *testing.T) {
	repoMakefile, readErr := os.ReadFile(filepath.Join("..", "..", "..", "Makefile"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	block := regexp.MustCompile(`(?ms)^ifneq \(\$\(VERIFIED_CLI_DIR\),\)\n.*?^endif\n`).Find(repoMakefile)
	if block == nil {
		t.Fatal("the Makefile no longer puts VERIFIED_CLI_DIR on PATH; update this test")
	}
	root := t.TempDir()
	auditFixtureGit(t, root, "init", "-q", "-b", "main")
	auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "fixture")
	verified := filepath.Join(root, "verified")
	if err := os.Mkdir(verified, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verified, "terraform"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	makefile := string(block) + "testacc:\n" +
		"\tcommand -v terraform > \"$$OBSERVED\"\n" +
		"\tprintf 'resource {}\\n' > \"$$K0RDENT_TEST_HCL_CAPTURE/main.tf\"\n"
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(makefile), 0o600); err != nil {
		t.Fatal(err)
	}
	observed := filepath.Join(t.TempDir(), "observed")
	t.Setenv("OBSERVED", observed)
	t.Setenv("VERIFIED_CLI_DIR", verified)
	t.Setenv("PATH", verified+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(root)
	temp := filepath.Join(root, "tmp")
	if err := os.Mkdir(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	sys := auditSystem{root: root, temp: temp, stdout: &stdout, stderr: &stderr}
	code, err := sys.testHCL([]string{"terraform"})
	if code != 0 || err != nil {
		t.Fatalf("testHCL exited %d, %v\nstdout: %s\nstderr: %s", code, err, stdout.String(), stderr.String())
	}
	raw, err := os.ReadFile(observed)
	if want := filepath.Join(temp, "terraform"); err != nil || strings.TrimSpace(string(raw)) != want {
		t.Fatalf("the nested make found terraform at %q, %v, want the shim %s", raw, err, want)
	}
}
