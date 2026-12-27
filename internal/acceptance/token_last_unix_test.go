//go:build unix

package acceptance

import (
	"fmt"
	"testing"
)

const (
	earlierToken = "token-last-earlier"
	laterToken   = "token-last-later"
)

// clusterChange is one cluster's settings before or after a change.
type clusterChange struct {
	version, workers, storage int
	grouped                   bool
	display, token            string
}

func (s clusterChange) config(name string) string {
	groups := "[]"
	if s.grouped {
		groups = onlyGroupA()
	}
	return formatted(fmt.Sprintf(`
resource %q "a" {
  id = "%s-sg"
}

resource %q "test" {
  id                  = %q
  cluster_type        = %q
  display_name        = %q
  storage_ceiling_gib = %d
  security_groups     = %s
%s  node_pool = {
    "workers" = { node_count = %d }
  }
}
`, securityGroupType, name, clusterType, name, inferenceVersion(s.version), s.display, s.storage, groups, tokenLine(s.token), s.workers))
}

func beforeTokenChange() clusterChange {
	return clusterChange{version: 1, workers: 2, storage: 100, display: "before", token: earlierToken}
}

func (c *cliRun) destroysCleanly(name string) {
	c.t.Helper()
	c.step("destroy", 0, "", "destroy", "-auto-approve")
	awaitFakeGone(c.t, clusterAPIPath(name))
}

// A run is killed at each write of an apply that also changes the token. The
// token goes out last, so every earlier kill leaves a state that still matches
// the cluster. After any of them, the token write included, the same apply
// recovers the cluster and a destroy works at once.

func requireToken(t *testing.T, name, want string) {
	t.Helper()
	if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; got != want {
		t.Errorf("the cluster holds token %q, want %q", got, want)
	}
}
