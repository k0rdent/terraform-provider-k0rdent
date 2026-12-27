package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func generate(ctx context.Context, tool string, args []string) error {
	binary, err := execpath.Resolve(tool)
	if err != nil {
		return err
	}
	repo, err := os.Getwd()
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "registry-templates-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	// tfplugindocs publishes every file in its template tree. Leave the
	// supplemental partials for docsections, which renders them with schema data.
	templates := filepath.Join(work, "templates")
	if err := os.CopyFS(templates, os.DirFS("templates")); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(templates, "_partials")); err != nil {
		return err
	}
	for _, name := range []string{"docs", "examples", "internal"} {
		if err := os.Symlink(filepath.Join(repo, name), filepath.Join(work, name)); err != nil {
			return err
		}
	}
	// #nosec G204 -- The local caller selects the executable and its arguments explicitly. Resolve pins the regular file before it is invoked directly.
	cmd := exec.CommandContext(ctx, binary, append([]string{"generate", "--provider-dir", work}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
