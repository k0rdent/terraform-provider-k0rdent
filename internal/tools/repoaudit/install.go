package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

type auditArchive struct {
	url, filename, sha string
}

func (a auditSystem) install(tool string) (string, error) {
	if tool == workflowAuditTool {
		return a.buildZizmor()
	}
	packages := map[string]string{
		"gitleaks": "github.com/zricethezav/gitleaks/v8",
		gosecAudit: "github.com/securego/gosec/v2/cmd/gosec",
		osvAudit:   "github.com/google/osv-scanner/v2/cmd/osv-scanner",
	}
	if pkg := packages[tool]; pkg != "" {
		return a.buildGoTool(tool, pkg)
	}
	return "", fmt.Errorf("unknown scanner %q", tool)
}

func (a auditSystem) buildZizmor() (string, error) {
	const filename = "zizmor-1.33.1.crate"
	pin := auditArchive{
		url:      "https://static.crates.io/crates/zizmor/" + filename,
		filename: filename,
		sha:      "82f8a58633fbe8fb57b45c54ff2e1a00b055c825716dab2230c7ee86f5d2c61e",
	}
	cache, err := a.openCache()
	if err != nil {
		return "", err
	}
	defer cache.Close()
	archive, err := a.verifiedArchive(pin, cache)
	if err != nil {
		return "", err
	}
	// #nosec G204 -- extract the checksum-verified crate into this run's private directory.
	unpack := exec.Command("tar", "-xzf", "-", "-C", a.temp, "--strip-components=1")
	unpack.Stdin = bytes.NewReader(archive)
	if code, err := a.command(unpack); code != 0 || err != nil {
		return "", errors.New("couldn't unpack the zizmor crate")
	}
	if err := a.copyZizmorBuildFiles(); err != nil {
		return "", err
	}
	// #nosec G204 G702 -- Cargo reads the verified crate and tracked lock in the private directory and installs there.
	build := exec.Command("cargo", "install", "--locked", "--no-track", "--bin", "zizmor", "--path", ".", "--root", a.temp)
	a.root = a.temp
	build.Env = slices.DeleteFunc(os.Environ(), func(value string) bool {
		key, _, _ := strings.Cut(value, "=")
		return slices.Contains([]string{"GH_TOKEN", "GITHUB_TOKEN", "ZIZMOR_GITHUB_TOKEN", "RUSTUP_TOOLCHAIN"}, key)
	})
	if code, err := a.command(build); code != 0 || err != nil {
		return "", fmt.Errorf("couldn't build zizmor with the pinned Rust toolchain: exit %d: %v", code, err)
	}
	return filepath.Join(a.temp, "bin", "zizmor"), nil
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
	build := exec.Command("go", "-C", filepath.Join("ci", tool), "build", "-mod=readonly", "-trimpath", "-o", binary, pkg) // #nosec G204 G702 -- install selects the tracked tool module and package, and the output is in this run's private directory.
	build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOTOOLCHAIN=go"+strings.TrimSpace(string(version)))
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
		// #nosec G703 -- TOOLS_BIN is the operator's explicit cache root. Archive access is scoped to the opened root.
		if err := os.MkdirAll(override, 0o750); err != nil {
			return nil, err
		}
		return os.OpenRoot(override)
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

func (a auditSystem) verifiedArchive(pin auditArchive, cache *os.Root) ([]byte, error) {
	payload, err := cache.ReadFile(pin.filename)
	if err == nil {
		return payload, pin.verify(pin.filename, payload)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	private, err := os.OpenRoot(a.temp)
	if err != nil {
		return nil, err
	}
	defer private.Close()
	dst := filepath.Join(a.temp, pin.filename)
	// #nosec G204 -- curl receives the pinned release URL and writes the fixed archive name inside the private directory.
	download := exec.Command("curl", "-fsSL", "--retry", "3", "-o", dst, "--", pin.url)
	if code, commandErr := a.command(download); code != 0 || commandErr != nil {
		return nil, fmt.Errorf("couldn't download %s", pin.filename)
	}
	payload, err = private.ReadFile(pin.filename)
	if err != nil {
		return nil, err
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
