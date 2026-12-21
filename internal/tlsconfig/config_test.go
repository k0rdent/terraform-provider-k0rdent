package tlsconfig

import (
	"crypto/tls"
	"errors"
	"testing"
)

func TestNewPreservesStricterCallerPolicy(t *testing.T) {
	t.Parallel()
	denied := errors.New("caller refused the peer")
	base := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: "platform.example",
		VerifyConnection: func(tls.ConnectionState) error {
			return denied
		},
	}

	got := New(base)
	if got == base || got.MinVersion != tls.VersionTLS13 || got.ServerName != base.ServerName {
		t.Fatalf("New must copy the config and preserve the caller's TLS minimum and server name")
	}
	if err := got.VerifyConnection(tls.ConnectionState{}); !errors.Is(err, denied) {
		t.Errorf("connection verification returned %v, want the caller's error", err)
	}
}
