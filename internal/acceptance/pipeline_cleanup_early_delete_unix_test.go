//go:build unix

package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestPipelineCleanupEarlyDeleteCopies(t *testing.T) {
	setCleanupLandscape(t, true, "https://hardware.example", "")
	for _, tc := range []struct {
		name string
		copy func(*pipelineRun) *pipelineRun
	}{
		{"original", func(p *pipelineRun) *pipelineRun { return p }},
		{"fresh directory", (*pipelineRun).freshWorkingDirectory},
		{"fresh copy", (*pipelineRun).freshCopy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := immediateCreatingCleanup(t)
			p.deleteWhileCreating = true
			p.dir = t.TempDir()
			p.engine = "registry.terraform.io"
			p.terraform = filepath.Join(p.dir, "terraform")
			p.mirror = &pipelineProviderMirror{host: p.engine, dir: p.dir}
			p.mirror.once.Do(func() {})
			installed := filepath.Join(".terraform", "providers", p.providerAddress(), pipelineProviderVersion, runtime.GOOS+"_"+runtime.GOARCH)
			stub := fmt.Sprintf(`#!/bin/sh
set -eu
test "$1" = init
printf '%%s\n' %q > .terraform.lock.hcl
mkdir -p %q
: > %q
`, p.providerAddress(), installed, filepath.Join(installed, "terraform-provider-"+provider.ProviderTypeName))
			if err := os.WriteFile(p.terraform, []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TF_ACC", "1")
			t.Setenv("TF_ACC_TERRAFORM_PATH", p.terraform)
			checkImmediateCreatingCleanup(t, tc.copy(p))
		})
	}
}
