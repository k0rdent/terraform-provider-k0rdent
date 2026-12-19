package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func registryInstall(args []string, stdout, stderr *cliout.Writer) int {
	if len(args) != 1 || !semver.MatchString("v"+args[0]) {
		stderr.Println("usage: release registry-install VERSION (exact version without v)")
		return 2
	}
	status := 0
	for _, check := range []struct{ cli, host string }{{"terraform", "registry.terraform.io"}, {"tofu", "registry.opentofu.org"}} {
		source := check.host + "/k0rdent/k0rdent"
		if err := installPinnedProvider(check.cli, source, args[0]); err != nil {
			stderr.Printf("FAIL %s %s %s: %v\n", check.cli, source, args[0], err)
			status = 1
		} else {
			stdout.Printf("PASS %s %s %s\n", check.cli, source, args[0])
		}
	}
	return status
}

func installPinnedProvider(cli, source, version string) error {
	dir, err := os.MkdirTemp("", "registry-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	config := fmt.Sprintf(`terraform {
  required_providers {
    k0rdent = {
      source  = %q
      version = %q
    }
  }
}
`, source, "= "+version)
	if err = os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0o600); err != nil {
		return err
	}
	rc := filepath.Join(dir, "direct.tfrc")
	if err = os.WriteFile(rc, []byte("provider_installation {\n  direct {}\n}\n"), 0o600); err != nil {
		return err
	}
	cmd := exec.Command(cli, "init", "-input=false", "-no-color")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "TF_CLI_CONFIG_FILE=" + rc, "CHECKPOINT_DISABLE=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("init: %w: %s", err, out)
	}
	const lockName = ".terraform.lock.hcl"
	root, err := os.OpenRoot(dir)
	if err != nil {
		return releaseOpenError(dir, lockName, err)
	}
	defer root.Close()
	lock, err := root.ReadFile(lockName)
	if err != nil {
		return releaseOpenError(dir, lockName, err)
	}
	// This clean module has a single provider and no other dependencies.
	if !strings.Contains(string(lock), fmt.Sprintf("provider %q {", source)) ||
		!regexp.MustCompile(`(?m)^\s*version\s*=\s*"`+regexp.QuoteMeta(version)+`"\s*$`).Match(lock) {
		return fmt.Errorf("lock file did not select %s %s", source, version)
	}
	return nil
}

func releaseOpenError(dir, name string, err error) error {
	if failure, ok := errors.AsType[*os.PathError](err); ok && (failure.Op == "open" || failure.Op == "openat") {
		return &os.PathError{Op: "open", Path: filepath.Join(dir, name), Err: failure.Err}
	}
	return err
}
