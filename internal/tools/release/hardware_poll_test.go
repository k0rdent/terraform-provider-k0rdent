package main

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestHardwareReleasePinsPollIntervalAndHashesItForResume(t *testing.T) {
	endpoint := &url.URL{Scheme: "https", Host: "hardware.example"}
	a := env{"K0RDENT_POLL_INTERVAL": "1s"}
	b := env{"K0RDENT_POLL_INTERVAL": "5m"}
	first := hardwareScope(a, endpoint)
	second := hardwareScope(b, endpoint)
	if a["K0RDENT_POLL_INTERVAL"] != "10s" || b["K0RDENT_POLL_INTERVAL"] != "10s" {
		t.Errorf("driver poll intervals are %q and %q", a["K0RDENT_POLL_INTERVAL"], b["K0RDENT_POLL_INTERVAL"])
	}
	want := sha256.Sum256([]byte(endpoint.String() + strings.Repeat("\x00", 19) + "10s"))
	if first != fmt.Sprintf("%x", want) || first != second {
		t.Errorf("resume scopes %q and %q do not include the pinned interval", first, second)
	}
}
