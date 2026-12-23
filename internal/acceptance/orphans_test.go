package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

var suiteOrphans orphanCheck

// The fake advances a fixture's asynchronous teardown on reads.
func deleteFakeFixture(t *testing.T, path string) {
	t.Helper()
	switch status, body := sendFake(t, http.MethodDelete, path, ""); status {
	case http.StatusNotFound:
	case http.StatusNoContent, http.StatusAccepted, http.StatusOK:
		awaitFakeGone(t, path)
	default:
		t.Errorf("delete fixture %s: HTTP %d %s", path, status, body)
	}
}

type orphanCheck struct {
	mu   sync.Mutex
	kept map[string]struct{}
}

// keep declares the exact objects a test deliberately leaves on its fake.
func (c *orphanCheck) keep(t *testing.T, reason string, paths ...string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kept == nil {
		c.kept = make(map[string]struct{})
	}
	for _, path := range paths {
		if !strings.HasPrefix(path, "/v1/") || reason == "" {
			t.Fatalf("declaring an intentionally retained fake object needs an API path and a reason: %q", path)
		}
		t.Logf("intentionally retaining fake object %s (%s)", path, reason)
		c.kept[path] = struct{}{}
	}
}

func (c *orphanCheck) check(fake *fakeserver.Fake) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	api := isolatedAcceptanceAPI(fake.URL, harnessHTTP)
	status, body, err := api.get(ctx, "/_harness/orphans", fake.Secrets["FAKE_OWNER_TOKEN"])
	if err != nil {
		return fmt.Errorf("inspect fake for orphans: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("inspect fake for orphans: HTTP %d", status)
	}
	var inventory struct{ Paths []string }
	if err := json.Unmarshal(body, &inventory); err != nil {
		return fmt.Errorf("decode fake orphan inventory: %w", err)
	}
	if inventory.Paths == nil {
		return fmt.Errorf("fake orphan inventory is missing its path list")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	var orphans []string
	for _, path := range inventory.Paths {
		if _, declared := c.kept[path]; !declared {
			orphans = append(orphans, path)
		}
	}
	if len(orphans) > 0 {
		return fmt.Errorf("fake still holds %d undeclared object(s):\n  %s", len(orphans), strings.Join(orphans, "\n  "))
	}
	return nil
}
