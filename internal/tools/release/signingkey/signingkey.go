package main

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/release/internal/gpgstatus"
)

const signingKeySecretMode = "secret"

func main() {
	os.Exit(run(os.Args[1:], environ(os.Environ()), os.Stdout, os.Stderr))
}

type env = cliout.Env

var environ = cliout.Environ

func run(args []string, e env, stdout, stderr io.Writer) int {
	return cliout.Run(args, e, stdout, stderr, command)
}

func command(args []string, e env, stdout, stderr *cliout.Writer) int {
	if len(args) != 2 || (args[0] != "public" && args[0] != signingKeySecretMode) {
		stderr.Println("usage: go run ./internal/tools/release/signingkey public|secret KEYFILE")
		return 2
	}
	return checkSigningKey(args[0], args[1], e, stdout, stderr)
}

const gpgHomeDirFlag = "--homedir"

const (
	day              = 86400
	subkeyRotateDays = 365
	parentRotateDays = 1826
	minDaysLeft      = 90
)

type gpgKey struct {
	kind, fpr, algo  string
	created, expires int64
	validity, caps   string
	expiresNever     bool
}

func listKeys(listing string) []gpgKey {
	var keys []gpgKey
	var cur *gpgKey
	for _, line := range strings.Split(listing, "\n") {
		f := append(strings.Split(line, ":"), make([]string, 13)...)
		switch {
		case f[0] == "pub" || f[0] == "sub":
			cur = &gpgKey{kind: f[0], algo: f[3], created: seconds(f[5]), expires: seconds(f[6]), expiresNever: f[6] == "",
				validity: f[1], caps: f[11]}
		case f[0] == "fpr" && cur != nil:
			cur.fpr = f[9]
			keys = append(keys, *cur)
			cur = nil
		}
	}
	return keys
}

func seconds(field string) int64 {
	n, err := strconv.ParseInt(field, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// The Terraform Registry accepts RSA and DSA and refuses ECC, with algorithm IDs from GnuPG DETAILS.
func acceptedAlgorithm(algo string) bool {
	return slices.Contains([]string{"1", "2", "3", "17"}, algo)
}

func isoDate(sec int64) string { return time.Unix(sec, 0).UTC().Format("2006-01-02") }

const (
	gpgBatchFlag = "--batch"
)

type signingCheck struct {
	mode, keyfile string
	env           env
	now           int64
	stdout        *cliout.Writer
	stderr        *cliout.Writer
	problems      int
}

func (c *signingCheck) error(title, msg string) {
	c.stderr.Printf("::error title=%s::%s\n", title, msg)
	c.problems++
}

func (c *signingCheck) warning(title, msg string) {
	c.stdout.Printf("::warning title=%s::%s\n", title, msg)
}

func (c *signingCheck) unsupportedAlgorithm(what string) {
	c.error("Unsupported signing key algorithm", strings.TrimSpace(what+" The registry accepts RSA (1, 2, 3) and DSA (17)."))
}

func (c *signingCheck) gpg(stdin string, cmd *exec.Cmd) ([]byte, error) {
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	cmd.Env = c.env.List()
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && strings.TrimSpace(stderr.String()) != "" {
		return out, fmt.Errorf("%s: %w", lastLine(stderr.String()), err)
	}
	return out, err
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}

func checkSigningKey(mode, keyfile string, e env, stdout, stderr *cliout.Writer) int {
	c := &signingCheck{mode: mode, keyfile: keyfile, env: e, stdout: stdout, stderr: stderr, now: time.Now().Unix()}
	if v := e["SIGNING_KEY_NOW"]; v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			stderr.Printf("SIGNING_KEY_NOW=%q is not seconds since the epoch\n", v)
			return 2
		}
		c.now = n
	}
	if !c.run() || c.problems > 0 {
		stderr.Printf("signing key: %d problem(s)\n", max(1, c.problems))
		return 1
	}
	return 0
}

func currentSubkey(keys []gpgKey, now int64) *gpgKey {
	var current *gpgKey
	for i, k := range keys {
		if k.kind == "sub" && strings.Contains(k.caps, "s") && !strings.ContainsAny(k.validity, "re") &&
			(k.expiresNever || k.expires > now) && (current == nil || k.created > current.created) {
			current = &keys[i]
		}
	}
	return current
}

func (c *signingCheck) run() bool {
	if _, err := os.Stat(c.keyfile); err != nil {
		c.error("No signing key file", c.keyfile+" doesn't exist.")
		return false
	}
	// --show-keys reads the file without importing it.
	// #nosec G204 -- gpg pins the selected absolute regular file. Listing flags are fixed and the public key file is one operand after --.
	listing, err := c.gpg("", exec.Command("gpg", gpgBatchFlag, "--with-colons", "--fixed-list-mode", "--show-keys", "--", c.keyfile))
	if err != nil {
		c.error("Unreadable signing key", "gpg couldn't read "+c.keyfile+".")
		return false
	}
	keys := listKeys(string(listing))
	var parents []gpgKey
	for _, k := range keys {
		if k.kind == "pub" {
			parents = append(parents, k)
		}
	}
	if len(parents) != 1 {
		c.error("Not one signing key", c.keyfile+" has to hold exactly one key.")
		return false
	}
	parent := parents[0]

	current := currentSubkey(keys, c.now)
	if c.mode == signingKeySecretMode && !c.secret(parent, keys, current) {
		return false
	}

	if !acceptedAlgorithm(parent.algo) {
		c.unsupportedAlgorithm(fmt.Sprintf("%s is algorithm %s.", parent.fpr, parent.algo))
	}
	c.dates("parent", parent, parentRotateDays)
	if current == nil {
		c.error("No signing subkey", c.keyfile+" has no subkey that can still sign. Releases can't be signed until one is added.")
	} else {
		// The registry verifies with the actual signing subkey, so check its algorithm too.
		if !acceptedAlgorithm(current.algo) {
			c.unsupportedAlgorithm(fmt.Sprintf("The signing subkey %s is algorithm %s.", current.fpr, current.algo))
		}
		c.dates("signing subkey", *current, subkeyRotateDays)
	}
	if c.problems > 0 {
		return false
	}

	summary := "signing key: parent " + parent.fpr
	if !parent.expiresNever {
		summary += " expires " + isoDate(parent.expires)
	}
	summary += ", signing subkey " + current.fpr
	if !current.expiresNever {
		summary += " expires " + isoDate(current.expires)
	}
	summary += ", rotate by " + isoDate(current.created+subkeyRotateDays*day)
	if c.mode == signingKeySecretMode {
		summary += ". The secret signs, holds no parent, and matches " + c.keyfile
	}
	c.stdout.Println(summary)
	return true
}

func openDueFile(path string) (*os.File, error) {
	return cliout.OpenAppend(path, "due file", syscall.O_NOFOLLOW)
}

func (c *signingCheck) dates(what string, k gpgKey, rotateDays int64) {
	rotateAt := k.created + rotateDays*day
	if k.expiresNever {
		c.warning("No expiry", fmt.Sprintf("The %s %s never expires. A lost key would stay trusted for good.", what, k.fpr))
	} else if left := (k.expires - c.now) / day; left < minDaysLeft {
		c.error("Signing key near expiry", fmt.Sprintf("The %s %s expires on %s, in %d days. Rotate it now: see docs/release-signing.md.", what, k.fpr, isoDate(k.expires), left))
	}
	if c.now < rotateAt {
		return
	}
	c.warning("Signing key due to rotate", fmt.Sprintf("The %s %s was due to rotate on %s. See docs/release-signing.md.", what, k.fpr, isoDate(rotateAt)))
	if due := c.env["SIGNING_KEY_DUE_FILE"]; due != "" {
		expiry := "never"
		if !k.expiresNever {
			expiry = isoDate(k.expires)
		}
		f, err := openDueFile(due)
		if err == nil {
			_, err = fmt.Fprintf(f, "%s\t%s\t%s\t%s\n", what, k.fpr, isoDate(rotateAt), expiry)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			c.error("Due file not written", err.Error())
		}
	}
}

var fingerprintChars = regexp.MustCompile(`^[0-9A-Fa-f ]+$`)

func (c *signingCheck) secret(parent gpgKey, keys []gpgKey, current *gpgKey) bool {
	if !c.secretsSet() {
		return false
	}
	asSet, fpr, ok := c.fingerprintAsSet(parent)
	if !ok || !c.importSecret(asSet, fpr) {
		return false
	}
	work, err := os.MkdirTemp("", "sk-")
	if err != nil {
		c.error("Signing failed", err.Error())
		return false
	}
	verifier := filepath.Join(work, "public")
	defer func() {
		// #nosec G204 -- quiet pins the selected gpgconf path. The temporary verifier home is the value of --homedir and the agent cleanup arguments are fixed.
		quiet.Run(nil, "", exec.Command("gpgconf", gpgHomeDirFlag, verifier, "--kill", "all"))
		_ = os.RemoveAll(work)
	}()
	probe, sig, err := c.signProbe(work, verifier, asSet, fpr)
	if err != nil {
		c.error("Signing failed", err.Error())
		return false
	}
	c.verifyProbe(verifier, probe, sig, fpr, keys, current)
	return true
}

func (c *signingCheck) secretsSet() bool {
	for _, name := range []string{"GNUPGHOME", "GPG_PRIVATE_KEY", "GPG_KEY_FINGERPRINT", "GPG_PASSPHRASE_FILE"} {
		if c.env[name] == "" {
			c.error("Signing secret missing", name+" is not set.")
		}
	}
	if c.problems > 0 {
		return false
	}
	if _, err := os.Stat(c.env["GPG_PASSPHRASE_FILE"]); err != nil {
		c.error("Signing secret missing", "GPG_PASSPHRASE_FILE names no file.")
		return false
	}
	return true
}

func (c *signingCheck) fingerprintAsSet(parent gpgKey) (asSet, fpr string, ok bool) {
	// GitHub masks only the exact secret, so printing a normalized value could expose a pasted passphrase.
	asSet = c.env["GPG_KEY_FINGERPRINT"]
	if !fingerprintChars.MatchString(asSet) {
		var found []string
		for _, ch := range []struct{ c, name string }{{"\n", "a newline"}, {"\r", "a carriage return"}, {"\t", "a tab"}} {
			if strings.Contains(asSet, ch.c) {
				found = append(found, ch.name)
			}
		}
		holds := ""
		if len(found) > 0 {
			holds = " (it holds " + strings.Join(found, ", ") + ")"
		}
		c.error("Fingerprint isn't a fingerprint", fmt.Sprintf("TERRAFORM_PROVIDER_GPG_KEY_FINGERPRINT is %d characters, not only hex digits and spaces%s. Set it to %s with nothing around it. The value isn't shown, in case another secret was pasted there.",
			len([]rune(asSet)), holds, parent.fpr))
		return "", "", false
	}
	fpr = strings.ToUpper(strings.ReplaceAll(asSet, " ", ""))
	if fpr != parent.fpr {
		c.error("Fingerprint doesn't match", fmt.Sprintf("TERRAFORM_PROVIDER_GPG_KEY_FINGERPRINT (%d characters) doesn't name %s's key, %s. The value isn't shown, in case another secret was pasted there.",
			len([]rune(asSet)), c.keyfile, parent.fpr))
		return "", "", false
	}
	return asSet, fpr, true
}

func (c *signingCheck) importSecret(asSet, fpr string) bool {
	if _, err := c.gpg(c.env["GPG_PRIVATE_KEY"], exec.Command("gpg", gpgBatchFlag, "--import")); err != nil {
		c.error("Signing key didn't import", "gpg couldn't import TERRAFORM_PROVIDER_GPG_PRIVATE_KEY.")
		return false
	}
	// #nosec G204 -- gpg pins the selected absolute regular file. The checked fingerprint is one operand after -- with fixed listing flags.
	secretListing, err := c.gpg("", exec.Command("gpg", gpgBatchFlag, "--with-colons", "--fixed-list-mode", "--list-secret-keys", "--", asSet))
	if err != nil {
		c.error("Signing key not in the secret", "TERRAFORM_PROVIDER_GPG_PRIVATE_KEY holds no key "+fpr+".")
		return false
	}
	// Field 15 of a sec record is # when only a stub of the parent is there.
	// A full parent in GitHub could make new subkeys, letting anyone with the secret keep signing after rotation.
	secAlgo := ""
	for _, line := range strings.Split(string(secretListing), "\n") {
		f := append(strings.Split(line, ":"), make([]string, 16)...)
		if f[0] != "sec" {
			continue
		}
		if f[14] != "#" {
			c.error("Parent key in GitHub", "TERRAFORM_PROVIDER_GPG_PRIVATE_KEY holds the parent's secret part. Put the signing subkey only in GitHub: gpg --export-secret-subkeys.")
		}
		if secAlgo == "" {
			secAlgo = cmp.Or(f[3], "-")
		}
	}
	if !acceptedAlgorithm(secAlgo) {
		c.unsupportedAlgorithm("")
	}
	return true
}

func startAgent(home string) error {
	environment := append(os.Environ(), "GNUPGHOME="+home)
	launch := exec.Command("gpgconf", "--launch", "gpg-agent")
	launch.Env = environment
	if out, err := launch.CombinedOutput(); err != nil {
		return fmt.Errorf("start gpg-agent: %w: %s", err, out)
	}
	connect := exec.Command("gpg-connect-agent", "--no-autostart", "GETINFO pid", "/bye")
	connect.Env = environment
	out, err := connect.CombinedOutput()
	if err != nil || !bytes.HasPrefix(out, []byte("D ")) {
		return fmt.Errorf("check gpg-agent: %v: %s", err, out)
	}
	return nil
}

func (c *signingCheck) signProbe(work, verifier, asSet, fpr string) (probe, sig string, err error) {
	if err := os.Mkdir(verifier, 0o700); err != nil {
		return "", "", err
	}
	if err := startAgent(verifier); err != nil {
		return "", "", err
	}
	probe, sig = filepath.Join(work, "probe"), filepath.Join(work, "probe.sig")
	if err := os.WriteFile(probe, fmt.Appendf(nil, "release signing check %d\n", c.now), 0o600); err != nil {
		return "", "", err
	}
	// #nosec G204 -- gpg pins the selected absolute regular file. The passphrase path, checked fingerprint and signature path are values of fixed flags. The probe follows --.
	if _, err := c.gpg("", exec.Command("gpg", gpgBatchFlag, "--yes", "--pinentry-mode", "loopback", "--passphrase-file", c.env["GPG_PASSPHRASE_FILE"],
		"--local-user", asSet, "--output", sig, "--detach-sign", "--", probe)); err != nil {
		return "", "", fmt.Errorf("gpg couldn't sign with %s: %w", fpr, err)
	}
	return probe, sig, nil
}

func (c *signingCheck) verifyProbe(verifier, probe, sig, fpr string, keys []gpgKey, current *gpgKey) {
	// The first and last VALIDSIG fields identify the signer and the primary key.
	// #nosec G204 -- gpg pins the selected absolute regular file. The temporary home is a flag value and the public key path follows --.
	if _, err := c.gpg("", exec.Command("gpg", gpgBatchFlag, gpgHomeDirFlag, verifier, "--import", "--", c.keyfile)); err != nil {
		c.error("Unreadable signing key", "gpg couldn't import "+c.keyfile+" to verify against it.")
		return
	}
	holds := func(fp string, kind string) bool {
		return slices.ContainsFunc(keys, func(k gpgKey) bool { return k.fpr == fp && (kind == "" || k.kind == kind) })
	}
	// #nosec G204 -- quiet pins the selected GnuPG path. The temporary home is a flag value and both probe paths follow --.
	status, _ := quiet.Run(c.env.List(), "", exec.Command("gpg", gpgBatchFlag, gpgHomeDirFlag, verifier, "--status-fd=1", "--verify", "--", sig, probe))
	f := gpgstatus.ValidSignatureFields([]byte(status), func(f []string) bool { return len(f) > 9 && (f[2] == fpr || f[len(f)-1] == fpr) })
	if f == nil {
		// The secret's own keyring names the signing subkey, showing whether the committed key only lacks a new subkey.
		// #nosec G204 -- quiet pins the selected GnuPG path. The verify flags are fixed and both probe paths follow --.
		localStatus, _ := quiet.Run(c.env.List(), "", exec.Command("gpg", gpgBatchFlag, "--status-fd=1", "--verify", "--", sig, probe))
		own := gpgstatus.ValidSignatureFields([]byte(localStatus), func(f []string) bool { return f[len(f)-1] == fpr })
		if own != nil && !holds(own[2], "") {
			c.subkeyNotCommitted(own[2])
		} else {
			c.error("Signature doesn't verify", fmt.Sprintf("A signature made with the secret doesn't verify against %s as a signature from %s.", c.keyfile, fpr))
		}
		return
	}
	signer, signerAlgo := f[2], f[8]
	if !acceptedAlgorithm(signerAlgo) {
		c.unsupportedAlgorithm(fmt.Sprintf("GitHub signs with subkey %s, algorithm %s.", signer, signerAlgo))
	}
	switch {
	case current == nil || signer == current.fpr:
	case holds(signer, "sub"):
		c.error("GitHub has an old subkey", fmt.Sprintf("GitHub signs with subkey %s, and %s's current signing subkey is %s. Put the current subkey in TERRAFORM_PROVIDER_GPG_PRIVATE_KEY.", signer, c.keyfile, current.fpr))
	default:
		c.subkeyNotCommitted(signer)
	}
}

func (c *signingCheck) subkeyNotCommitted(signer string) {
	c.error("Subkey not committed", fmt.Sprintf("GitHub signs with subkey %s, which %s doesn't hold. Commit the public key from the vault.", signer, c.keyfile))
}
