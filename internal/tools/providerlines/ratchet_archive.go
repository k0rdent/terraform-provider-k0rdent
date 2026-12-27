package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func archiveBase(ctx context.Context, dir, sha, destination string) error {
	// Keep Git's export-ignore and export-subst behavior for base snapshots.
	id, err := execpath.GitObjectID(sha)
	if err != nil {
		return err
	}
	// #nosec G204 -- GitObjectID checks the sole archive operand as a full hex ID. gitBytes pins the selected Git path to an absolute regular file and checks the archive operation.
	data, err := gitBytes(dir, exec.CommandContext(ctx, "git", "archive", id))
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	archive := tar.NewReader(bytes.NewReader(data))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read base archive: %w", err)
		}
		if err := extractBaseEntry(root, archive, header); err != nil {
			return fmt.Errorf("extract base archive entry %q: %w", header.Name, err)
		}
	}
}

func extractBaseEntry(root *os.Root, archive *tar.Reader, header *tar.Header) error {
	name := strings.TrimSuffix(header.Name, "/")
	if !archivePath(name) {
		return errors.New("unsafe archive path")
	}
	mode := header.FileInfo().Mode().Perm()
	switch header.Typeflag {
	case tar.TypeXGlobalHeader:
		// Git archives store the source commit in a global PAX record.
		return nil
	case tar.TypeDir:
		return root.MkdirAll(name, mode)
	case tar.TypeSymlink:
		if !archivePath(header.Linkname) {
			return errors.New("unsafe archive link target")
		}
		return root.Symlink(header.Linkname, name)
	case tar.TypeReg:
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, archive)
		return errors.Join(err, f.Close())
	default:
		return fmt.Errorf("unsupported archive entry type %d", header.Typeflag)
	}
}

func archivePath(name string) bool {
	return name != "" && filepath.IsLocal(name) && !strings.Contains(name, `\`) &&
		!slices.Contains(strings.Split(name, "/"), "..")
}
