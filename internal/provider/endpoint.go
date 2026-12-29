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

func endpointIsLoopback(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return false
	}
	return k0rdent.IsLoopbackHost(u.Hostname())
}
