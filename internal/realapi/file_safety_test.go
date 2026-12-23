package realapi

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestOpenRunFileUsesTheRunDirectory(t *testing.T) {
	dir := t.TempDir()
	const name = "output.log"
	f, err := openRunFile(dir, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := f.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Errorf("run file permissions = %o, want private permissions", info.Mode().Perm())
	}

	parent := t.TempDir()
	run := filepath.Join(parent, "run")
	if mkdirErr := os.Mkdir(run, 0o700); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	f, err = openRunFile(run, filepath.Join("..", name), os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err == nil {
		f.Close()
		t.Fatal("opened a file outside the run directory")
	}
}

func TestPageOfChecksTheAPIOffsetRange(t *testing.T) {
	if _, _, err := pageOf(-1); err == nil {
		t.Error("accepted a negative page offset")
	}
	off, limit, err := pageOf(math.MaxInt32)
	if err != nil {
		t.Fatal(err)
	}
	if *off != math.MaxInt32 || *limit != 100 {
		t.Errorf("page = (%d, %d), want (%d, 100)", *off, *limit, math.MaxInt32)
	}
	if strconv.IntSize > 32 {
		beyondMax := int64(math.MaxInt32) + 1
		if _, _, err := pageOf(int(beyondMax)); err == nil {
			t.Error("accepted an offset outside the API range")
		}
	}
}
