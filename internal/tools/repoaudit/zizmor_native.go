package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

func (h inputHash) nativeToolchain(build *exec.Cmd, settings cargoSettings, cargoHome string) error {
	// Cargo can select a linker per target. Hash the default as well as
	// the configured programs so an unrelated target can't hide a cc change.
	if err := h.configProgram("", "cc"); err != nil {
		return err
	}
	if err := h.sysroot(build, settings.compiler); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		return h.macSDK(build, settings.sdkRoot, cargoHome)
	}
	return nil
}

func probeOutput(build, cmd *exec.Cmd) (string, error) {
	cmd.Dir = build.Dir
	if cmd.Env == nil {
		cmd.Env = build.Env
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("couldn't run %s: %w", cmd, err)
	}
	value := strings.TrimSpace(string(out))
	if value == "" {
		return "", fmt.Errorf("%s returned no output", cmd)
	}
	return value, nil
}

func (h inputHash) sysroot(build *exec.Cmd, compiler string) error {
	if compiler == "" {
		compiler = rustCompiler
	}
	root, err := probeOutput(build, exec.Command(compiler, "--print", "sysroot"))
	if err != nil {
		return err
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("%s reported a relative sysroot %q", compiler, root)
	}
	h.add("sysroot", root)
	// Track path, size and mtime as Cargo does for local files.
	// We don't hash the contents of compiler libraries or target rlibs.
	lib := os.DirFS(filepath.Join(root, "lib"))
	return fs.WalkDir(lib, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := fs.Stat(lib, path)
		if err != nil {
			return err
		}
		h.add(path, strconv.FormatInt(info.Size(), 10), strconv.FormatInt(info.ModTime().UnixNano(), 10))
		return nil
	})
}

func (h inputHash) macSDK(build *exec.Cmd, sdkRoot, cargoHome string) error {
	// xcrun caches SDK queries in TMPDIR. Only these two queries use
	// the checked Cargo home so a new build tree doesn't discard that cache.
	env := append(build.Env, "TMPDIR="+cargoHome)
	// The build filters inherited SDKROOT, but Cargo can set it for rustc.
	if sdkRoot != "" {
		env = append(env, "SDKROOT="+sdkRoot)
	}
	for _, cmd := range []*exec.Cmd{exec.Command("xcrun", "--show-sdk-path"), exec.Command("xcrun", "--show-sdk-version")} {
		cmd.Env = env
		value, err := probeOutput(build, cmd)
		if err != nil {
			return err
		}
		h.add(cmd.Args[1], value)
	}
	return nil
}
