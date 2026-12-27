package main

import (
	"bytes"
	"debug/buildinfo"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/internal/gosecbuild"
)

const (
	gosecName       = "gosec"
	staticcheckName = "staticcheck"
	lintName        = "golangci-lint"
	vulnName        = "govulncheck"
	allPackages     = "./..."
	lintPackage     = "github.com/golangci/golangci-lint/v2/cmd/golangci-lint"
	vulnPackage     = "golang.org/x/vuln/cmd/govulncheck"
)

type scanner struct {
	name, module, command, version string
	parse                          func([]byte) ([]string, error)
}

func (m method) sourceScanners() []scanner {
	return []scanner{
		{name: gosecName, module: "ci/gosec", command: "github.com/securego/gosec/v2/cmd/gosec", parse: gosecFindings},
		{name: staticcheckName, module: "ci/staticcheck", command: "honnef.co/go/tools/cmd/staticcheck", parse: staticcheckFindings},
		{name: lintName, command: lintPackage, version: m.lint, parse: lintFindings},
	}
}

type installedScanner struct{ name, path string }

func (s scanner) install(tree, temp, version string) (installedScanner, string, error) {
	binary := filepath.Join(temp, s.name)
	var cmd *exec.Cmd
	switch {
	case s.module != "":
		var err error
		cmd, err = measureBuild(filepath.Join(tree, s.module), version, s.command, binary)
		if err != nil {
			return installedScanner{}, "", err
		}
	case s.version != "":
		pkg, err := installPackage(s.command, s.version)
		if err != nil {
			return installedScanner{}, "", err
		}
		// #nosec G204 -- installPackage allows two scanner packages and checks the full semantic version. configureGo checks the selected Go path is an absolute regular file.
		cmd = configureGo(exec.Command("go", "install", "-trimpath", pkg), tree, version)
		cmd.Env = append(cmd.Environ(), "GOBIN="+temp)
	default:
		return installedScanner{}, "", fmt.Errorf("missing pin for %s", s.name)
	}
	if s.name == gosecName {
		if err := gosecbuild.Prepare(cmd, temp); err != nil {
			return installedScanner{}, "", fmt.Errorf("prepare gosec: %w", err)
		}
	}
	if _, err := output(cmd); err != nil {
		return installedScanner{}, "", fmt.Errorf("install %s: %w", s.name, err)
	}
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		return installedScanner{}, "", err
	}
	if info.Path != s.command || info.Main.Version == "" || (s.version != "" && info.Main.Version != s.version) {
		return installedScanner{}, "", fmt.Errorf("unexpected %s build identity: %s %s", s.name, info.Path, info.Main.Version)
	}
	return installedScanner{name: s.name, path: binary}, info.Main.Version + " " + info.GoVersion, nil
}

func (s installedScanner) sourceArgs() ([]string, error) {
	switch s.name {
	case gosecName:
		return []string{"-concurrency=1", "-nosec", "-fmt", "json", allPackages}, nil
	case staticcheckName:
		return []string{"-show-ignored", "-f", "json", allPackages}, nil
	case lintName:
		return []string{"run", "--config=" + lintConfig, "--allow-parallel-runners", "--disable=nolintlint", "--max-issues-per-linter=0",
			"--max-same-issues=0", "--show-stats=false", "--output.text.path=", "--output.json.path=stdout", allPackages}, nil
	default:
		return nil, fmt.Errorf("no source scan for %q", s.name)
	}
}

func runScanner(tree, version string, cmd *exec.Cmd, accepted ...int) ([]byte, error) {
	if err := execpath.CheckBuilt(cmd.Path); err != nil {
		return nil, err
	}
	cmd.Dir = tree
	cmd.Env = goEnvironment(cmd.Environ(), version)
	targetLinux(cmd)
	return output(cmd, accepted...)
}

func (s scanner) scan(tree, temp, version string) ([]string, string, error) {
	binary, identity, err := s.install(tree, temp, version)
	if err != nil {
		return nil, "", err
	}
	files, err := s.scanSource(tree, binary, version)
	return files, identity, err
}

// lintConfig is the repository's golangci-lint configuration with the
// generated-file exclusion turned off, so the generated client is graded like
// every other bucket. It sits next to the original so relative paths still resolve.
const lintConfig = ".golangci.measure.yml"

func (s scanner) scanSource(tree string, binary installedScanner, version string) ([]string, error) {
	args, err := binary.sourceArgs()
	if err != nil {
		return nil, err
	}
	if s.name == lintName {
		cleanup, configErr := writeLintConfig(tree)
		if configErr != nil {
			return nil, configErr
		}
		defer cleanup()
	}
	// #nosec G204 -- install checks the scanner’s Go build identity. sourceArgs selects fixed flags for that scanner and runScanner checks the built path and mode.
	raw, err := runScanner(tree, version, exec.Command(binary.path, args...), 1)
	if err != nil {
		return nil, err
	}
	return s.parse(raw)
}

type vulnerabilityEvent struct {
	Config *struct {
		Mode  string `json:"scan_mode"`
		Level string `json:"scan_level"`
	}
	Finding *struct {
		OSV   string
		Trace []struct{ Function string }
	}
}

func reachableVulnerabilities(raw []byte) (int, error) {
	configured := false
	ids, err := decodeStream(raw, func(event vulnerabilityEvent) (string, error) {
		if event.Config != nil {
			configured = event.Config.Mode == "binary" && event.Config.Level == "symbol"
		}
		if f := event.Finding; f != nil && len(f.Trace) > 0 && f.Trace[0].Function != "" {
			return f.OSV, nil
		}
		return "", nil
	})
	if err != nil {
		return 0, err
	}
	if !configured {
		return 0, errors.New("govulncheck did not report a binary symbol scan")
	}
	distinct := make(map[string]bool)
	for _, id := range ids {
		distinct[id] = true
	}
	return len(distinct), nil
}

func (m method) scanBinary(tree, temp string) (int, string, error) {
	s := scanner{name: vulnName, command: vulnPackage, version: m.vuln}
	binary, identity, err := s.install(tree, temp, m.goVersion)
	if err != nil {
		return 0, "", err
	}
	if dbErr := validateVulnerabilityDB(m.vulnDB); dbErr != nil {
		return 0, "", dbErr
	}
	provider := filepath.Join(temp, "provider-binary")
	build, err := measureBuild(tree, m.goVersion, ".", provider)
	if err != nil {
		return 0, "", err
	}
	targetLinux(build)
	if _, buildErr := output(build); buildErr != nil {
		return 0, "", buildErr
	}
	// #nosec G204 -- install checks the govulncheck build identity. validateVulnerabilityDB requires an HTTPS URL and the provider binary path follows the fixed binary-scan flags.
	raw, err := runScanner(tree, m.goVersion, exec.Command(binary.path, "-db", m.vulnDB, "-mode=binary", "-json", provider))
	if err != nil {
		return 0, identity, err
	}
	total, err := reachableVulnerabilities(raw)
	return total, identity, err
}

func validateVulnerabilityDB(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !hasVulnerabilityDBURLShape(u) || strings.ContainsAny(raw, "$ \t\r\n") {
		return errors.New("GOVULNCHECK_DB must be an absolute HTTPS URL without credentials, query or fragment")
	}
	return nil
}

func hasVulnerabilityDBURLShape(u *url.URL) bool {
	absoluteHTTPS := u.Scheme == "https" && u.Hostname() != ""
	hasQuery := u.RawQuery != "" || u.ForceQuery
	return absoluteHTTPS && u.User == nil && !hasQuery && u.Fragment == ""
}

func writeLintConfig(tree string) (func(), error) {
	root, err := os.OpenRoot(tree)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := root.ReadFile(".golangci.yml")
	if err != nil {
		return nil, err
	}
	const lax = "generated: lax"
	if !bytes.Contains(raw, []byte(lax)) {
		return nil, fmt.Errorf(".golangci.yml has no %q setting to turn off", lax)
	}
	raw = bytes.Replace(raw, []byte(lax), []byte("generated: disable"), 1)
	if err := root.WriteFile(lintConfig, raw, 0o600); err != nil {
		return nil, err
	}
	return func() { _ = os.Remove(filepath.Join(tree, lintConfig)) }, nil
}
