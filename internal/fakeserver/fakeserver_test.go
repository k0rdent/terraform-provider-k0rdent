package fakeserver

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An owned fake ends when the process that started it does, however that
// process ends. Closing its stdin is what the end of this process does, so a
// fake that outlives it can't be left behind by a killed or timed-out run.
func TestAnOwnedFakeEndsWithItsCaller(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin, err := Build(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "fake.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	fake, err := Start(Options{Bin: bin, SecretsFile: filepath.Join(dir, "secrets"), URLFile: filepath.Join(dir, "url"), Log: log, Detach: true, Owned: true})
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { _, err := fake.cmd.Process.Wait(); exited <- err }()
	if err := fake.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the fake kept running after its caller's end of stdin closed (kill: %v)", fake.cmd.Process.Kill())
	}
}
