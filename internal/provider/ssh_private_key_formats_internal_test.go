package provider

import "testing"

func TestLooksLikePrivateKeyKnowsEveryFormat(t *testing.T) {
	t.Parallel()
	const kind = "PRIVATE KEY"
	for name, tc := range map[string]struct {
		key  string
		want bool
	}{
		"OpenSSH":           {"-----BEGIN OPENSSH " + kind + "-----\nx", true},
		"ssh.com":           {"---- BEGIN SSH2 ENCRYPTED " + kind + " ----\nx", true},
		"PuTTY":             {"PuTTY-User-Key-File-3: ssh-ed25519\nx", true},
		"ssh.com public":    {"---- BEGIN SSH2 PUBLIC KEY ----\nx", false},
		"public":            {"ssh-ed25519 AAAA user", false},
		"public, a comment": {"ssh-ed25519 AAAA not a " + kind, false},
	} {
		if got := looksLikePrivateKey(tc.key); got != tc.want {
			t.Errorf("%s: got %t, want %t", name, got, tc.want)
		}
	}
}
