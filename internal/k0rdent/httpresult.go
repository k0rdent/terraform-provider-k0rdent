package k0rdent

import "net/http"

// HTTPResulter is implemented by generated responses that keep the raw HTTP
// response and undecoded body, which the provider needs after a decode failure.
type HTTPResulter interface {
	// HTTPResult returns the raw response and the undecoded body. Both are
	// nil when the receiver is nil, and HTTPResponse can be nil on its own
	// when a response was parsed from nothing.
	HTTPResult() (*http.Response, []byte)
}

// Keep this assertion to catch generator changes that drop the pointer-receiver method.
var _ HTTPResulter = (*MintTokenResponse)(nil)
