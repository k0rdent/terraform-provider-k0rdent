package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

// These guides are authored directly in docs/guides and published there.
var staticGuides = []string{
	"apply-lifecycle.md", "auth-api-key.md", "auth-service-account.md", "authentication.md",
	"build-from-source.md", "cluster-type-upgrades.md", "common-issues.md", "credential-identity.md",
	"credential-reference.md", "distribution.md", "getting-started.md", "hardcoded-values.md",
	"install.md", "known-limitations.md", "local-demo.md", "migrate-initial-release.md",
	"performance.md", "quickstart.md", "release-notes-initial.md", "remote-state.md",
	"security.md", "support-matrix.md", "support.md", "upgrade-to-0-2.md",
	"walkthrough-api.md", "worker-pool-metadata.md",
}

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
	args = append([]string{"--rendered-website-dir", "rendered"}, args...)
	// #nosec G204 -- The local caller selects the executable and its arguments explicitly. Resolve pins the regular file before it is invoked directly.
	cmd := exec.CommandContext(ctx, binary, append([]string{"generate", "--provider-dir", work}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	return publishGeneratedDocs(filepath.Join(repo, "docs"), os.DirFS(filepath.Join(work, "rendered")))
}

func publishGeneratedDocs(dir string, rendered fs.FS) error {
	if _, err := fs.Stat(rendered, "index.md"); err != nil {
		return fmt.Errorf("generated registry index: %w", err)
	}
	docs, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer docs.Close()
	for _, name := range staticGuides {
		page := "guides/" + name
		if _, err := fs.Stat(docs.FS(), page); err != nil {
			return fmt.Errorf("static registry guide: %w", err)
		}
		if _, err := fs.Stat(rendered, page); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return err
			}
			return fmt.Errorf("static registry guide %s also has a template", page)
		}
	}
	if err := clearGeneratedDocs(docs); err != nil {
		return err
	}
	return os.CopyFS(dir, rendered)
}

func clearGeneratedDocs(docs *os.Root) error {
	// Match the output paths managed by tfplugindocs, preserving the static guides.
	for _, name := range []string{"actions", "data-sources", "ephemeral-resources", "functions", "index.md", "list-resources", "resources", "state-stores"} {
		if err := docs.RemoveAll(name); err != nil {
			return err
		}
	}
	guides, err := fs.ReadDir(docs.FS(), "guides")
	if err != nil {
		return err
	}
	for _, guide := range guides {
		if !slices.Contains(staticGuides, guide.Name()) {
			if err := docs.RemoveAll(filepath.Join("guides", guide.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
