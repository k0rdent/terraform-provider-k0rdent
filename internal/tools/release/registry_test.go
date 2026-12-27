package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryInstallPinsBothCleanCLIs(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TF_PLUGIN_CACHE_DIR", "forbidden")
	t.Setenv("TF_CLI_CONFIG_FILE", "forbidden")
	t.Setenv("TF_CLI_ARGS_init", "forbidden")
	calls := filepath.Join(bin, "calls")
	shim := func(cli, host, version string) {
		//lintignore:AT004 // This string is a shell shim that prints a dependency lock file, not a Terraform configuration.
		script := fmt.Sprintf(`#!/bin/sh
set -eu
test "$1" = init
test -z "${TF_CLI_ARGS_init-}${TF_PLUGIN_CACHE_DIR-}"
test "$TF_CLI_CONFIG_FILE" != forbidden
test ! -e .terraform.lock.hcl
grep -F '"%[1]s/k0rdent/k0rdent"' main.tf
grep -F '"= 0.2.0-rc.1"' main.tf
echo "$PWD" >> %[2]q
echo 'provider "%[1]s/k0rdent/k0rdent" {
  version = "%[3]s"
}' >.terraform.lock.hcl
`, host, calls, version)
		if err := os.WriteFile(filepath.Join(bin, cli), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const version = "0.2.0-rc.1"
	shim("terraform", "registry.terraform.io", version)
	shim("tofu", "registry.opentofu.org", version)
	check := func(v string) int {
		var log bytes.Buffer
		code := run([]string{"registry-install", v}, environ(os.Environ()), &log, &log)
		t.Log(log.String())
		return code
	}
	if check("latest") == 0 || check(version) != 0 {
		t.Fatal("expected only the exact pin to install")
	}
	raw, err := os.ReadFile(calls)
	dirs := strings.Fields(string(raw))
	if err != nil || len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Fatalf("install dirs: %q, %v", raw, err)
	}
	shim("terraform", "registry.terraform.io", "0.1.0")
	if check(version) == 0 {
		t.Fatal("accepted another version")
	}
	if raw, err = os.ReadFile(calls); err != nil || len(strings.Fields(string(raw))) != 4 {
		t.Fatal("missing second CLI after failure")
	}
}
