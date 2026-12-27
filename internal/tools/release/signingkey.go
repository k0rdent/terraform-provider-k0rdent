package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

const (
	gpgHomeDirFlag = "--homedir"
	ghBodyFlag     = "--body"
)

const (
	day               = 86400
	subkeyRotateDays  = 365
	parentRotateDays  = 1826
	minDaysLeft       = 90
	githubActionsUser = "github-actions[bot]"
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

// acceptedAlgorithm is whether registry.terraform.io takes the algorithm: RSA
// (1, 2, 3) and DSA (17). It rejects ECC, which gpg offers by default.
// Algorithm ids are from gpg's DETAILS.
func acceptedAlgorithm(algo string) bool {
	return slices.Contains([]string{"1", "2", "3", "17"}, algo)
}

func isoDate(sec int64) string { return time.Unix(sec, 0).UTC().Format("2006-01-02") }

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

func (c *signingCheck) gpg(stdin string, args ...string) ([]byte, error) {
	cmd := exec.Command("gpg", append([]string{"--batch"}, args...)...)
	cmd.Env = c.env.list()
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && strings.TrimSpace(stderr.String()) != "" {
		return out, fmt.Errorf("%s: %w", lastLine(stderr.String()), err)
	}
	return out, err
}

func (c *signingCheck) status(args ...string) []byte {
	out, _ := quiet.Run(c.env.list(), "", "gpg", append([]string{"--batch"}, args...)...)
	return []byte(out)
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
	listing, err := c.gpg("", "--with-colons", "--fixed-list-mode", "--show-keys", c.keyfile)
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
		// The registry verifies with the subkey that signed, so its algorithm
		// counts as much as the parent's.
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
		f, err := os.OpenFile(due, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // the file the caller names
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
	work, err := os.MkdirTemp("", "signing-check-")
	if err != nil {
		c.error("Signing failed", err.Error())
		return false
	}
	verifier := filepath.Join(work, "public")
	defer func() {
		quiet.Run(nil, "", "gpgconf", gpgHomeDirFlag, verifier, "--kill", "all")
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
	// The value is never printed, raw or cleaned up. GitHub masks a secret
	// only in the exact form it was set, so a passphrase pasted here by
	// mistake would show in the log uppercased or with its spaces gone.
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
	// Spaces and lowercase still sign, so they're dropped only for the
	// comparison. gpg gets the value as set, as the release passes it.
	fpr = strings.ToUpper(strings.ReplaceAll(asSet, " ", ""))
	if fpr != parent.fpr {
		c.error("Fingerprint doesn't match", fmt.Sprintf("TERRAFORM_PROVIDER_GPG_KEY_FINGERPRINT (%d characters) doesn't name %s's key, %s. The value isn't shown, in case another secret was pasted there.",
			len([]rune(asSet)), c.keyfile, parent.fpr))
		return "", "", false
	}
	return asSet, fpr, true
}

func (c *signingCheck) importSecret(asSet, fpr string) bool {
	if _, err := c.gpg(c.env["GPG_PRIVATE_KEY"], "--import"); err != nil {
		c.error("Signing key didn't import", "gpg couldn't import TERRAFORM_PROVIDER_GPG_PRIVATE_KEY.")
		return false
	}
	secretListing, err := c.gpg("", "--with-colons", "--fixed-list-mode", "--list-secret-keys", asSet)
	if err != nil {
		c.error("Signing key not in the secret", "TERRAFORM_PROVIDER_GPG_PRIVATE_KEY holds no key "+fpr+".")
		return false
	}
	// Field 15 of a sec record is # when only a stub of the parent is there.
	// A full parent in GitHub could make new subkeys, so anyone who reads the
	// secret could keep signing after a rotation.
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

func (c *signingCheck) signProbe(work, verifier, asSet, fpr string) (probe, sig string, err error) {
	if err := os.Mkdir(verifier, 0o700); err != nil {
		return "", "", err
	}
	probe, sig = filepath.Join(work, "probe"), filepath.Join(work, "probe.sig")
	if err := os.WriteFile(probe, fmt.Appendf(nil, "release signing check %d\n", c.now), 0o600); err != nil {
		return "", "", err
	}
	if _, err := c.gpg("", "--yes", "--pinentry-mode", "loopback", "--passphrase-file", c.env["GPG_PASSPHRASE_FILE"],
		"--local-user", asSet, "--output", sig, "--detach-sign", probe); err != nil {
		return "", "", fmt.Errorf("gpg couldn't sign with %s: %w", fpr, err)
	}
	return probe, sig, nil
}

func (c *signingCheck) verifyProbe(verifier, probe, sig, fpr string, keys []gpgKey, current *gpgKey) {
	// Verified with the committed key alone, as someone installing a release
	// would. VALIDSIG's first field is the key that signed, and its last the
	// primary key.
	if _, err := c.gpg("", gpgHomeDirFlag, verifier, "--import", c.keyfile); err != nil {
		c.error("Unreadable signing key", "gpg couldn't import "+c.keyfile+" to verify against it.")
		return
	}
	holds := func(fp string, kind string) bool {
		return slices.ContainsFunc(keys, func(k gpgKey) bool { return k.fpr == fp && (kind == "" || k.kind == kind) })
	}
	status := c.status(gpgHomeDirFlag, verifier, "--status-fd=1", "--verify", sig, probe)
	f := validSigFields(status, func(f []string) bool { return len(f) > 9 && (f[2] == fpr || f[len(f)-1] == fpr) })
	if f == nil {
		// The secret's own keyring names the subkey that signed, which says
		// whether the committed key is just missing a new subkey.
		own := validSigFields(c.status("--status-fd=1", "--verify", sig, probe), func(f []string) bool { return f[len(f)-1] == fpr })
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

func validSigFields(status []byte, ok func(f []string) bool) []string {
	for _, line := range strings.Split(string(status), "\n") {
		f := strings.Fields(line)
		if len(f) > 2 && f[0] == "[GNUPG:]" && f[1] == "VALIDSIG" && ok(f) {
			return f
		}
	}
	return nil
}

func (c *signingCheck) subkeyNotCommitted(signer string) {
	c.error("Subkey not committed", fmt.Sprintf("GitHub signs with subkey %s, which %s doesn't hold. Commit the public key from the vault.", signer, c.keyfile))
}

type labeledIssue struct {
	Number      int             `json:"number"`
	PullRequest json.RawMessage `json:"pull_request"`
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
}

type issueComment struct {
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

func remind(dueFile string, e env, gh gh, stdout *cliout.Writer) error {
	issues, err := rotationIssues(e["GH_REPO"], gh)
	if err != nil {
		return err
	}
	number := managedRotationIssue(issues)
	due := readDue(dueFile)
	if len(due) == 0 {
		if e["RESULT"] == "success" && number != "" {
			_, closeErr := gh("issue", "close", number, "--comment", "Rotated: the signing key check finds nothing due. "+e["RUN_URL"])
			return closeErr
		}
		return nil
	}

	title, body := rotationIssue(due, e["RUN_URL"])

	number, err = updateRotationIssue(gh, e["RUN_URL"], number, title, body, stdout)
	if err != nil {
		return err
	}
	return pointToRotationIssue(gh, e["GH_REPO"], issues, number)
}

const rotationLabel = "signing-key-rotation"

func rotationIssues(repo string, gh gh) ([]labeledIssue, error) {
	// Open labeled issues, oldest first. This endpoint also returns pull
	// requests, so they're dropped.
	out, err := gh("api", "repos/"+repo+"/issues?state=open&labels="+rotationLabel+"&sort=created&direction=asc&per_page=100")
	if err != nil {
		return nil, err
	}
	var issues []labeledIssue
	if err := json.Unmarshal(out, &issues); err != nil {
		return nil, fmt.Errorf("reading the labeled issues: %w", err)
	}
	issues = slices.DeleteFunc(issues, func(i labeledIssue) bool {
		return len(i.PullRequest) > 0 && string(i.PullRequest) != "null"
	})

	return issues, nil
}

func managedRotationIssue(issues []labeledIssue) string {
	for _, issue := range issues {
		if issue.User.Login == githubActionsUser {
			return strconv.Itoa(issue.Number)
		}
	}
	return ""
}

func updateRotationIssue(gh gh, runURL, number, title, body string, stdout *cliout.Writer) (string, error) {
	if number == "" {
		if _, err := gh("label", "create", rotationLabel, "--color", "FBCA04", "--description", "The release signing key is due to rotate"); err != nil {
			stdout.Printf("label %s not created, as it exists already or: %v\n", rotationLabel, err)
		}
		url, err := gh("issue", "create", "--title", title, "--label", rotationLabel, ghBodyFlag, body)
		if err != nil {
			return "", err
		}
		stdout.Println(strings.TrimSpace(string(url)))
		number = filepath.Base(strings.TrimSpace(string(url)))
	} else {
		before, err := gh("issue", "view", number, "--json", "title", "--jq", ".title")
		if err != nil {
			return "", err
		}
		if _, err := gh("issue", "edit", number, "--title", title, ghBodyFlag, body); err != nil {
			return "", err
		}
		if strings.TrimSpace(string(before)) != title {
			if _, err := gh("issue", "comment", number, ghBodyFlag, "Now due: "+title+". "+runURL); err != nil {
				return "", err
			}
		}
	}

	return number, nil
}

func pointToRotationIssue(gh gh, repo string, issues []labeledIssue, number string) error {
	const pointer = "<!-- signing-key-rotation pointer -->"
	for _, i := range issues {
		other := strconv.Itoa(i.Number)
		if other == number {
			continue
		}
		out, err := gh("api", "repos/"+repo+"/issues/"+other+"/comments?per_page=100")
		if err != nil {
			return err
		}
		var comments []issueComment
		if err := json.Unmarshal(out, &comments); err != nil {
			return fmt.Errorf("reading #%s's comments: %w", other, err)
		}
		if slices.ContainsFunc(comments, func(c issueComment) bool {
			return c.User.Login == githubActionsUser && strings.Contains(c.Body, pointer)
		}) {
			continue
		}
		if _, err := gh("issue", "comment", other, ghBodyFlag, "The signing key rotation is tracked in #"+number+", which the nightly keeps up to date. This issue isn't changed by it. "+pointer); err != nil {
			return err
		}
	}
	return nil
}

func readDue(dueFile string) []string {
	var due []string
	if raw, err := os.ReadFile(dueFile); err == nil { //nolint:gosec // the file the caller names
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) != "" {
				due = append(due, line)
			}
		}
	}
	return due
}

func rotationIssue(due []string, runURL string) (title, body string) {
	var b strings.Builder
	var kinds, dates []string
	b.WriteString("The release signing key is due to rotate.\n\n")
	for _, line := range due {
		f := append(strings.Split(line, "\t"), "", "", "", "")
		kind := f[0]
		if kind == "signing subkey" {
			kind = "subkey"
		}
		kinds = append(kinds, kind)
		dates = append(dates, f[2])
		fmt.Fprintf(&b, "- **%s** `%s`: rotate by %s, expires %s\n", f[0], f[1], f[2], f[3])
	}
	slices.Sort(kinds)
	slices.Sort(dates)
	title = fmt.Sprintf("Rotate the release signing %s (due %s)", strings.Join(slices.Compact(kinds), " and "), dates[0])
	b.WriteString("\nHow to rotate: the maintainers' runbook, kept with the key. After rotating, commit the new public key to `docs/signing-key.asc` and run **Check release signing**, as [docs/release-signing.md](docs/release-signing.md) says.\n")
	b.WriteString("\nThis issue closes itself once the nightly's signing key check finds nothing due.")
	if runURL != "" {
		b.WriteString(" Latest run: " + runURL)
	}
	return title, b.String()
}
