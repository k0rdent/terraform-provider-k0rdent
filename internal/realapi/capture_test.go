package realapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestCaptureLiveFixtures(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, writeErr := w.Write([]byte(`{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)); writeErr != nil {
			t.Errorf("writing test response: %v", writeErr)
		}
	})
	mux.HandleFunc("GET /v1/regions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("regions authorization did not match the fixture")
		}
		w.Header().Set("Content-Type", "application/json")
		if _, writeErr := w.Write([]byte(`{"regions":[{"name":"r1","token":"region-secret","nested":{"apiKey":"nested-secret"}}]}`)); writeErr != nil {
			t.Errorf("writing test response: %v", writeErr)
		}
	})
	mux.HandleFunc("GET /v1/regions/r1/compute/cluster-types", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("cluster types authorization did not match the fixture")
		}
		w.Header().Set("Content-Type", "application/json")
		if _, writeErr := w.Write([]byte(`{"cluster_types":[{"name":"cpu","password":"type-secret"}]}`)); writeErr != nil {
			t.Errorf("writing test response: %v", writeErr)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	dir := t.TempDir()
	names := []string{"regions.json", "cluster-types.json", "manifest.json"}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(provider.EnvVar("ENDPOINT"), server.URL)
	t.Setenv(provider.EnvVar("REGION"), "r1")
	t.Setenv(provider.EnvVar("API_KEY"), "configured-secret")
	t.Setenv("FIXTURE_CAPTURE_CONFIRM", "1")
	t.Setenv("FIXTURE_DIR", dir)
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"capture-live-fixtures"}, &stdout, &stderr); code != 0 {
		t.Fatalf("capture exited %d", code)
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", name, mode)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"test-token", "region-secret", "nested-secret", "type-secret", "configured-secret"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("%s contains an unredacted fixture value", name)
			}
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("%s isn't JSON: %v", name, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "regions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"[REDACTED]"`) {
		t.Fatal("regions.json has no redaction marker")
	}
}

func TestOpenFixtureDirCreatesMissingParents(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "fixtures")
	root, err := openFixtureDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := root.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Fatalf("fixture directory mode = %04o, want 0700", mode)
	}
}

func TestFixtureDirRejectsLink(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	// Set the starting mode explicitly because the process umask can restrict Mkdir.
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "fixtures")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	root, err := openFixtureDir(link)
	if err == nil {
		_ = root.Close()
		t.Error("capture accepted a symbolic link for its fixture directory")
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("fixture validation changed the target mode to %04o", got)
	}
}

func TestFixtureWriterRejectsTrailingJSON(t *testing.T) {
	root, err := openFixtureDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	const name = "fixture.json"
	if err := writeRedactedFixture(root, name, []byte(`{"regions":[]} {}`)); err == nil {
		t.Error("fixture writer accepted two top-level JSON values")
	}
	if _, err := root.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("malformed response left a fixture on disk (stat error: %v)", err)
	}
}
