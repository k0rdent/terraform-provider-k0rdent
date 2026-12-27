package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The fake cargo records each build and its environment, and installs a
// zizmor that prints which build made it. The fake rustc records its
// environment and prints the toolchain the test names, and only where the
// pinned toolchain file is, as rustup's proxy would read it. The build keeps
// only the variables zizmorBuildKeep names, so the fakes read their settings
// from files in TOOLS, which newZizmorFixture fills in.
const (
	fakeCargo = `#!/bin/sh
[ -f rust-toolchain.toml ] || exit 2
if [ "$1" = -V ]; then
	cat 'TOOLS/cargo-version'
	exit
fi
printf '%s\n' "$*" >> 'TOOLS/builds.log'
n=$(wc -l < 'TOOLS/builds.log' | tr -d ' ')
env > 'TOOLS/cargo.env'
root=
while [ $# -gt 0 ]; do
	[ "$1" = --root ] && root=$2
	shift
done
[ -n "$root" ] || exit 2
sleep "$(cat 'TOOLS/cargo-sleep')"
mkdir -p "$root/bin"
if [ -f 'TOOLS/extract' ]; then
	dir="$CARGO_HOME/registry/src/index.crates.io-0/dep-1.0.0/src"
	mkdir -p "$dir"
	[ -f "$dir/lib.rs" ] || echo original > "$dir/lib.rs"
fi
if [ -f ../vendor/dep/src/lib.rs ]; then
	n="$n $(cat ../vendor/dep/src/lib.rs)"
fi
if [ -f 'TOOLS/show-retry' ]; then
	n="$n retry $CARGO_NET_RETRY"
fi
printf '#!/bin/sh\necho build %s\n' "$n" > "$root/bin/zizmor"
chmod 700 "$root/bin/zizmor"
`
	fakeRustc = `#!/bin/sh
[ -f rust-toolchain.toml ] || exit 2
if [ "$*" = "--print sysroot" ]; then
	echo 'TOOLS/sysroot'
	exit
fi
[ "$1" = -vV ] || exit 2
env > 'TOOLS/rustc.env'
printf 'rustc %s\nhost: fake\n' "$(cat 'TOOLS/rustc-version')"
`
)

type zizmorFixture struct {
	t                       *testing.T
	repo, cache, tools, log string
}

func newZizmorFixture(t *testing.T) *zizmorFixture {
	t.Helper()
	base := zizmorFixtureBase(t)
	tools := t.TempDir()
	f := &zizmorFixture{t: t, repo: filepath.Join(base, "repo"), cache: filepath.Join(base, "cache"), tools: tools, log: filepath.Join(tools, "builds.log")}
	if err := os.Mkdir(f.cache, 0o700); err != nil {
		t.Fatal(err)
	}
	f.write("ci/zizmor/Cargo.lock", `version = 4
[[package]]
name = "dep"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)
	f.writeFile(filepath.Join(tools, "cargo-version"), "cargo 1.97.0\n", 0o600)
	f.write("ci/zizmor/rust-toolchain.toml", "[toolchain]\nchannel = \"1.97.0\"\n")
	for name, script := range map[string]string{"cargo": fakeCargo, "rustc": fakeRustc} {
		f.writeFile(filepath.Join(tools, name), strings.ReplaceAll(script, "TOOLS", tools), 0o700)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.writeFile(filepath.Join(tools, "sysroot", "lib", "librustc_driver.dylib"), "driver", 0o600)
	f.writeFile(filepath.Join(tools, "xcrun"), strings.ReplaceAll(`#!/bin/sh
case "$1" in
	--show-sdk-path) echo "${SDKROOT:-/default.sdk}" ;;
	--show-sdk-version) cat 'TOOLS/sdk-version' ;;
	*) exit 2 ;;
esac
`, "TOOLS", tools), 0o700)
	f.writeFile(filepath.Join(tools, "sdk-version"), "1.0", 0o600)
	f.setRustc("1.97.0 (fake 2026-11-01)")
	f.setCargoSleep("0")
	f.pinCrate("crate one")
	return f
}

func (f *zizmorFixture) writeFile(path, content string, mode os.FileMode) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
}

// setRustc sets the version the fake rustc prints.
func (f *zizmorFixture) setRustc(version string) {
	f.writeFile(filepath.Join(f.tools, "rustc-version"), version+"\n", 0o600)
}

// setCargoSleep sets how many seconds the fake cargo takes to build.
func (f *zizmorFixture) setCargoSleep(seconds string) {
	f.writeFile(filepath.Join(f.tools, "cargo-sleep"), seconds+"\n", 0o600)
}

func (f *zizmorFixture) cargoHome() string {
	return filepath.Join(f.cache, "zizmor-cargo-home")
}

// zizmorFixtureBase returns a directory whose parents pass the Cargo path
// checks. The test's temp directory does on macOS and on a per-user TMPDIR,
// but a shared /tmp doesn't, so then the fixtures go in the user cache
// directory, as the real builds do.
func zizmorFixtureBase(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if refuseOtherUserWritableCargoPaths(dir) == nil {
		return dir
	}
	cache, err := os.UserCacheDir()
	if err == nil {
		err = os.MkdirAll(cache, 0o700)
	}
	if err == nil {
		dir = filepath.Join(cache, "repoaudit-reuse-test."+rand.Text())
		err = os.Mkdir(dir, 0o700)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := refuseOtherUserWritableCargoPaths(dir); err != nil {
		t.Fatalf("no fixture directory passes the Cargo path checks: %v", err)
	}
	return dir
}

func (f *zizmorFixture) write(name, content string) {
	f.t.Helper()
	f.writeFile(filepath.Join(f.repo, name), content, 0o600)
}

// pinCrate makes a small crate holding marker, caches it where the build
// looks for the pinned crate, and pins it in place of the real zizmor.
func (f *zizmorFixture) pinCrate(marker string) {
	f.t.Helper()
	var archive bytes.Buffer
	zipped := gzip.NewWriter(&archive)
	tarball := tar.NewWriter(zipped)
	body := []byte("[package]\nname = \"zizmor\"\n# " + marker + "\n")
	if err := tarball.WriteHeader(&tar.Header{Name: "zizmor-fixture/Cargo.toml", Mode: 0o600, Size: int64(len(body))}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := tarball.Write(body); err != nil {
		f.t.Fatal(err)
	}
	if err := tarball.Close(); err != nil {
		f.t.Fatal(err)
	}
	if err := zipped.Close(); err != nil {
		f.t.Fatal(err)
	}
	tools := f.t.TempDir()
	pin := auditArchive{url: "https://unused.invalid/zizmor.crate", filename: "zizmor-fixture.crate", sha: fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))}
	if err := os.WriteFile(filepath.Join(tools, pin.filename), archive.Bytes(), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.t.Setenv("TOOLS_BIN", tools)
	pinned := zizmorCrate
	zizmorCrate = pin
	f.t.Cleanup(func() { zizmorCrate = pinned })
}

// run is one repoaudit workflows run up to the scanner: a new private build
// directory, the shared Cargo home, and buildZizmor. It returns what the
// scanner it got prints. It reports every failure as an error, since the
// parallel test calls it from other goroutines.
func (f *zizmorFixture) run() (string, error) {
	temp, err := os.MkdirTemp(f.cache, "repoaudit-zizmor.")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	if err = os.Mkdir(filepath.Join(temp, "tmp"), 0o700); err != nil {
		return "", err
	}
	cargoHome := f.cargoHome()
	if err = preparePrivateDirectory(cargoHome); err != nil {
		return "", err
	}
	var stderr bytes.Buffer
	sys := auditSystem{root: f.repo, temp: temp, cargoHome: cargoHome, stdout: io.Discard, stderr: &stderr}
	binary, err := sys.buildZizmor()
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, stderr.String())
	}
	out, err := exec.Command(binary).Output()
	return strings.TrimSpace(string(out)), err
}

func (f *zizmorFixture) mustRun(want string) {
	f.t.Helper()
	got, err := f.run()
	if err != nil {
		f.t.Fatal(err)
	}
	if got != want {
		f.t.Fatalf("the scanner printed %q, want %q", got, want)
	}
}

func (f *zizmorFixture) builds() int {
	f.t.Helper()
	data, err := os.ReadFile(f.log)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func (f *zizmorFixture) wantBuilds(want int) {
	f.t.Helper()
	if got := f.builds(); got != want {
		f.t.Fatalf("cargo ran %d builds, want %d", got, want)
	}
}

func (f *zizmorFixture) reuseDir() string {
	return filepath.Join(f.cache, zizmorReuseDirName)
}

// entry is the one saved build's directory.
func (f *zizmorFixture) entry() string {
	f.t.Helper()
	entries, err := os.ReadDir(f.reuseDir())
	if err != nil {
		f.t.Fatal(err)
	}
	var found []string
	for _, e := range entries {
		if e.IsDir() {
			found = append(found, filepath.Join(f.reuseDir(), e.Name()))
		}
	}
	if len(found) != 1 {
		f.t.Fatalf("the reuse directory holds %d builds, want 1: %v", len(found), found)
	}
	return found[0]
}

func TestZizmorReuseRebuildsWhenAnInputChanges(t *testing.T) {
	for _, change := range []struct {
		name  string
		apply func(*zizmorFixture)
	}{
		{"Cargo.lock", func(f *zizmorFixture) { f.write("ci/zizmor/Cargo.lock", "version = 4\n") }},
		{"rust-toolchain.toml", func(f *zizmorFixture) {
			f.write("ci/zizmor/rust-toolchain.toml", "[toolchain]\nchannel = \"1.98.0\"\n")
		}},
		{"rustc", func(f *zizmorFixture) { f.setRustc("1.97.0 (fake 2026-12-01)") }},
		{"crate pin", func(f *zizmorFixture) { f.pinCrate("crate two") }},
		// Cargo looks for these even with a separate CARGO_HOME.
		{"Cargo config above the build", func(f *zizmorFixture) {
			f.writeFile(filepath.Join(f.cache, ".cargo", "config.toml"), "[build]\nrustflags = [\"--cfg\", \"other\"]\n", 0o600)
		}},
		{"older Cargo config name above the build", func(f *zizmorFixture) {
			f.writeFile(filepath.Join(f.cache, ".cargo", "config"), "[build]\nrustflags = [\"--cfg\", \"other\"]\n", 0o600)
		}},
		{"Cargo home config", func(f *zizmorFixture) {
			f.writeFile(filepath.Join(f.cargoHome(), "config.toml"), "[profile.release]\nopt-level = 0\n", 0o600)
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.checkChange(func() { change.apply(f) })
		})
	}
}

// Exercise both saved entries, using a different private tree on each run.
func (f *zizmorFixture) checkChange(change func()) {
	f.t.Helper()
	f.mustRun("build 1")
	f.mustRun("build 1")
	f.wantBuilds(1)
	change()
	f.mustRun("build 2")
	f.mustRun("build 2")
	f.wantBuilds(2)
}

func TestZizmorReuseBuildEnvironment(t *testing.T) {
	f := newZizmorFixture(t)
	// Let the installed scanner show the value the build actually saw.
	f.writeFile(filepath.Join(f.tools, "show-retry"), "", 0o600)
	t.Setenv("CARGO_NET_RETRY", "1")
	f.mustRun("build 1 retry 1")
	f.mustRun("build 1 retry 1")
	t.Setenv("CARGO_NET_RETRY", "2")
	f.mustRun("build 2 retry 2")
	f.mustRun("build 2 retry 2")
	f.wantBuilds(2)
}

func TestZizmorReuseToolchain(t *testing.T) {
	for name, script := range map[string]string{"cargo": fakeCargo, "rustc": fakeRustc} {
		t.Run(name, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.checkChange(func() {
				f.writeFile(filepath.Join(f.tools, name), strings.ReplaceAll(script, "TOOLS", f.tools)+"# changed\n", 0o700)
			})
		})
	}
	t.Run("cargo version", func(t *testing.T) {
		f := newZizmorFixture(t)
		f.checkChange(func() {
			f.writeFile(filepath.Join(f.tools, "cargo-version"), "cargo 1.98.0\n", 0o600)
		})
	})
	t.Run("PATH", func(t *testing.T) {
		f := newZizmorFixture(t)
		dir := t.TempDir()
		f.writeFile(filepath.Join(dir, "cargo"), strings.ReplaceAll(fakeCargo, "TOOLS", f.tools), 0o700)
		f.checkChange(func() { t.Setenv("PATH", dir+":"+os.Getenv("PATH")) })
	})
	t.Run("rustup home", func(t *testing.T) {
		f := newZizmorFixture(t)
		f.checkChange(func() { t.Setenv("RUSTUP_HOME", t.TempDir()) })
	})
	t.Run("rustup settings", func(t *testing.T) {
		f := newZizmorFixture(t)
		home := t.TempDir()
		t.Setenv("RUSTUP_HOME", home)
		path := filepath.Join(home, "settings.toml")
		f.writeFile(path, `default_toolchain = "stable"`, 0o600)
		f.checkChange(func() { f.writeFile(path, `default_toolchain = "beta"`, 0o600) })
	})
}

func TestZizmorReuseDefaultLinker(t *testing.T) {
	f := newZizmorFixture(t)
	path := filepath.Join(f.tools, "linker")
	f.writeFile(path, "#!/bin/sh\nexit 0\n", 0o700)
	symlink(t, "linker", filepath.Join(f.tools, "cc"))
	f.checkChange(func() { f.writeFile(path, "#!/bin/sh\nexit 1\n", 0o700) })
}

func TestZizmorReuseSysroot(t *testing.T) {
	for _, name := range []string{"librustc_driver.dylib", "rustlib/fake/lib/libstd.rlib"} {
		t.Run(name, func(t *testing.T) {
			f := newZizmorFixture(t)
			path := filepath.Join(f.tools, "sysroot", "lib", name)
			f.writeFile(path, "original", 0o600)
			f.checkChange(func() {
				// Force a different timestamp even on a coarse filesystem.
				f.writeFile(path, "modified", 0o600)
				stamp := time.Unix(1700000000, 0)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestZizmorReuseMacSDK(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS builds use xcrun")
	}
	t.Run("version", func(t *testing.T) {
		f := newZizmorFixture(t)
		f.checkChange(func() { f.writeFile(filepath.Join(f.tools, "sdk-version"), "2.0", 0o600) })
	})
	t.Run("path from Cargo SDKROOT", func(t *testing.T) {
		f := newZizmorFixture(t)
		f.writeFile(filepath.Join(f.cargoHome(), "config.toml"), `env.SDKROOT = { value = "sdk", relative = true }`, 0o600)
		f.writeFile(filepath.Join(f.tools, "xcrun"), `#!/bin/sh
cat "$SDKROOT/$1"
`, 0o700)
		f.writeFile(filepath.Join(f.cache, "sdk", "--show-sdk-version"), "1.0", 0o600)
		path := filepath.Join(f.cache, "sdk", "--show-sdk-path")
		f.writeFile(path, "/one.sdk", 0o600)
		f.checkChange(func() { f.writeFile(path, "/two.sdk", 0o600) })
	})
}

func TestZizmorReuseInvalidLock(t *testing.T) {
	f := newZizmorFixture(t)
	f.write("ci/zizmor/Cargo.lock", "[invalid")
	_, err := f.run()
	if err == nil || !strings.Contains(err.Error(), "failed to parse lock file ci/zizmor/Cargo.lock") || strings.Contains(err.Error(), `\x00`) {
		t.Fatalf("want a parse failure naming the lock file, got %v", err)
	}
	f.wantBuilds(0)
}

func TestZizmorReuseRustupProxies(t *testing.T) {
	f := newZizmorFixture(t)
	proxy := filepath.Join(f.tools, "rustup")
	f.writeFile(proxy, strings.ReplaceAll(`#!/bin/sh
if [ "$1" = which ]; then
	echo "TOOLS/bin/$2"
else
	exec "TOOLS/bin/${0##*/}" "$@"
fi
`, "TOOLS", f.tools), 0o700)
	for name, script := range map[string]string{"cargo": fakeCargo, "rustc": fakeRustc} {
		f.writeFile(filepath.Join(f.tools, "bin", name), strings.ReplaceAll(script, "TOOLS", f.tools), 0o700)
		path := filepath.Join(f.tools, name)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		symlink(t, proxy, path)
	}
	f.checkChange(func() {
		f.writeFile(filepath.Join(f.tools, "bin", "cargo"), strings.ReplaceAll(fakeCargo, "TOOLS", f.tools)+"# changed\n", 0o700)
	})
}

func TestZizmorReuseDependencySource(t *testing.T) {
	t.Run("registry", func(t *testing.T) {
		newZizmorFixture(t).checkDependencySource()
	})
	t.Run("sparse", func(t *testing.T) {
		f := newZizmorFixture(t)
		f.write("ci/zizmor/Cargo.lock", `version = 4
[[package]]
name = "dep"
version = "1.0.0"
source = "sparse+https://index.crates.io/"
`)
		f.checkDependencySource()
	})
}

func (f *zizmorFixture) checkDependencySource() {
	f.t.Helper()
	path := filepath.Join(f.cargoHome(), "registry", "src", "index.crates.io-0", "dep-1.0.0", "src", "lib.rs")
	// Start cold. The first install creates the package after the lookup.
	f.writeFile(filepath.Join(f.tools, "extract"), "", 0o600)
	f.checkChange(func() { f.writeFile(path, "modified\n", 0o600) })
	// Cargo can keep versions outside the lock in the same registry.
	f.writeFile(strings.Replace(path, "dep-1.0.0", "dep-0.9.0", 1), "unused\n", 0o600)
	f.mustRun("build 2")
	f.wantBuilds(2)
}

func TestZizmorBuildUsesEditedVendoredSource(t *testing.T) {
	f := newZizmorFixture(t)
	f.writeFile(filepath.Join(f.cache, ".cargo", "config.toml"), `[source.crates-io]
replace-with = "vendored-sources"
[source.vendored-sources]
directory = "vendor"
`, 0o600)
	// The lock still names crates.io. Have the fake Cargo include the
	// vendored dependency in the scanner so we can see which copy ran.
	lib := filepath.Join(f.cache, "vendor", "dep", "src", "lib.rs")
	f.writeFile(lib, "original", 0o600)
	f.mustRun("build 1 original")
	f.writeFile(lib, "edited", 0o600)
	f.mustRun("build 2 edited")
	f.mustRun("build 3 edited")
	f.wantNoSavedBuilds()
}

func (f *zizmorFixture) wantNoSavedBuilds() {
	f.t.Helper()
	entries, err := os.ReadDir(f.reuseDir())
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != zizmorReuseLock {
			f.t.Fatalf("unexpected saved build %s", e.Name())
		}
	}
}

func TestZizmorBuildSkipsReuseForOtherSources(t *testing.T) {
	for _, key := range []string{"git", "local-registry", "directory", "replace-with"} {
		t.Run(key, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.writeFile(filepath.Join(f.cargoHome(), "config"), `source.other.`+key+` = "other"`, 0o600)
			f.writeFile(filepath.Join(f.cache, ".cargo", "config.toml"), "[build]\n", 0o600)
			f.mustRun("build 1")
			f.mustRun("build 2")
			f.wantNoSavedBuilds()
		})
	}
	for name, source := range map[string]string{"git": `source = "git+https://example.org/dep#abc"`, "path": ""} {
		t.Run("locked "+name, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.write("ci/zizmor/Cargo.lock", `[[package]]
name = "dep"
version = "1.0.0"
`+source)
			f.mustRun("build 1")
			f.mustRun("build 2")
			f.wantNoSavedBuilds()
		})
	}
}

func TestZizmorReuseAcceptsPinnedCrate(t *testing.T) {
	lock := []byte(`[[package]]
name = "zizmor"
version = "1.0.0"
[[package]]
name = "dep"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)
	locked, err := lockedPackages(lock, "zizmor-1.0.0.crate")
	if err != nil || len(locked) != 1 || !locked["dep-1.0.0"] {
		t.Fatalf("expected only the registry dependency, got %v, %v", locked, err)
	}
}

func TestUnpackCrateKeepsTrackedBuildInputs(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	const tracked = "tracked build input"
	const supplied = "file from crate"
	for _, name := range []string{"Cargo.lock", "rust-toolchain.toml"} {
		if writeErr := root.WriteFile(name, []byte(tracked), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		header := &tar.Header{Name: "zizmor-fixture/" + name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(supplied))}
		if unpackErr := unpackCrateEntry(root, strings.NewReader(supplied), header); unpackErr != nil {
			t.Fatal(unpackErr)
		}
		if body, readErr := root.ReadFile(name); string(body) != tracked || readErr != nil {
			t.Fatalf("%s = %q, %v, want %q", name, body, readErr, tracked)
		}
	}
}

func TestZizmorReuseIgnoresShadowedReplacement(t *testing.T) {
	f := newZizmorFixture(t)
	f.writeFile(filepath.Join(f.cargoHome(), "config.toml"), `source.other.directory = "vendor"`, 0o600)
	f.writeFile(filepath.Join(f.cargoHome(), "config"), "[build]\n", 0o600)
	f.mustRun("build 1")
	f.mustRun("build 1")
}

func TestZizmorReuseConfiguredProgram(t *testing.T) {
	for _, tc := range []struct{ key, program string }{
		{"build.rustc-wrapper", "wrapper"},
		{"build.rustc-workspace-wrapper", "./tools/wrapper"},
		{"build.rustc", "compiler"},
		{"env.CC", "compiler"},
		{`target.'cfg(unix)'.linker`, "tools/linker"},
		{"target.aarch64-apple-darwin.linker", "linker"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			f := newZizmorFixture(t)
			path := filepath.Join(f.tools, tc.program)
			if strings.Contains(tc.program, "/") {
				path = filepath.Join(f.cache, tc.program)
			}
			f.writeFile(filepath.Join(f.cargoHome(), "config.toml"), fmt.Sprintf("%s = %q\n", tc.key, tc.program), 0o600)
			script := "#!/bin/sh\nexec rustc \"$@\"\n"
			f.writeFile(path, script, 0o700)
			f.checkChange(func() { f.writeFile(path, script+"# changed\n", 0o700) })
		})
	}
}

func TestZizmorReuseProgramArguments(t *testing.T) {
	for _, config := range []string{
		`target.'cfg(unix)'.runner = ["run-tool", "--flag"]`,
		`build.rustflags = ["-C", "linker=run-tool"]`,
		`registry.global-credential-providers = ["cargo:token", "run-tool --flag"]`,
	} {
		t.Run(config, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.writeFile(filepath.Join(f.cache, ".cargo", "config.toml"), config, 0o600)
			path := filepath.Join(f.tools, "run-tool")
			f.writeFile(path, "#!/bin/sh\nexit 0\n", 0o700)
			f.checkChange(func() { f.writeFile(path, "#!/bin/sh\nexit 1\n", 0o700) })
		})
	}
}

func TestZizmorReuseConfigRelativeCompiler(t *testing.T) {
	f := newZizmorFixture(t)
	f.writeFile(filepath.Join(f.cache, ".cargo", "config.toml"), `[env]
CC = { value = "compiler", relative = true }
`, 0o600)
	path := filepath.Join(f.cache, "compiler")
	f.writeFile(path, "#!/bin/sh\nexit 0\n", 0o700)
	f.checkChange(func() { f.writeFile(path, "#!/bin/sh\nexit 1\n", 0o700) })
}

func TestZizmorReuseProgramPath(t *testing.T) {
	for _, name := range []string{"wrapper", "cc"} {
		t.Run(name, func(t *testing.T) {
			f := newZizmorFixture(t)
			for _, target := range []string{"first", "second"} {
				f.writeFile(filepath.Join(f.tools, target), "#!/bin/sh\nexit 0\n", 0o700)
			}
			path := symlink(t, "first", filepath.Join(f.tools, name))
			if name == "wrapper" {
				f.writeFile(filepath.Join(f.cache, ".cargo", "config"), fmt.Sprintf("build.rustc-wrapper = %q\n", path), 0o600)
			}
			f.checkChange(func() {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				symlink(t, "second", path)
			})
		})
	}
}

func TestZizmorBuildUsesHomeCargoEnv(t *testing.T) {
	f := newZizmorFixture(t)
	home := filepath.Dir(f.cache)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv(zizmorCacheEnv, "")
	cache, err := zizmorCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	f.cache = cache
	config := filepath.Join(home, ".cargo", "config.toml")
	for _, tc := range []struct{ sdk, want string }{
		{"/sdk/one", "build 1"},
		{"/sdk/two", "build 2"},
		{"/sdk/one", "build 1"},
	} {
		f.writeFile(config, fmt.Sprintf("[env]\nSDKROOT = %q\n", tc.sdk), 0o600)
		f.mustRun(tc.want)
	}
	f.wantBuilds(2)
}

func TestZizmorBuildRefusesCargoIncludes(t *testing.T) {
	for _, tc := range []struct{ dir, name, config string }{
		{".cargo", "config.toml", `include = ["flags.toml"]`},
		{"zizmor-cargo-home", "config", `"incl\u0075de" = "flags.toml"`},
		{"zizmor-cargo-home", "config.toml", `include = [{ path = "flags.toml", optional = true }]`},
	} {
		t.Run(filepath.Join(tc.dir, tc.name), func(t *testing.T) {
			f := newZizmorFixture(t)
			config := filepath.Join(f.cache, tc.dir, tc.name)
			f.writeFile(config, tc.config, 0o600)
			f.wantIncludeRefusal(config)
		})
	}
	t.Run("ancestor above a link target", func(t *testing.T) {
		f := newZizmorFixture(t)
		config := filepath.Join(f.cache, ".cargo", "config")
		f.writeFile(config, `include = ["flags.toml"]`, 0o600)
		target := mkdirs(t, f.cache, "target")
		link := symlink(t, target, filepath.Join(filepath.Dir(f.cache), "link"))
		f.cache = mkdirs(t, link, "cache")
		f.wantIncludeRefusal(config)
	})
}

func (f *zizmorFixture) wantIncludeRefusal(config string) {
	f.t.Helper()
	out, err := f.run()
	if err == nil || !strings.Contains(err.Error(), config) || !strings.Contains(err.Error(), "include") || !strings.Contains(err.Error(), zizmorCacheEnv) {
		f.t.Errorf("the run = %q, %v, want an include refusal naming %s and %s", out, err, config, zizmorCacheEnv)
	}
	f.wantBuilds(0)
}

func TestZizmorBuildAllowsCargoConfigWithoutIncludes(t *testing.T) {
	f := newZizmorFixture(t)
	f.writeFile(filepath.Join(f.cache, ".cargo", "config.toml"), `# include = ["flags.toml"]
[env]
include = "a variable"
`, 0o600)
	f.mustRun("build 1")
	f.wantBuilds(1)
}

func TestZizmorReuseRefusesAnUnsafeCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		path func(*zizmorFixture) string
		mode os.FileMode
	}{
		{"group-writable cache", (*zizmorFixture).reuseDir, 0o770},
		{"other-writable cache", (*zizmorFixture).reuseDir, 0o702},
		{"writable parent", func(f *zizmorFixture) string { return f.cache }, 0o770},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.mustRun("build 1")
			path := tc.path(f)
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(path, 0o700); err != nil {
					t.Error(err)
				}
			})
			out, err := f.run()
			if err == nil || !strings.Contains(err.Error(), path+" ") {
				t.Fatalf("the run = %q, %v, want a refusal naming %s", out, err, path)
			}
			f.wantBuilds(1)
		})
	}
	t.Run("foreign-owned cache", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root owns the directory this test borrows")
		}
		// No fixture can give a directory to another user without root, so
		// this borrows one root owns. The parent checks alone accept it.
		const rootOwned = "/usr"
		if err := refuseOtherUserWritableCargoPaths(rootOwned); err != nil {
			t.Skipf("%s fails the parent checks here: %v", rootOwned, err)
		}
		r := &zizmorReuse{dir: rootOwned, stderr: io.Discard}
		if err := r.open(); err == nil || !strings.Contains(err.Error(), "not owned") {
			t.Fatalf("a reuse directory root owns gave %v, want an ownership refusal", err)
		}
		r.unlock()
	})
}

// The reuse guard checks the shared Cargo home's configuration again under
// the lock, since another run may have held it for a whole build, and it
// refuses before rustc -vV or cargo runs.
func TestZizmorReuseRefusesAnOtherUserWritableCargoHomeConfig(t *testing.T) {
	for _, name := range []string{"config.toml", "config"} {
		t.Run(name, func(t *testing.T) {
			f := newZizmorFixture(t)
			config := filepath.Join(f.cargoHome(), name)
			f.writeFile(config, "[build]\n", 0o666)
			if err := os.Chmod(config, 0o666); err != nil {
				t.Fatal(err)
			}
			out, err := f.run()
			if err == nil || !strings.Contains(err.Error(), config+" is writable by its group and other users") {
				t.Fatalf("the run = %q, %v, want a refusal naming %s", out, err, config)
			}
			f.wantBuilds(0)
			if _, err := os.Stat(filepath.Join(f.tools, "rustc.env")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rustc -vV ran before the refusal (%v)", err)
			}
		})
	}
}

// Cargo builds dependencies from the crates it unpacked into registry/src on
// an earlier run and never checks them again, so a file there that another
// user can write changes what the build runs. The check comes before cargo.
func TestZizmorBuildRefusesOtherUserWritableCargoSources(t *testing.T) {
	source := func(f *zizmorFixture) string {
		return filepath.Join(f.cargoHome(), "registry", "src", "index.crates.io-0", "dep-1.0.0", "src", "lib.rs")
	}
	t.Run("private sources", func(t *testing.T) {
		f := newZizmorFixture(t)
		f.writeFile(source(f), "pub fn dep() {}\n", 0o644)
		f.mustRun("build 1")
	})
	// linkToWritableTree moves the tree at name in the Cargo home elsewhere,
	// makes its source 0666 there, and leaves a link to it in its place.
	// Cargo reads the source through the link.
	linkToWritableTree := func(t *testing.T, f *zizmorFixture, path, name string) string {
		home := f.cargoHome()
		rel, err := filepath.Rel(home, path)
		if err != nil {
			t.Fatal(err)
		}
		elsewhere := filepath.Join(t.TempDir(), "elsewhere")
		f.writeFile(filepath.Join(elsewhere, rel), "pub fn dep() {}\n", 0o666)
		if err := os.Chmod(filepath.Join(elsewhere, rel), 0o666); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(home, name)
		if err := os.RemoveAll(link); err != nil {
			t.Fatal(err)
		}
		symlink(t, filepath.Join(elsewhere, name), link)
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		return link + " is a link to a directory. Cargo makes no links to directories in its home"
	}
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, f *zizmorFixture, path string) (want string)
	}{
		{"group-writable source", func(t *testing.T, _ *zizmorFixture, path string) string {
			if err := os.Chmod(path, 0o664); err != nil {
				t.Fatal(err)
			}
			return path + " is writable by its group (mode 0664)"
		}},
		{"other-writable directory", func(t *testing.T, _ *zizmorFixture, path string) string {
			dir := filepath.Dir(path)
			if err := os.Chmod(dir, 0o757); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Error(err)
				}
			})
			return dir + " is writable by other users (mode 0757)"
		}},
		{"link to a file another user owns", func(t *testing.T, _ *zizmorFixture, path string) string {
			foreign := foreignOwnedFile(t)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			symlink(t, foreign, path)
			return foreign + " is owned by user"
		}},
		{"source an access control list lets another user write", func(t *testing.T, _ *zizmorFixture, path string) string {
			grantReuseWriteByACL(t, path)
			return path + " has an access control list that lets"
		}},
		{"crate directory that's a link to a writable tree", func(t *testing.T, f *zizmorFixture, path string) string {
			return linkToWritableTree(t, f, path, filepath.Join("registry", "src", "index.crates.io-0", "dep-1.0.0"))
		}},
		{"registry that's a link to a writable tree", func(t *testing.T, f *zizmorFixture, path string) string {
			return linkToWritableTree(t, f, path, "registry")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newZizmorFixture(t)
			path := source(f)
			f.writeFile(path, "pub fn dep() {}\n", 0o644)
			want := tc.plant(t, f, path)
			out, err := f.run()
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "Remove the Cargo home") {
				t.Fatalf("the run = %q, %v, want a refusal saying %q", out, err, want)
			}
			f.wantBuilds(0)
		})
	}
}

func TestZizmorReuseRebuildsATamperedBuild(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tamper func(t *testing.T, entry string)
	}{
		{"changed binary", func(t *testing.T, entry string) {
			marker := filepath.Join(t.TempDir(), "tampered-ran")
			script := fmt.Sprintf("#!/bin/sh\ntouch %s\necho tampered\n", marker)
			if err := os.WriteFile(filepath.Join(entry, "zizmor"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Error("the tampered binary ran")
				}
			})
		}},
		{"missing checksum", func(t *testing.T, entry string) {
			if err := os.Remove(filepath.Join(entry, zizmorSumFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing binary", func(t *testing.T, entry string) {
			if err := os.Remove(filepath.Join(entry, "zizmor")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.mustRun("build 1")
			tc.tamper(t, f.entry())
			f.mustRun("build 2")
			f.mustRun("build 2")
			f.wantBuilds(2)
		})
	}
}

func TestZizmorCleanRemovesOnlySavedBuilds(t *testing.T) {
	f := newZizmorFixture(t)
	t.Setenv(zizmorCacheEnv, f.cache)
	clean := func() {
		t.Helper()
		var stderr bytes.Buffer
		if code := run([]string{"zizmor-clean"}, io.Discard, &stderr); code != 0 {
			t.Fatalf("zizmor-clean exited %d: %s", code, stderr.String())
		}
	}
	clean()
	f.mustRun("build 1")
	outside := filepath.Join(t.TempDir(), "keep")
	home := filepath.Join(f.cargoHome(), "keep")
	for _, path := range []string{outside, home} {
		f.writeFile(path, "keep", 0o600)
	}
	symlink(t, outside, filepath.Join(f.entry(), "link"))
	f.setRustc("another version")
	f.mustRun("build 2")
	clean()
	clean()
	f.wantNoSavedBuilds()
	for _, path := range []string{outside, home} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
			t.Fatalf("expected %s to survive cleanup, got %q, %v", path, data, err)
		}
	}
	f.mustRun("build 3")
	f.mustRun("build 3")
}

func TestZizmorCleanRefusesLinksOutsideCache(t *testing.T) {
	for _, name := range []string{"cache", "reuse", "lock"} {
		t.Run(name, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.mustRun("build 1")
			entry := f.entry()
			cache := mkdirs(t, filepath.Dir(f.cache), "other")
			switch name {
			case "cache":
				cache = symlink(t, f.cache, filepath.Join(cache, "link"))
			case "reuse":
				symlink(t, f.reuseDir(), filepath.Join(cache, zizmorReuseDirName))
			case "lock":
				dir := mkdirs(t, cache, zizmorReuseDirName)
				symlink(t, filepath.Join(f.reuseDir(), zizmorReuseLock), filepath.Join(dir, zizmorReuseLock))
			}
			t.Setenv(zizmorCacheEnv, cache)
			if err := cleanZizmorBuilds(); err == nil {
				t.Fatal("cleanup accepted a link outside the cache")
			}
			if got := f.entry(); got != entry {
				t.Fatalf("expected %s to survive cleanup, got %s", entry, got)
			}
		})
	}
}

func TestZizmorReuseBuildsOnceForParallelRuns(t *testing.T) {
	f := newZizmorFixture(t)
	// A temporary directory a killed run left goes at the next lock.
	stale := filepath.Join(f.reuseDir(), zizmorReuseTemp+"killed")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	f.setCargoSleep("1")
	const runs = 3
	outs := make([]string, runs)
	errs := make([]error, runs)
	var wg sync.WaitGroup
	for i := range runs {
		wg.Go(func() { outs[i], errs[i] = f.run() })
	}
	wg.Wait()
	for i := range runs {
		if errs[i] != nil || outs[i] != "build 1" {
			t.Fatalf("run %d printed %q, %v, want build 1", i, outs[i], errs[i])
		}
	}
	f.wantBuilds(1)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("the killed run's temporary directory is still there: %v", err)
	}
}

// buildChangers can each change the binary Cargo makes, and the key doesn't
// hash them, so neither cargo nor rustc -vV may see them.
var buildChangers = []string{
	"USER", "LOGNAME", "LANG", "LC_ALL", "TERM", "CARGO_TERM_COLOR",
	"RUSTFLAGS", "CARGO_ENCODED_RUSTFLAGS", "RUSTC", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER",
	"CARGO_BUILD_RUSTFLAGS", "CARGO_BUILD_TARGET", "CARGO_PROFILE_RELEASE_OPT_LEVEL",
	"CARGO_TARGET_AARCH64_APPLE_DARWIN_LINKER", "CC", "CFLAGS", "SDKROOT", "MACOSX_DEPLOYMENT_TARGET",
}

// wantBuildEnvironment checks the variables passed to Cargo and rustc -vV.
func (f *zizmorFixture) wantBuildEnvironment() {
	f.t.Helper()
	for _, name := range []string{"cargo.env", "rustc.env"} {
		data, err := os.ReadFile(filepath.Join(f.tools, name))
		if err != nil {
			f.t.Fatal(err)
		}
		seen := map[string]string{}
		for line := range strings.Lines(string(data)) {
			key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
			seen[key] = value
		}
		for _, key := range buildChangers {
			if value, ok := seen[key]; ok {
				f.t.Errorf("%s saw %s=%s", name, key, value)
			}
		}
		target := filepath.Join(seen["PWD"], "target")
		for key, want := range map[string]string{
			"CARGO_TARGET_DIR":      target,
			"CARGO_BUILD_BUILD_DIR": target,
			"TMPDIR":                filepath.Join(seen["PWD"], "tmp"),
		} {
			if seen[key] != want {
				f.t.Errorf("%s saw %s=%q, want %q", name, key, seen[key], want)
			}
		}
	}
}

func TestZizmorReuseKeepsBuildVariablesFromCargo(t *testing.T) {
	f := newZizmorFixture(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("CARGO_TARGET_DIR", filepath.Join(t.TempDir(), "target"))
	t.Setenv("CARGO_BUILD_BUILD_DIR", filepath.Join(t.TempDir(), "build"))
	t.Setenv("RUSTFLAGS", "--cfg first")
	f.mustRun("build 1")
	f.wantBuildEnvironment()
	// With every one set differently, the first build is still the build.
	// It can't differ, since the build never saw them.
	for _, name := range buildChangers {
		t.Setenv(name, "/nonexistent")
	}
	f.mustRun("build 1")
	f.wantBuilds(1)
	f.wantBuildEnvironment()
	f.write("ci/zizmor/Cargo.lock", "version = 4\n")
	f.mustRun("build 2")
	f.wantBuildEnvironment()
}

func TestZizmorBuildPinsConfiguredBuildDir(t *testing.T) {
	for _, dir := range []string{".cargo", "zizmor-cargo-home"} {
		t.Run(dir, func(t *testing.T) {
			f := newZizmorFixture(t)
			config := fmt.Sprintf("[build]\nbuild-dir = %q\n", t.TempDir())
			f.writeFile(filepath.Join(f.cache, dir, "config.toml"), config, 0o600)
			f.mustRun("build 1")
			f.wantBuildEnvironment()
		})
	}
}

func TestZizmorReuseRebuildsALooseEntry(t *testing.T) {
	chmod := func(t *testing.T, path string, mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		loosen func(t *testing.T, entry string)
	}{
		{"0777 entry directory", func(t *testing.T, entry string) { chmod(t, entry, 0o777) }},
		{"group-writable entry directory", func(t *testing.T, entry string) { chmod(t, entry, 0o770) }},
		{"0666 binary", func(t *testing.T, entry string) { chmod(t, filepath.Join(entry, "zizmor"), 0o666) }},
		{"0666 checksum", func(t *testing.T, entry string) { chmod(t, filepath.Join(entry, zizmorSumFile), 0o666) }},
		{"swapped binary with a matching record and loose modes", func(t *testing.T, entry string) {
			marker := filepath.Join(t.TempDir(), "swapped-ran")
			script := fmt.Sprintf("#!/bin/sh\ntouch %s\necho swapped\n", marker)
			binary, sum := filepath.Join(entry, "zizmor"), filepath.Join(entry, zizmorSumFile)
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sum, fmt.Appendf(nil, "%x\n", sha256.Sum256([]byte(script))), 0o600); err != nil {
				t.Fatal(err)
			}
			chmod(t, binary, 0o777)
			chmod(t, sum, 0o666)
			chmod(t, entry, 0o777)
			t.Cleanup(func() {
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Error("the swapped binary ran")
				}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.mustRun("build 1")
			tc.loosen(t, f.entry())
			f.mustRun("build 2")
			f.mustRun("build 2")
			f.wantBuilds(2)
		})
	}
}

// An access control list can let another user write a saved entry whose mode
// bits look private. That user could put in their own binary and a record to
// match, so the run rebuilds and never runs what it found.
func TestZizmorReuseRebuildsAnEntryAnAccessControlListLetsOthersWrite(t *testing.T) {
	for _, target := range []string{".", "zizmor", zizmorSumFile} {
		t.Run(target, func(t *testing.T) {
			f := newZizmorFixture(t)
			f.mustRun("build 1")
			entry := f.entry()
			marker := filepath.Join(t.TempDir(), "swapped-ran")
			script := fmt.Sprintf("#!/bin/sh\ntouch %s\necho swapped\n", marker)
			if err := os.WriteFile(filepath.Join(entry, "zizmor"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(entry, zizmorSumFile), fmt.Appendf(nil, "%x\n", sha256.Sum256([]byte(script))), 0o600); err != nil {
				t.Fatal(err)
			}
			grantReuseWriteByACL(t, filepath.Join(entry, target))
			f.mustRun("build 2")
			f.wantBuilds(2)
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("the binary in an entry another user can write ran")
			}
		})
	}
}

// An entry the run can't remove, as when another user owns it, still never
// runs. The run builds its own each time, and its save fails with a warning.
func TestZizmorReuseRebuildsAnEntryItCantRemove(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can remove the read-only entry this test relies on")
	}
	f := newZizmorFixture(t)
	f.mustRun("build 1")
	entry := f.entry()
	marker := filepath.Join(t.TempDir(), "kept-ran")
	script := fmt.Sprintf("#!/bin/sh\ntouch %s\necho kept\n", marker)
	if err := os.WriteFile(filepath.Join(entry, "zizmor"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(entry, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(entry, 0o700); err != nil {
			t.Error(err)
		}
	})
	f.mustRun("build 2")
	f.mustRun("build 3")
	f.wantBuilds(3)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the entry the run couldn't remove ran")
	}
}

// ownedBy is a file's information with another owner, since no test can
// give a file away without root.
type ownedBy struct {
	os.FileInfo
	uid uint32
}

func (o ownedBy) Sys() any {
	stat, ok := o.FileInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	owned := *stat
	owned.Uid = o.uid
	return &owned
}

func TestRefuseSharedEntryRefusesAnotherOwner(t *testing.T) {
	r := &zizmorReuse{dir: t.TempDir()}
	path := filepath.Join(r.dir, "zizmor")
	if err := os.WriteFile(path, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.refuseSharedEntry("zizmor", info); err != nil {
		t.Fatalf("your own 0700 file gave %v, want it accepted", err)
	}
	foreign := ownedBy{FileInfo: info, uid: uint32(os.Getuid()) + 1}
	if owner, ok := fileOwner(foreign); !ok || owner == os.Getuid() {
		t.Fatalf("the borrowed file reads as owned by %d, %t, want another user", owner, ok)
	}
	if err := r.refuseSharedEntry("zizmor", foreign); err == nil || !strings.Contains(err.Error(), "isn't owned") {
		t.Fatalf("a 0700 file another user owns gave %v, want an ownership refusal", err)
	}
}

// An entry whose access control list can't be read is refused, not trusted.
// Here the file goes between the Lstat and the check, as when another run
// removes it.
func TestRefuseSharedEntryRefusesAnUnreadableACL(t *testing.T) {
	r := &zizmorReuse{dir: t.TempDir()}
	path := filepath.Join(r.dir, "zizmor")
	if err := os.WriteFile(path, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := r.refuseSharedEntry("zizmor", info); err == nil {
		t.Fatal("a 0700 file whose access control list couldn't be read was accepted, want an error")
	}
}
