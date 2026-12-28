//go:build unix

package acceptance

import "testing"

// TestAccKilledScale_GuardsThePoolItEmptied interrupts growth from one server
// to two on API v1.3.1. After the test empties the pool, the provider must
// refuse to grow it again.
func TestAccKilledScale_GuardsThePoolItEmptied(t *testing.T) {
	fakeOnly(t, "it names an API version of its own")
	t.Parallel()
	runKilledScale(t, "killed-scale-guard", "v1.3.1")
}
