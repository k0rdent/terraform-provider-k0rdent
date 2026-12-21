package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

func TestReleaseArtifactsSignatureKey(t *testing.T) {
	if os.Getenv("SIGNING_KEY_TEST") == "" {
		t.Log("not run: SIGNING_KEY_TEST=1 runs it, as make signing-key-check-test does")
		return
	}
	t.Parallel()
	work, err := os.MkdirTemp("", "ska") //nolint:usetesting // gpg-agent's socket path is too long under t.TempDir on macOS
	if err != nil {
		t.Fatal(err)
	}
	var homes []string
	t.Cleanup(func() {
		for _, home := range homes {
			quiet.Run(nil, "", exec.Command("gpgconf", "--homedir", home, "--kill", "all"))
		}
		_ = os.RemoveAll(work)
	})
	newHome := func(name string) string {
		t.Helper()
		home := filepath.Join(work, name)
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		homes = append(homes, home)
		return home
	}
	gpg := func(home, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("gpg", append([]string{"--homedir", home, "--batch"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gpg %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	newKey := func(name string) (home, public, fingerprint string) {
		t.Helper()
		home = newHome(name)
		spec := fmt.Sprintf("%%no-protection\nKey-Type: RSA\nKey-Length: 2048\nKey-Usage: sign\nName-Real: %s\nName-Email: %s@example.invalid\nExpire-Date: 0\n%%commit\n", name, name)
		gpg(home, spec, "--generate-key")
		public = filepath.Join(work, name+".asc")
		if err := os.WriteFile(public, []byte(gpg(home, "", "--armor", "--export")), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(gpg(home, "", "--with-colons", "--list-keys"), "\n") {
			if fields := strings.Split(line, ":"); fields[0] == "fpr" {
				fingerprint = fields[9]
				break
			}
		}
		if fingerprint == "" {
			t.Fatal("the generated key has no fingerprint")
		}
		return home, public, fingerprint
	}
	_, goodPublic, goodFingerprint := newKey("good")
	otherHome, otherPublic, otherFingerprint := newKey("other")

	dist := releaseDist(t, "1.2.3")
	sums := filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS")
	gpg(otherHome, "", "--output", sums+".sig", "--detach-sign", sums)
	keyring := newHome("verifier")
	gpg(keyring, "", "--import", otherPublic, goodPublic)
	verify := func(fingerprint string) error {
		return validateArtifactsIn(t, dist, env{"PATH": os.Getenv("PATH"), "GNUPGHOME": keyring, "GPG_KEY_FINGERPRINT": fingerprint})
	}
	if err := verify(otherFingerprint); err != nil {
		t.Fatalf("a signature from the release key was refused: %v", err)
	}
	if err := verify(goodFingerprint); err == nil || !strings.Contains(err.Error(), "does not carry a valid signature from "+goodFingerprint) {
		t.Fatalf("a signature from another key in the keyring was accepted: %v", err)
	}
}
