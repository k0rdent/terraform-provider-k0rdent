package realapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var fixtureSecretKey = regexp.MustCompile(`(?i)(authorization|credential|secret|token|password|api.?key|kubeconfig)`)

func captureLiveFixtures(ctx context.Context, o *output, repo string) error {
	if os.Getenv("FIXTURE_CAPTURE_CONFIRM") != "1" {
		return fail("set FIXTURE_CAPTURE_CONFIRM=1 after supplying a human-approved target")
	}
	c, err := readLiveConfig(true)
	if err != nil {
		return err
	}
	if c.region == "" {
		return fail("%s is required to capture cluster types", envVar("REGION"))
	}
	dir := os.Getenv("FIXTURE_DIR")
	if dir == "" {
		dir = filepath.Join(repo, ".conformance", "fixtures", time.Now().UTC().Format("20060102T150405Z"))
	}
	root, err := openFixtureDir(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	api, err := client(c.endpoint, c.cred)
	if err != nil {
		return err
	}
	capture := func(name string, call func(context.Context) (*http.Response, error)) error {
		raw, captureErr := get(ctx, call)
		if captureErr != nil {
			return captureErr
		}
		return writeRedactedFixture(root, name, raw)
	}
	if captureErr := capture("regions.json", func(ctx context.Context) (*http.Response, error) {
		return api.ListRegions(ctx)
	}); captureErr != nil {
		return fmt.Errorf("capture regions: %w", captureErr)
	}
	if captureErr := capture("cluster-types.json", func(ctx context.Context) (*http.Response, error) {
		return api.ListClusterTypes(ctx, c.region, nil)
	}); captureErr != nil {
		return fmt.Errorf("capture cluster types: %w", captureErr)
	}
	manifest, err := json.MarshalIndent(map[string]string{
		"target":              "live",
		"endpoint":            c.endpoint,
		"region":              c.region,
		"credential_identity": "configured (redacted)",
		"request_bodies":      "not captured",
		"redaction":           "credential, bearer, and kubeconfig fields removed",
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := publishFixture(root, "manifest.json", append(manifest, '\n')); err != nil {
		return err
	}
	o.good("wrote redacted read-only fixtures to %s", dir)
	return nil
}

func openFixtureDir(dir string) (*os.Root, error) {
	dir = filepath.Clean(dir)
	ancestor := filepath.Dir(dir)
	for {
		root, err := os.OpenRoot(ancestor)
		if err == nil {
			defer func() { _ = root.Close() }()
			rel, relErr := filepath.Rel(ancestor, dir)
			if relErr != nil {
				return nil, relErr
			}
			if mkdirErr := root.MkdirAll(rel, 0o700); mkdirErr != nil {
				return nil, mkdirErr
			}
			return prepareFixtureRoot(root, rel)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return nil, err
		}
		ancestor = parent
	}
}

func prepareFixtureRoot(parent *os.Root, name string) (*os.Root, error) {
	entry, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !entry.IsDir() {
		return nil, fmt.Errorf("fixture destination %q must be a directory, with no symbolic link at the destination", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	held, err := root.Stat(".")
	if err != nil || !os.SameFile(entry, held) {
		_ = root.Close()
		return nil, fmt.Errorf("fixture destination %q changed while opening it", name)
	}
	if err := root.Chmod(".", 0o700); err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

func writeRedactedFixture(root *os.Root, name string, raw []byte) error {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("fixture response must contain exactly one JSON value")
	}
	redacted, err := json.MarshalIndent(redactFixture(value, ""), "", "  ")
	if err != nil {
		return err
	}
	return publishFixture(root, name, append(redacted, '\n'))
}

func publishFixture(root *os.Root, name string, content []byte) (err error) {
	temporary := ".fixture-" + rand.Text()
	file, err := root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		removeErr := root.Remove(temporary)
		if !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	_, err = file.Write(content)
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	return root.Rename(temporary, name)
}

func redactFixture(value any, key string) any {
	if fixtureSecretKey.MatchString(key) {
		return "[REDACTED]"
	}
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			value[key] = redactFixture(child, key)
		}
	case []any:
		for i, child := range value {
			value[i] = redactFixture(child, "")
		}
	}
	return value
}
