package provider

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var apiVersionSegment = regexp.MustCompile(`^v[0-9]+$`)

func hasControlCharacter(value string) bool {
	return strings.ContainsFunc(value, unicode.IsControl)
}

// canonicalEndpoint gives one spelling to endpoints that reach the same API,
// so provider aliases share reservations and locks.
func canonicalEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	u.Host = strings.ToLower(u.Host)
	defaultPort := map[string]string{"http": ":80", schemeHTTPS: ":443"}[u.Scheme]
	u.Host = strings.TrimSuffix(u.Host, defaultPort)
	return strings.TrimRight(u.String(), "/")
}

func endpointIsLoopback(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return false
	}
	return k0rdent.IsLoopbackHost(u.Hostname())
}
