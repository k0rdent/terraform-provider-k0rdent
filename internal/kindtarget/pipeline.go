// Package kindtarget identifies endpoints used by local kind tests.
package kindtarget

import (
	"net/url"
	"strings"
)

// IsLocalPipeline reports whether the endpoint and context identify a local kind gateway.
func IsLocalPipeline(endpoint, kubeContext string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Port() == "" || !strings.HasPrefix(kubeContext, "kind-") {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}
