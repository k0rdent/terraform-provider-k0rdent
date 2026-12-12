package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	work, err := os.MkdirTemp("", "sk") //nolint:usetesting // t.TempDir's path is too long for gpg-agent's socket on macOS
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
		for _, h := range homes {
			quiet.Run(nil, "", "gpgconf", "--homedir", h, "--kill", "all")
		}
	})
	gpg := func(home, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("gpg", append([]string{"--homedir", home, "--batch", "--pinentry-mode", "loopback", "--passphrase", passphrase}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("gpg %v: %v", args, err)
		}
		return string(out)
	}
	newHome := func(name string) string {
		t.Helper()
		home := filepath.Join(work, name)
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		homes = append(homes, home)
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

	var out string
	check := func(e env, mode, keyfile string) bool {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := checkSigningKey(mode, keyfile, e, cliout.New(&stdout), cliout.New(&stderr))
		out = stdout.String() + stderr.String()
		return code == 0
	}
	at := func(now int64) env {
		return env{"SIGNING_KEY_NOW": strconv.FormatInt(now, 10), "PATH": os.Getenv("PATH")}
	}
	plain := env{"PATH": os.Getenv("PATH")}
	// secret runs the secret mode in a fresh keyring, the way the workflow
	// gives it one.
	secret := func(keyfile, key, fpr string, pass ...string) bool {
		t.Helper()
		home, err := os.MkdirTemp(work, "ci.") //nolint:usetesting // inside work, which t.Cleanup removes
		if err != nil {
			t.Fatal(err)
		}
		homes = append(homes, home)
		e := env{"PATH": os.Getenv("PATH"), "GNUPGHOME": home, "GPG_PRIVATE_KEY": key, "GPG_KEY_FINGERPRINT": fpr,
			"GPG_PASSPHRASE_FILE": append(pass, passfile)[0]}
		return check(e, "secret", keyfile)
	}
	passes := func(ok bool, what, want string) {
		t.Helper()
		if !ok {
			t.Fatalf("%s was refused\n%s", what, out)
		}
		if want != "" && !strings.Contains(out, want) {
			t.Fatalf("%s: the output doesn't say %q\n%s", what, want, out)
		}
	}
	refused := func(ok bool, what, want string) {
		t.Helper()
		if ok {
			t.Fatalf("%s was accepted\n%s", what, out)
		}
		if !strings.Contains(out, want) {
			t.Fatalf("%s: the refusal doesn't say %q\n%s", what, want, out)
		}
	}

	good := makeKey("good", "rsa2048", "10y", "2y")
	goodPub := public(good, "good.asc")
	goodFpr := fprOf(good)
	created := subkeys(good)[0].created

	// The key a release can use passes both ways.
	passes(check(plain, "public", goodPub), "a fresh key", "rotate by")
	passes(secret(goodPub, secretSubkeys(good), goodFpr), "a subkey-only secret", "holds no parent")

	// A fingerprint pasted in lowercase with spaces still names the key.
	spaced := regexp.MustCompile(`(....)`).ReplaceAllString(strings.ToLower(goodFpr), "$1 ")
	passes(secret(goodPub, secretSubkeys(good), spaced), "a fingerprint written with spaces", "")

	// A trailing newline, which the release's gpg --local-user doesn't accept.
	refused(secret(goodPub, secretSubkeys(good), goodFpr+"\n"), "a fingerprint with a newline", "holds a newline")

	// A passphrase pasted into the fingerprint secret. Nothing like it reaches
	// the log: not as set, not uppercased, not with its spaces dropped.
	leak := "my secret pass phrase"
	refused(secret(goodPub, secretSubkeys(good), leak), "a passphrase as the fingerprint", "isn't a fingerprint")
	for _, form := range []string{leak, "mysecretpassphrase"} {
		if strings.Contains(strings.ToLower(out), form) {
			t.Fatalf("the check printed the fingerprint secret as %s\n%s", form, out)
		}
	}
	// A hex value of the wrong key isn't printed either.
	refused(secret(goodPub, secretSubkeys(good), "0123456789ABCDEF0123456789ABCDEF01234567"), "another key's fingerprint", "doesn't name")
	if strings.Contains(out, "0123456789ABCDEF") {
		t.Fatalf("the check printed a mismatched fingerprint\n%s", out)
	}

	// The whole parent in GitHub.
	refused(secret(goodPub, secretFull(good), goodFpr), "the parent in the secret", "holds the parent's secret part")

	// Past the rotation date: a warning, not a failure.
	passes(check(at(created+400*day), "public", goodPub), "a key past its rotation date", "::warning title=Signing key due to rotate::")
	// Under 90 days to expiry.
	refused(check(at(created+700*day), "public", goodPub), "a subkey 30 days from expiry", "Signing key near expiry")
	// Past expiry there's no subkey left that can sign.
	refused(check(at(created+800*day), "public", goodPub), "an expired subkey", "no subkey that can still sign")

	// A secret for one key against the committed key of another.
	other := makeKey("other", "rsa2048", "10y", "2y")
	otherPub := public(other, "other.asc")
	refused(secret(otherPub, secretSubkeys(good), goodFpr), "a secret for another key", "doesn't name")
	// The fingerprint right, the key in the secret someone else's.
	refused(secret(goodPub, secretSubkeys(other), goodFpr), "someone else's key in the secret", "holds no key")
	// A wrong passphrase.
	refused(secret(goodPub, secretSubkeys(good), goodFpr, write("wrong", "wrong")), "a wrong passphrase", "Signing failed")

	// A rotation that reached only one side. The new subkey is made a second
	// later, so it's the newest.
	oldSecret := secretSubkeys(good)
	addSubkey(good, "rsa2048", "sign", "2y")
	rotated := public(good, "rotated.asc")
	refused(secret(rotated, oldSecret, goodFpr), "an old subkey in GitHub", "GitHub has an old subkey")
	refused(secret(goodPub, secretSubkeys(good), goodFpr), "a new subkey not committed", "Subkey not committed")
	passes(secret(rotated, secretSubkeys(good), goodFpr), "a rotation that reached both sides", "")

	// The current signing subkey is the newest one that signs and isn't
	// revoked. A newer subkey made for encryption, or a newer signing subkey
	// that was revoked, doesn't count.
	otherSign := subkeys(other)[0].fpr
	addSubkey(other, "rsa2048", "encr", "2y")
	passes(check(plain, "public", public(other, "other-encr.asc")), "a key with an encryption subkey", "signing subkey "+otherSign)
	addSubkey(other, "rsa2048", "sign", "2y")
	gpg(other, "key 3\nrevkey\ny\n0\n\ny\nsave\n", "--command-fd", "0", "--status-fd", "2", "--edit-key", fprOf(other))
	revokedPub := public(other, "other-revoked.asc")
	if !strings.Contains(gpg(other, "", "--with-colons", "--show-keys", revokedPub), "\nsub:r:") {
		t.Fatal("the test couldn't revoke a subkey")
	}
	passes(check(plain, "public", revokedPub), "a key with a revoked subkey", "signing subkey "+otherSign)

	// An ECC signing subkey under an RSA parent. The registry verifies with
	// the subkey that signed, so it's refused both ways, and the secret check
	// says GitHub signs with it.
	addSubkey(good, "ed25519", "sign", "2y")
	eccSub := public(good, "ecc-sub.asc")
	refused(check(plain, "public", eccSub), "an ECC signing subkey", "The signing subkey")
	refused(secret(eccSub, secretSubkeys(good), goodFpr), "an ECC signing subkey in the secret", "GitHub signs with subkey")

	// A missing secret.
	refused(secret(goodPub, "", goodFpr), "a missing secret", "GPG_PRIVATE_KEY is not set")

	// An ECC parent, which gpg offers by default and the registry rejects.
	refused(check(plain, "public", public(makeKey("ecc", "ed25519", "10y", "2y"), "ecc.asc")), "an ECC key", "Unsupported signing key algorithm")

	// The parent's own dates, with a subkey that outlives the clock below.
	// Past 5 years it's due to rotate, a warning that reaches the due file.
	// Under 90 days from its 10 years it fails.
	long := makeKey("long", "rsa2048", "10y", "11y")
	longPub := public(long, "long.asc")
	longFpr, longCreated := fprOf(long), listing(long)[0].created
	due := write("due", "")
	e := at(longCreated + 1830*day)
	e["SIGNING_KEY_DUE_FILE"] = due
	passes(check(e, "public", longPub), "a parent past its rotation date", "The parent "+longFpr+" was due to rotate")
	if raw := readFile(t, due); !strings.HasPrefix(string(raw), "parent\t"+longFpr+"\t") {
		t.Fatalf("a rotation-due parent wasn't written to the due file: %q", raw)
	}
	refused(check(at(longCreated+(3650-30)*day), "public", longPub), "a parent 30 days from expiry", "The parent "+longFpr+" expires")

	// A key that never expires: allowed, since the registry takes it, but
	// warned, since a lost key would stay trusted for good.
	passes(check(plain, "public", public(makeKey("forever", "rsa2048", "never", "never"), "forever.asc")), "a key with no expiry", "::warning title=No expiry::")

	// What's due reaches the reminder: one line per key past its rotation
	// date, none for a fresh key, and the near-expiry failure still writes its
	// line.
	due = write("due", "")
	e = env{"PATH": os.Getenv("PATH"), "SIGNING_KEY_DUE_FILE": due}
	passes(check(e, "public", goodPub), "a fresh key", "")
	if raw := readFile(t, due); len(raw) > 0 {
		t.Fatalf("a fresh key was reported due: %q", raw)
	}
	e = at(created + 400*day)
	e["SIGNING_KEY_DUE_FILE"] = due
	passes(check(e, "public", goodPub), "a key past its rotation date", "")
	if raw := readFile(t, due); !strings.HasPrefix(string(raw), "signing subkey\t"+subkeys(good)[0].fpr+"\t") {
		t.Fatalf("a rotation-due subkey wasn't written to the due file: %q", raw)
	}
	due = write("due", "")
	e = at(created + 700*day)
	e["SIGNING_KEY_DUE_FILE"] = due
	refused(check(e, "public", goodPub), "a subkey near expiry", "near expiry")
	if raw := readFile(t, due); !strings.HasPrefix(string(raw), "signing subkey\t") {
		t.Fatalf("a subkey near expiry wasn't written to the due file: %q", raw)
	}

	// The release artifacts check binds a signature to the release key's
	// fingerprint, not to any key in the keyring.
	t.Run("artifacts signature", func(t *testing.T) {
		dist := releaseDist(t, "1.2.3")
		sums := filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS")
		gpg(other, "", "--local-user", fprOf(other), "--output", sums+".sig", "--detach-sign", sums)
		keyring := newHome("verifier")
		gpg(keyring, "", "--import", otherPub, goodPub)
		verify := func(fpr string) error {
			return validateArtifactsIn(t, dist, env{"PATH": os.Getenv("PATH"), "GNUPGHOME": keyring, "GPG_KEY_FINGERPRINT": fpr})
		}
		if err := verify(fprOf(other)); err != nil {
			t.Fatalf("a signature from the release key was refused: %v", err)
		}
		if err := verify(goodFpr); err == nil || !strings.Contains(err.Error(), "does not carry a valid signature from "+goodFpr) {
			t.Fatalf("a signature from another key in the keyring was accepted: %v", err)
		}
	})

	// The committed key itself.
	passes(check(plain, "public", filepath.Join("..", "..", "..", "docs", "signing-key.asc")), "docs/signing-key.asc", "")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// fakeIssues stands in for gh against a repository's issues, keeping each
// issue's author, whether it's open, its title and body, and how many
// pointer comments it has.
type fakeIssues struct {
	issues map[int]*fakeIssue
	calls  []string
}

type fakeIssue struct {
	author, title, body string
	open                bool
	pointers            int
}

func flagValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func (f *fakeIssues) gh(args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if args[0] == "label" {
		return nil, nil
	}
	if args[0] == "api" {
		return f.listIssuesOrComments(args[1])
	}
	n, err := strconv.Atoi(args[2])
	if err != nil && args[1] != "create" {
		return nil, err
	}
	switch args[0] + " " + args[1] {
	case "issue create":
		n = 7
		for k := range f.issues {
			n = max(n, k+1)
		}
		f.issues[n] = &fakeIssue{author: githubActionsUser, open: true, title: flagValue(args, "--title"), body: flagValue(args, "--body")}
		return fmt.Appendf(nil, "https://github.com/k0rdent/terraform-provider-k0rdent/issues/%d\n", n), nil
	case "issue view":
		return []byte(f.issues[n].title + "\n"), nil
	case "issue edit":
		f.issues[n].title, f.issues[n].body = flagValue(args, "--title"), flagValue(args, "--body")
	case "issue comment":
		if strings.Contains(flagValue(args, "--body"), "signing-key-rotation pointer") {
			f.issues[n].pointers++
		}
	case "issue close":
		f.issues[n].open = false
	}
	return nil, nil
}

func (f *fakeIssues) count(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// The rotation reminder keeps one issue of its own: it opens it, keeps it
// current without a notification a night, closes it once the key rotates,
// and never touches an issue someone else labeled.
func TestSigningKeyReminder(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(work, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	due1 := write("due1", "signing subkey\tABCD\t2027-10-23\t2028-10-22\n")
	due2 := write("due2", "parent\tEF01\t2031-10-23\t2036-10-20\nsigning subkey\tABCD\t2027-10-23\t2028-10-22\n")
	none := write("none", "")
	remindWith := func(f *fakeIssues, result, dueFile string) {
		t.Helper()
		var out bytes.Buffer
		if err := remind(dueFile, env{"GH_REPO": "k0rdent/terraform-provider-k0rdent", "RESULT": result, "RUN_URL": "https://example.invalid/run"}, f.gh, cliout.New(&out)); err != nil {
			t.Fatalf("the reminder failed: %v\n%s", err, out.String())
		}
	}
	fresh := func() *fakeIssues { return &fakeIssues{issues: map[int]*fakeIssue{}} }

	checkSigningReminderLifecycle(t, fresh(), remindWith, due1, due2, none)

	checkSigningReminderLeavesOtherAuthors(t, fresh(), remindWith, due1, none)

	checkDuplicateSigningReminders(t, fresh(), remindWith, due1, none)
}

func (f *fakeIssues) listIssuesOrComments(path string) ([]byte, error) {
	if strings.Contains(path, "/comments") {
		n, err := strconv.Atoi(strings.Split(strings.Split(path, "/issues/")[1], "/")[0])
		if err != nil {
			return nil, err
		}
		var comments []map[string]any
		for range f.issues[n].pointers {
			comments = append(comments, map[string]any{"body": "<!-- signing-key-rotation pointer -->", "user": map[string]string{"login": githubActionsUser}})
		}
		return json.Marshal(append(comments, map[string]any{"body": "a person's comment", "user": map[string]string{"login": "someone"}}))
	}
	var open []map[string]any
	for _, n := range slices.Sorted(maps.Keys(f.issues)) {
		if f.issues[n].open {
			open = append(open, map[string]any{"number": n, "user": map[string]string{"login": f.issues[n].author}})
		}
	}
	// A pull request carrying the label, which the endpoint returns too.
	open = append(open, map[string]any{"number": 99, "pull_request": map[string]string{"url": "x"}, "user": map[string]string{"login": githubActionsUser}})
	return json.Marshal(open)
}

func checkSigningReminderLifecycle(t *testing.T, f *fakeIssues, remindWith func(*fakeIssues, string, string), due1, due2, none string) {
	t.Helper()
	// Due, nothing open: one issue, titled with the date, saying where the
	// how-to is.
	remindWith(f, "failure", due1)
	if f.count("issue create") != 1 {
		t.Fatal("a due key didn't open an issue")
	}
	if got := f.issues[7].title; got != "Rotate the release signing subkey (due 2027-10-23)" {
		t.Fatalf("wrong issue title %q", got)
	}
	for _, needle := range []string{"ABCD", "rotate by 2027-10-23", "expires 2028-10-22", "the maintainers' runbook, kept with the key"} {
		if !strings.Contains(f.issues[7].body, needle) {
			t.Fatalf("the issue body doesn't say %s\n%s", needle, f.issues[7].body)
		}
	}
	if regexp.MustCompile(`@[A-Za-z0-9]`).MatchString(f.issues[7].body) {
		t.Fatal("the issue body mentions someone")
	}

	// Due again the next night: the same issue, edited, with no comment and
	// no second issue.
	remindWith(f, "success", due1)
	if f.count("issue create") != 1 || f.count("issue edit") != 1 || f.count("issue comment") != 0 {
		t.Fatalf("a second night didn't just update the open issue: %q", f.calls)
	}
	// The parent comes due too: the title changes, and that comments once.
	remindWith(f, "success", due2)
	if got := f.issues[7].title; got != "Rotate the release signing parent and subkey (due 2027-10-23)" {
		t.Fatalf("wrong title for two keys %q", got)
	}
	if f.count("issue comment") != 1 || f.count("issue create") != 1 {
		t.Fatalf("a changed reminder didn't comment once on the same issue: %q", f.calls)
	}
	// A check that broke without naming anything due leaves the issue alone.
	remindWith(f, "failure", none)
	if f.count("issue close") != 0 {
		t.Fatal("a failed check closed the reminder")
	}
	// Rotated: a clean check closes it.
	remindWith(f, "success", none)
	if f.count("issue close") != 1 || f.issues[7].open {
		t.Fatal("a clean check didn't close the reminder")
	}
	// Clean with nothing open: nothing happens.
	remindWith(f, "success", none)
	if f.count("issue close") != 1 {
		t.Fatal("a clean check with nothing open closed something")
	}

}

func checkSigningReminderLeavesOtherAuthors(t *testing.T, f *fakeIssues, remindWith func(*fakeIssues, string, string), due1, none string) {
	t.Helper()
	// Someone else put the label on an issue. It's never adopted, edited or
	// closed. The workflow opens its own and points there once.
	f.issues[3] = &fakeIssue{author: "someone", open: true, title: "theirs"}
	remindWith(f, "failure", due1)
	if f.count("issue create") != 1 {
		t.Fatal("a labeled issue someone else opened stopped the reminder opening its own")
	}
	if f.count("issue edit 3 ") != 0 || f.issues[3].pointers != 1 {
		t.Fatalf("someone else's issue was edited, or not pointed to the reminder: %q", f.calls)
	}
	remindWith(f, "success", due1)
	if f.count("issue edit 3 ") != 0 {
		t.Fatal("the reminder edited someone else's issue")
	}
	if f.issues[3].pointers != 1 {
		t.Fatalf("someone else's labeled issue was pointed to the reminder %d times, want once", f.issues[3].pointers)
	}
	remindWith(f, "success", none)
	if !f.issues[3].open || f.issues[7].open {
		t.Fatal("the reminder closed someone else's issue, or not its own")
	}

}

func checkDuplicateSigningReminders(t *testing.T, f *fakeIssues, remindWith func(*fakeIssues, string, string), due1, none string) {
	t.Helper()
	// Two of the workflow's own: the oldest is managed, the other pointed to
	// it once and otherwise left alone.
	f.issues[10] = &fakeIssue{author: githubActionsUser, open: true, title: "theirs"}
	f.issues[11] = &fakeIssue{author: githubActionsUser, open: true, title: "theirs"}
	remindWith(f, "success", due1)
	if f.count("issue create") != 0 || f.count("issue edit 10 ") != 1 || f.count("issue edit 11 ") != 0 {
		t.Fatalf("the oldest reminder wasn't the one updated: %q", f.calls)
	}
	remindWith(f, "success", due1)
	if f.issues[11].pointers != 1 {
		t.Fatalf("the newer reminder was pointed %d times, want once", f.issues[11].pointers)
	}
	remindWith(f, "success", none)
	if !f.issues[11].open || f.issues[10].open {
		t.Fatal("the newer reminder was closed, or the managed one wasn't")
	}
}
