package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

// The signing key check has to pass the key a release can use, and refuse
// each way a rotation or a secret goes wrong: a parent in GitHub, a subkey
// near expiry, a secret that doesn't match the committed key, and an old
// subkey left in GitHub after a rotation. A check that passes everything
// looks the same as one that works until the day it's needed. Every key here
// is a throwaway.
//
// It needs gpg, so make signing-key-check-test runs it with
// SIGNING_KEY_TEST=1, and make test leaves it out.
func TestSigningKeyCheck(t *testing.T) {
	if os.Getenv("SIGNING_KEY_TEST") == "" {
		t.Log("not run: SIGNING_KEY_TEST=1 runs it, as make signing-key-check-test does")
		return
	}
	t.Parallel()
	// Short, unlike t.TempDir: gpg-agent's socket goes in each keyring, and
	// a socket path has a length limit.
	root := ""
	if runtime.GOOS == "darwin" {
		root = "/tmp"
	}
	work, err := os.MkdirTemp(root, "sk") //nolint:usetesting // t.TempDir's path is too long for gpg-agent's socket on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(work) })
	const passphrase = "throwaway-passphrase"
	passfile := filepath.Join(work, "passphrase")
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(work, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("passphrase", passphrase)
	var homes []string
	t.Cleanup(func() {
		var wg sync.WaitGroup
		for _, h := range homes {
			wg.Go(func() { quiet.Run(nil, "", exec.Command("gpgconf", gpgHomeDirFlag, h, "--kill", "all")) })
		}
		wg.Wait()
	})
	prepare := func(home string) {
		t.Helper()
		homes = append(homes, home)
		if err := startAgent(home); err != nil {
			t.Fatal(err)
		}
	}
	gpg := func(home, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("gpg", append([]string{"--homedir", home, "--batch", "--pinentry-mode", "loopback", "--passphrase", passphrase}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("gpg %v: %v: %s", args, err, stderr.String())
		}
		return string(out)
	}
	newHome := func(name string) string {
		t.Helper()
		home := filepath.Join(work, name)
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		prepare(home)
		return home
	}
	listing := func(home string) []gpgKey { return listKeys(gpg(home, "", "--with-colons", "--list-keys")) }
	fprOf := func(home string) string { return listing(home)[0].fpr }
	subkeys := func(home string) []gpgKey {
		return slices.DeleteFunc(listing(home), func(k gpgKey) bool { return k.kind != "sub" })
	}
	addSubkey := func(home, algo, usage, expiry string) {
		t.Helper()
		var newest int64
		for _, key := range listing(home) {
			newest = max(newest, key.created)
		}
		timestamp := strconv.FormatInt(newest+1, 10) + "!"
		gpg(home, "", "--faked-system-time", timestamp, "--quick-add-key", fprOf(home), algo, usage, expiry)
	}
	// makeKey creates a certifying parent and a signing subkey, like the release key.
	// Start in the past so later subkeys can have distinct timestamps.
	makeKey := func(name, algo, parentExpiry, subkeyExpiry string) string {
		t.Helper()
		home := newHome(name)
		timestamp := strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10) + "!"
		gpg(home, "", "--faked-system-time", timestamp, "--quick-generate-key", fmt.Sprintf("throwaway %s <%s@example.invalid>", name, name), algo, "cert", parentExpiry)
		addSubkey(home, "rsa2048", "sign", subkeyExpiry)
		return home
	}
	public := func(home, file string) string { return write(file, gpg(home, "", "--armor", "--export", fprOf(home))) }
	secretSubkeys := func(home string) string { return gpg(home, "", "--armor", "--export-secret-subkeys", fprOf(home)) }
	secretFull := func(home string) string { return gpg(home, "", "--armor", "--export-secret-keys", fprOf(home)) }

	check := func(e env, mode, keyfile string) signingKeyTestResult {
		var stdout, stderr bytes.Buffer
		code := checkSigningKey(mode, keyfile, e, cliout.New(&stdout), cliout.New(&stderr))
		return signingKeyTestResult{code: code, output: stdout.String() + stderr.String()}
	}
	publicHome := filepath.Join(work, "show-keys")
	if err := os.Mkdir(publicHome, 0o700); err != nil {
		t.Fatal(err)
	}
	at := func(now int64) env {
		return env{"SIGNING_KEY_NOW": strconv.FormatInt(now, 10), "PATH": os.Getenv("PATH"), "GNUPGHOME": publicHome}
	}
	plain := env{"PATH": os.Getenv("PATH"), "GNUPGHOME": publicHome}
	// secret runs the secret mode in a fresh keyring, the way the workflow
	// gives it one.
	secret := func(keyfile, key, fpr string, pass ...string) signingKeyTestResult {
		t.Helper()
		home, err := os.MkdirTemp(work, "ci.") //nolint:usetesting // GnuPG needs the short socket path under work, which t.Cleanup removes.
		if err != nil {
			t.Fatal(err)
		}
		prepare(home)
		e := env{"PATH": os.Getenv("PATH"), "GNUPGHOME": home, "GPG_PRIVATE_KEY": key, "GPG_KEY_FINGERPRINT": fpr,
			"GPG_PASSPHRASE_FILE": append(pass, passfile)[0]}
		return check(e, "secret", keyfile)
	}
	good := makeKey("good", "rsa2048", "10y", "2y")
	goodPub := public(good, "good.asc")
	goodFpr := fprOf(good)
	goodSecret := secretSubkeys(good)
	created := subkeys(good)[0].created

	// The key a release can use passes both ways.
	check(plain, "public", goodPub).requirePass(t, "a fresh key", "rotate by")
	secret(goodPub, goodSecret, goodFpr).requirePass(t, "a subkey-only secret", "holds no parent")

	// A fingerprint pasted in lowercase with spaces still names the key.
	spaced := regexp.MustCompile(`(....)`).ReplaceAllString(strings.ToLower(goodFpr), "$1 ")
	secret(goodPub, goodSecret, spaced).requirePass(t, "a fingerprint written with spaces", "")

	for _, tc := range []struct {
		name, fingerprint, refusal string
		redacted                   []string
	}{
		{name: "a fingerprint with a newline", fingerprint: goodFpr + "\n", refusal: "holds a newline"},
		{name: "a passphrase as the fingerprint", fingerprint: "my secret pass phrase", refusal: "isn't a fingerprint",
			redacted: []string{"my secret pass phrase", "mysecretpassphrase"}},
		{name: "another key's fingerprint", fingerprint: "0123456789ABCDEF0123456789ABCDEF01234567", refusal: "doesn't name",
			redacted: []string{"0123456789ABCDEF"}},
	} {
		result := secret(goodPub, goodSecret, tc.fingerprint)
		result.requireRefusal(t, tc.name, tc.refusal)
		result.requireRedacted(t, tc.name, tc.redacted)
	}

	// The whole parent in GitHub.
	secret(goodPub, secretFull(good), goodFpr).requireRefusal(t, "the parent in the secret", "holds the parent's secret part")

	// Past the rotation date: a warning, not a failure.
	check(at(created+400*day), "public", goodPub).requirePass(t, "a key past its rotation date", "::warning title=Signing key due to rotate::")
	// Under 90 days to expiry.
	check(at(created+700*day), "public", goodPub).requireRefusal(t, "a subkey 30 days from expiry", "Signing key near expiry")
	// Past expiry there's no subkey left that can sign.
	check(at(created+800*day), "public", goodPub).requireRefusal(t, "an expired subkey", "no subkey that can still sign")

	// A secret for one key against the committed key of another.
	other := makeKey("other", "rsa2048", "10y", "2y")
	otherPub := public(other, "other.asc")
	secret(otherPub, goodSecret, goodFpr).requireRefusal(t, "a secret for another key", "doesn't name")
	// The fingerprint right, the key in the secret someone else's.
	secret(goodPub, secretSubkeys(other), goodFpr).requireRefusal(t, "someone else's key in the secret", "holds no key")
	// A wrong passphrase.
	secret(goodPub, goodSecret, goodFpr, write("wrong", "wrong")).requireRefusal(t, "a wrong passphrase", "Signing failed")

	// A rotation that reached only one side. The new subkey is made a second
	// later, so it's the newest.
	addSubkey(good, "rsa2048", "sign", "2y")
	rotated := public(good, "rotated.asc")
	rotatedSecret := secretSubkeys(good)
	secret(rotated, goodSecret, goodFpr).requireRefusal(t, "an old subkey in GitHub", "GitHub has an old subkey")
	secret(goodPub, rotatedSecret, goodFpr).requireRefusal(t, "a new subkey not committed", "Subkey not committed")
	secret(rotated, rotatedSecret, goodFpr).requirePass(t, "a rotation that reached both sides", "")

	// The current signing subkey is the newest one that signs and isn't
	// revoked. A newer subkey made for encryption, or a newer signing subkey
	// that was revoked, doesn't count.
	otherSign := subkeys(other)[0].fpr
	addSubkey(other, "rsa2048", "encr", "2y")
	check(plain, "public", public(other, "other-encr.asc")).requirePass(t, "a key with an encryption subkey", "signing subkey "+otherSign)
	addSubkey(other, "rsa2048", "sign", "2y")
	gpg(other, "key 3\nrevkey\ny\n0\n\ny\nsave\n", "--command-fd", "0", "--status-fd", "2", "--edit-key", fprOf(other))
	revokedPub := public(other, "other-revoked.asc")
	if !strings.Contains(gpg(other, "", "--with-colons", "--show-keys", revokedPub), "\nsub:r:") {
		t.Fatal("the test couldn't revoke a subkey")
	}
	check(plain, "public", revokedPub).requirePass(t, "a key with a revoked subkey", "signing subkey "+otherSign)

	// An ECC signing subkey under an RSA parent. The registry verifies with
	// the subkey that signed, so it's refused both ways, and the secret check
	// says GitHub signs with it.
	addSubkey(good, "ed25519", "sign", "2y")
	eccSub := public(good, "ecc-sub.asc")
	check(plain, "public", eccSub).requireRefusal(t, "an ECC signing subkey", "The signing subkey")
	secret(eccSub, secretSubkeys(good), goodFpr).requireRefusal(t, "an ECC signing subkey in the secret", "GitHub signs with subkey")

	// A missing secret.
	secret(goodPub, "", goodFpr).requireRefusal(t, "a missing secret", "GPG_PRIVATE_KEY is not set")

	// An ECC parent, which gpg offers by default and the registry rejects.
	check(plain, "public", public(makeKey("ecc", "ed25519", "10y", "2y"), "ecc.asc")).requireRefusal(t, "an ECC key", "Unsupported signing key algorithm")

	// The parent's own dates, with a subkey that outlives the clock below.
	// Past 5 years it's due to rotate, a warning that reaches the due file.
	// Under 90 days from its 10 years it fails.
	long := makeKey("long", "rsa2048", "10y", "11y")
	longPub := public(long, "long.asc")
	longFpr, longCreated := fprOf(long), listing(long)[0].created
	due := write("due", "")
	e := at(longCreated + 1830*day)
	e["SIGNING_KEY_DUE_FILE"] = due
	check(e, "public", longPub).requirePass(t, "a parent past its rotation date", "The parent "+longFpr+" was due to rotate")
	requireDueFile(t, due, "a rotation-due parent", "parent\t"+longFpr+"\t")
	check(at(longCreated+(3650-30)*day), "public", longPub).requireRefusal(t, "a parent 30 days from expiry", "The parent "+longFpr+" expires")

	// A key that never expires: allowed, since the registry takes it, but
	// warned, since a lost key would stay trusted for good.
	check(plain, "public", public(makeKey("forever", "rsa2048", "never", "never"), "forever.asc")).requirePass(t, "a key with no expiry", "::warning title=No expiry::")

	// What's due reaches the reminder: one line per key past its rotation
	// date, none for a fresh key, and the near-expiry failure still writes its
	// line.
	due = write("due", "")
	e = env{"PATH": os.Getenv("PATH"), "SIGNING_KEY_DUE_FILE": due, "GNUPGHOME": publicHome}
	check(e, "public", goodPub).requirePass(t, "a fresh key", "")
	requireDueFile(t, due, "a fresh key", "")
	e = at(created + 400*day)
	e["SIGNING_KEY_DUE_FILE"] = due
	check(e, "public", goodPub).requirePass(t, "a key past its rotation date", "")
	requireDueFile(t, due, "a rotation-due subkey", "signing subkey\t"+subkeys(good)[0].fpr+"\t")
	due = write("due", "")
	e = at(created + 700*day)
	e["SIGNING_KEY_DUE_FILE"] = due
	check(e, "public", goodPub).requireRefusal(t, "a subkey near expiry", "near expiry")
	requireDueFile(t, due, "a subkey near expiry", "signing subkey\t")

	// The committed key itself.
	check(plain, "public", filepath.Join("..", "..", "..", "..", "docs", "signing-key.asc")).requirePass(t, "docs/signing-key.asc", "")
}

func TestOpenDueFileRefusesRelativeSymlink(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	original := []byte("unchanged\n")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatal(err)
	}
	due := filepath.Join(directory, "due")
	if err := os.Symlink("target", due); err != nil {
		t.Fatal(err)
	}
	file, err := openDueFile(due)
	if err == nil {
		_ = file.Close()
		t.Fatal("openDueFile followed a relative symlink")
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, original) {
		t.Errorf("symlink target = %q, %v, want %q", got, err, original)
	}
}

type signingKeyTestResult struct {
	code   int
	output string
}

func (r signingKeyTestResult) requirePass(t *testing.T, name, message string) {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("%s was refused\n%s", name, r.output)
	}
	if message != "" && !strings.Contains(r.output, message) {
		t.Fatalf("%s: the output doesn't say %q\n%s", name, message, r.output)
	}
}

func (r signingKeyTestResult) requireRefusal(t *testing.T, name, message string) {
	t.Helper()
	if r.code == 0 {
		t.Fatalf("%s was accepted\n%s", name, r.output)
	}
	if !strings.Contains(r.output, message) {
		t.Fatalf("%s: the refusal doesn't say %q\n%s", name, message, r.output)
	}
}

func (r signingKeyTestResult) requireRedacted(t *testing.T, name string, values []string) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(strings.ToLower(r.output), strings.ToLower(value)) {
			t.Fatalf("%s: the check printed a fingerprint secret", name)
		}
	}
}

func requireDueFile(t *testing.T, path, name, prefix string) {
	t.Helper()
	raw := string(readFile(t, path))
	if prefix == "" {
		if raw != "" {
			t.Fatalf("%s was reported due: %q", name, raw)
		}
		return
	}
	if !strings.HasPrefix(raw, prefix) {
		t.Fatalf("%s wasn't written to the due file: %q", name, raw)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
