//go:build unix && !aix && !solaris

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHardwareCasesShareMintPacing(t *testing.T) {
	var mu sync.Mutex
	var first time.Time
	token := hardwareQuotaHTTP(t, "3")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			mu.Lock()
			defer mu.Unlock()
			if !first.IsZero() && time.Since(first) < 6*time.Second {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			first = time.Now()
		}
		token.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	cfg := append(os.Environ(),
		"RELEASE_MINT_TEST_ENDPOINT="+server.URL,
		"K0RDENT_RELEASE_MINT_FILE="+filepath.Join(t.TempDir(), "hardware-mints"),
		"K0RDENT_RELEASE_MINT_HOST="+strings.TrimPrefix(server.URL, "http://"))
	results := make(chan error, 2)
	for _, mode := range []string{"driver", "child"} {
		go func() {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHardwareMintPacingHelper$")
			cmd.Env = append(cfg[:len(cfg):len(cfg)], "RELEASE_MINT_MODE="+mode)
			out, err := cmd.CombinedOutput()
			if err != nil {
				err = errors.Join(err, errors.New(string(out)))
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Errorf("hardware child failed: %v", err)
		}
	}
}

func TestHardwareMintPacingHelper(t *testing.T) {
	endpoint := os.Getenv("RELEASE_MINT_TEST_ENDPOINT")
	if endpoint == "" {
		return
	}
	settings := hardwarePreflightEnv(endpoint, endpoint)
	if os.Getenv("RELEASE_MINT_MODE") == "driver" {
		for _, key := range []string{"K0RDENT_RELEASE_MINT_FILE", "K0RDENT_RELEASE_MINT_HOST"} {
			settings[key] = os.Getenv(key)
			t.Setenv(key, "")
		}
	}
	d := &hardwareReleaseDriver{do: settings}
	d.do[hardwareNodeBudget] = "3"
	if _, err := d.client(); err != nil {
		t.Fatal(err)
	}
	if err := d.requireQuotaCap(t.Context()); err != nil {
		t.Fatal(err)
	}
}
