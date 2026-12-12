package main

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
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
	if code, unpackErr := a.command(unpack); code != 0 || unpackErr != nil {
		return "", errors.New("couldn't unpack the zizmor crate")
	}
	if copyErr := a.copyZizmorBuildFiles(); copyErr != nil {
		return "", copyErr
	}
	build := zizmorCargoCommand(a.temp, a.cargoHome, os.Environ())
	a.root = a.temp
	if code, err := a.command(build); code != 0 || err != nil {
		return "", fmt.Errorf("couldn't build zizmor with the pinned Rust toolchain: exit %d: %v", code, err)
	}
	return filepath.Join(a.temp, "bin", "zizmor"), nil
}

func newZizmorBuildDir(cacheDir string) (parent, build, cargoHome string, err error) {
	parent, build, cargoHome, err = createZizmorBuildDir(cacheDir)
	if err == nil {
		err = refuseOtherUserWritableCargoPaths(build)
	}
	if err != nil {
		return "", "", "", errors.Join(err, os.RemoveAll(parent))
	}
	return parent, build, cargoHome, nil
}

func createZizmorBuildDir(cacheDir string) (parent, build, cargoHome string, err error) {
	if err = preparePrivateDirectory(cacheDir); err != nil {
		return "", "", "", err
	}
	parent, err = os.MkdirTemp(cacheDir, "repoaudit-zizmor.")
	if err != nil {
		return "", "", "", err
	}
	build, err = os.MkdirTemp(parent, "build.")
	if err != nil {
		return "", "", "", errors.Join(err, os.RemoveAll(parent))
	}
	cargoHome = filepath.Join(cacheDir, "zizmor-cargo-home")
	if err = preparePrivateDirectory(cargoHome); err != nil {
		return "", "", "", errors.Join(err, os.RemoveAll(parent))
	}
	return parent, build, cargoHome, nil
}

func preparePrivateDirectory(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	owner, ok := fileOwner(info)
	switch {
	case !info.IsDir():
		return fmt.Errorf("%s is not a directory", path)
	case !ok || owner != os.Getuid():
		return fmt.Errorf("%s is not owned by the current user", path)
	case info.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("%s has mode %04o, which lets group or other users write it", path, info.Mode().Perm())
	default:
		return nil
	}
}

func refuseOtherUserWritableCargoPaths(buildDir string) error {
	dir, err := filepath.Abs(buildDir)
	if err != nil {
		return err
	}
	for {
		if err := refuseOtherUserWritable(dir); err != nil {
			return err
		}
		if err := refuseOtherUserWritableCargoConfig(dir); err != nil {
			return err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func refuseOtherUserWritableCargoConfig(dir string) error {
	for _, name := range []string{"config.toml", "config"} {
		config := filepath.Join(dir, ".cargo", name)
		if _, err := os.Stat(config); err == nil {
			if refuseErr := refuseOtherUserWritable(config); refuseErr != nil {
				return refuseErr
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func refuseOtherUserWritable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	owner, ok := fileOwner(info)
	if !ok {
		return fmt.Errorf("can't determine the owner of %s", path)
	}
	mode := info.Mode().Perm()
	if mode&0o022 != 0 || mode&0o200 != 0 && owner != os.Getuid() && owner != 0 {
		return fmt.Errorf("%s is writable by a user other than the current user or root", path)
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
	// #nosec G204 G702 -- Cargo reads the verified crate and tracked lock in the private directory and installs there.
	build := exec.Command("cargo", "install", "--locked", "--no-track", "--bin", "zizmor", "--path", ".", "--root", buildDir)
	build.Dir = buildDir
	build.Env = slices.DeleteFunc(environment, func(value string) bool {
		key, _, _ := strings.Cut(value, "=")
		return slices.Contains([]string{"CARGO_HOME", "GH_TOKEN", "GITHUB_TOKEN", "ZIZMOR_GITHUB_TOKEN", "RUSTUP_TOOLCHAIN"}, key)
	})
	build.Env = append(build.Env, "CARGO_HOME="+cargoHome)
	return build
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

const pinnedDownloads = "ci/pinned-downloads.txt"

var cliPlatforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"}

type cliPin struct {
	name, version string
	sha256        map[string]string
}

func (c cliPin) filename(platform string) string {
	return fmt.Sprintf("%s_%s_%s.zip", c.name, c.version, platform)
}

func (c cliPin) url(platform string) string {
	if c.name == "tofu" {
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

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (a auditSystem) installCLI(args []string) (int, error) {
	if len(args) != 2 || (args[0] != "terraform" && args[0] != "tofu") {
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
	if err = repo.RemoveAll(dir); err != nil {
		return 1, err
	}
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
	defer src.Close()
	dst, err := dir.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o750)
	if err != nil {
		return err
	}
	n, copyErr := io.CopyN(dst, src, size)
	if copyErr == nil && n != size {
		copyErr = fmt.Errorf("%s is %d bytes, not %d", name, n, size)
	}
	return errors.Join(copyErr, dst.Close())
}
