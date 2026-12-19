package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Lengths keep boundaries unambiguous even for binary files and environment
// values with newlines. Only the final digest becomes a directory name.
type inputHash struct{ hash.Hash }

func (h inputHash) add(fields ...string) {
	for _, field := range fields {
		fmt.Fprintf(h, "%d\n%s", len(field), field)
	}
}

func (h inputHash) digest() string {
	return hex.EncodeToString(h.Sum(nil))
}

// Reuse follows Cargo's freshness checks. The key covers the pin, lock,
// environment, Cargo configuration, Rust toolchain, linker, macOS SDK path
// and version, and extracted registry packages. Run make zizmor-clean after
// changes Cargo doesn't track, such as SDK contents, native tools a build
// script runs (ar or CMake), or other files it reads.
type zizmorInputs struct {
	base    string
	locked  map[string]bool
	sources map[string]string
}

// A nil result means Cargo must build without looking up or saving a copy.
func (a auditSystem) zizmorBuildInputs(pin auditArchive, build *exec.Cmd) (*zizmorInputs, error) {
	private, err := os.OpenRoot(a.temp)
	if err != nil {
		return nil, err
	}
	defer private.Close()
	lock, err := private.ReadFile("Cargo.lock")
	if err != nil {
		return nil, err
	}
	toolchain, err := private.ReadFile("rust-toolchain.toml")
	if err != nil {
		return nil, err
	}
	locked, err := lockedPackages(lock, pin.filename)
	if err != nil {
		return nil, err
	}
	h := inputHash{sha256.New()}
	h.add(zizmorReuseLabel, pin.filename, pin.sha, string(lock), string(toolchain))
	// The private target, build and temp paths vary per run. Hash their
	// stable layout, along with every caller variable and the shared home.
	for _, entry := range build.Env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "CARGO_TARGET_DIR", "CARGO_BUILD_BUILD_DIR", "TMPDIR":
			entry = strings.Replace(entry, build.Dir, "$BUILD", 1)
		}
		h.add("env", entry)
	}
	var settings cargoSettings
	if err := h.cargoConfigs(build.Dir, a.cargoHome, &settings); err != nil {
		return nil, err
	}
	if locked == nil || settings.replacesSources {
		return nil, nil
	}
	if err := h.rustToolchain(build, a.stderr); err != nil {
		return nil, err
	}
	if err := h.nativeToolchain(build, settings, a.cargoHome); err != nil {
		return nil, err
	}
	return &zizmorInputs{base: h.digest(), locked: locked}, nil
}

const rustCompiler = "rustc"

// Probe from the pinned directory with the install environment. Run the
// version probes first so rustup can install a missing toolchain.
func (h inputHash) rustToolchain(build *exec.Cmd, stderr io.Writer) error {
	if build.Err != nil {
		return build.Err
	}
	for _, cmd := range []*exec.Cmd{exec.Command("cargo", "-V"), exec.Command(rustCompiler, "-vV")} {
		cmd.Dir, cmd.Env, cmd.Stderr = build.Dir, build.Env, stderr
		version, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("couldn't run %s with the pinned Rust toolchain: %w", cmd, err)
		}
		h.add(cmd.Args[0], string(version))
		if err := h.program(cmd.Path); err != nil {
			return err
		}
		if err := h.rustupTarget(cmd, cmd.Args[0]); err != nil {
			return err
		}
	}
	return h.rustupSettings(build.Dir)
}

// rustup installs its proxies as symlinks or hard links. Hash the selected
// executable as well as the proxy, even when both versions stayed the same.
func (h inputHash) rustupTarget(cmd *exec.Cmd, name string) error {
	path, err := filepath.EvalSymlinks(cmd.Path)
	if err != nil {
		return err
	}
	rustup := filepath.Join(filepath.Dir(path), "rustup")
	proxy, err := os.Stat(path)
	if err != nil {
		return err
	}
	tool, err := os.Stat(rustup)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !os.SameFile(proxy, tool) {
		return err
	}
	which := rustupWhich(rustup, name)
	which.Dir, which.Env, which.Stderr = cmd.Dir, cmd.Env, cmd.Stderr
	out, err := which.Output()
	if err != nil {
		return fmt.Errorf("rustup which %s: %w", name, err)
	}
	return h.program(strings.TrimSpace(string(out)))
}

// Use the verified sibling of the proxy even if PATH names another rustup.
func rustupWhich(path, name string) *exec.Cmd {
	if name == rustCompiler {
		return exec.Command(path, "which", rustCompiler)
	}
	return exec.Command(path, "which", "cargo")
}

func (h inputHash) rustupSettings(dir string) error {
	home := os.Getenv("RUSTUP_HOME")
	if home == "" {
		home = filepath.Join(os.Getenv("HOME"), ".rustup")
	}
	if !filepath.IsAbs(home) {
		home = filepath.Join(dir, home)
	}
	path := filepath.Join(home, "settings.toml")
	data, err := readConfigFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	h.add("rustup", path, string(data))
	return nil
}

// Follow configuration links as Cargo and rustup do, then open the file
// relative to the resolved directory.
func readConfigFile(path string) ([]byte, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(filepath.Dir(resolved))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.ReadFile(filepath.Base(resolved))
}

func (h inputHash) program(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	h.add("program", path, resolved)
	return h.file(os.DirFS(filepath.Dir(resolved)), filepath.Base(resolved), make([]byte, 64<<10))
}

func (h inputHash) file(dir fs.FS, path string, buf []byte) error {
	info, err := fs.Stat(dir, path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("zizmor build input %s isn't a regular file", path)
	}
	f, err := dir.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fmt.Fprintf(h, "%o\n%d\n", info.Mode().Perm(), info.Size())
	// Use the same buffer across thousands of small dependency files.
	n, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf)
	if err == nil && n != info.Size() {
		return fmt.Errorf("%s changed size while hashing zizmor inputs", path)
	}
	return err
}

// Only the pinned crate itself may omit its source. Return nil for any
// dependency we can't find by name and version under registry/src.
func lockedPackages(data []byte, crate string) (map[string]bool, error) {
	var lock struct {
		Package []struct{ Name, Version, Source string }
	}
	if err := toml.Unmarshal(data, &lock); err != nil {
		// The TOML lexer can format end of input as a NUL character.
		var parse toml.ParseError
		if errors.As(err, &parse) {
			return nil, fmt.Errorf("failed to parse lock file ci/zizmor/Cargo.lock at line %d", parse.Position.Line)
		}
		return nil, fmt.Errorf("failed to parse lock file ci/zizmor/Cargo.lock: %w", err)
	}
	locked := make(map[string]bool)
	for _, pkg := range lock.Package {
		name := pkg.Name + "-" + pkg.Version
		if pkg.Source == "" && name+".crate" == crate {
			continue
		}
		if !strings.HasPrefix(pkg.Source, "registry+") && !strings.HasPrefix(pkg.Source, "sparse+") {
			return nil, nil
		}
		locked[name] = true
	}
	return locked, nil
}

func (inputs *zizmorInputs) key(home string) (string, error) {
	sources, err := inputs.packageHashes(filepath.Join(home, "registry", "src"))
	if err != nil {
		return "", err
	}
	for path, digest := range inputs.sources {
		if sources[path] != digest {
			return "", fmt.Errorf("zizmor dependency %s changed during the build", path)
		}
	}
	inputs.sources = sources
	h := inputHash{sha256.New()}
	h.add(inputs.base)
	for _, path := range slices.Sorted(maps.Keys(sources)) {
		h.add(path, sources[path])
	}
	return h.digest(), nil
}

// Match every registry's extracted name-version directories against the
// lock. A new Cargo home may have no registry or only some packages yet.
func (inputs zizmorInputs) packageHashes(src string) (map[string]string, error) {
	sources := make(map[string]string)
	registries, err := os.ReadDir(src)
	if errors.Is(err, os.ErrNotExist) {
		return sources, nil
	}
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 64<<10)
	for _, registry := range registries {
		if !registry.IsDir() {
			continue
		}
		dir := filepath.Join(src, registry.Name())
		packages, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, pkg := range packages {
			if !inputs.locked[pkg.Name()] {
				continue
			}
			path := filepath.Join(dir, pkg.Name())
			digest, err := packageHash(path, buf)
			if err != nil {
				return nil, err
			}
			sources[path] = digest
		}
	}
	return sources, nil
}

func packageHash(dir string, buf []byte) (string, error) {
	h := inputHash{sha256.New()}
	root := os.DirFS(dir)
	err := fs.WalkDir(root, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		h.add(path, entry.Type().String())
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(filepath.Join(dir, path))
			if err != nil {
				return err
			}
			h.add(target)
		}
		return h.file(root, path, buf)
	})
	return h.digest(), err
}
