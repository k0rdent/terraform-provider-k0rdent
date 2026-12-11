package repocheck

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// make cli-pin writes a Terraform or OpenTofu release's checksums into
// ci/pinned-downloads.txt, which repoaudit install-cli checks every archive
// CI runs against. It writes them only when two sources agree on every
// platform. While a hold in holds_test.go covers the CLI, the second
// source has to be dated, by a server that isn't the vendor's, before the
// hold began: a release made with a leaked signing key verifies like any
// other. Lifting the hold lifts that date too.

const pinFile = "ci/pinned-downloads.txt"

// cliPlatforms are the GOOS_GOARCH pairs every CLI is pinned for: CI's
// linux_amd64 runners and the machines the suite runs on locally.
var cliPlatforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"}

// openTofuSigner is the fingerprint of the key OpenTofu signs its SHA256SUMS
// with, as get.opentofu.org's install script pins it.
const openTofuSigner = "E3E6E43D84CB852EADB0051D0C0AF313E5FD9F80"

// cliPinned is one release of a CLI and the SHA-256 of its zip archive for
// each platform, as repoaudit install-cli fetches it.
type cliPinned struct {
	name, version string
	sha256        map[string]string
}

func (c cliPinned) filename(platform string) string {
	return fmt.Sprintf("%s_%s_%s.zip", c.name, c.version, platform)
}

func (c cliPinned) url(platform string) string {
	if c.name == "tofu" {
		return fmt.Sprintf("https://github.com/opentofu/opentofu/releases/download/v%s/%s", c.version, c.filename(platform))
	}
	return fmt.Sprintf("https://releases.hashicorp.com/terraform/%s/%s", c.version, c.filename(platform))
}

// cliHold is the hold that covers cli's releases, if one does.
func cliHold(cli string, holds []hold) (hold, bool) {
	for _, h := range holds {
		if slices.Contains(h.clis, cli) {
			return h, true
		}
	}
	return hold{}, false
}

type fetcher func(string) ([]byte, error)

// getURL reads u, with GITHUB_TOKEN or GH_TOKEN for GitHub's API when one is
// set, since a runner's shared address runs out of unauthenticated requests.
// A failed read is tried twice more, since GitHub's API sometimes answers a
// slow page with a server error.
func getURL(u string) ([]byte, error) {
	var err error
	for range 3 {
		var raw []byte
		if raw, err = getOnce(u); err == nil {
			return raw, nil
		}
	}
	return nil, err
}

func getOnce(u string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil) //nolint:noctx // one read, with the client's timeout
	if err != nil {
		return nil, err
	}
	// The Internet Archive refuses Go's default user agent.
	req.Header.Set("User-Agent", "k0rdent-provider-repocheck")
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	if token != "" && strings.HasPrefix(u, "https://api.github.com/") {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// A pool of its own, not http.DefaultTransport, which another caller's
	// CloseIdleConnections can break a request on.
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}, Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if token == "" && strings.HasPrefix(u, "https://api.github.com/") && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) {
			return nil, fmt.Errorf("%s: %s. GitHub limits requests without a token. Set GITHUB_TOKEN or GH_TOKEN, for example to the output of gh auth token, and run it again", u, resp.Status)
		}
		return nil, fmt.Errorf("%s: %s", u, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

var cliPinFlag = flag.String("cli-pin", "", "make cli-pin: terraform/VERSION or tofu/VERSION to read from two sources and write into "+pinFile)

// make cli-pin. It reads the network, so nothing else runs it.
//
// Terraform: releases.hashicorp.com's SHA256SUMS, against HashiCorp's
// Homebrew formula at the commit that moved it to the version. While a hold
// covers Terraform, that commit has to have reached GitHub before the hold
// began, by GitHub's own record of the push. Without one, the second source
// is the Internet Archive's copy of each archive, captured before then.
//
// OpenTofu: the GitHub release's SHA256SUMS, whose .gpgsig has to verify
// against openTofuSigner, against the SHA-256 GitHub computed for each
// asset when it was uploaded.
func TestCLIPin(t *testing.T) {
	if *cliPinFlag == "" {
		t.Skip("not run: make cli-pin runs it with CLI and VERSION")
	}
	name, version, _ := strings.Cut(*cliPinFlag, "/")
	pin := cliPinned{name: name, version: version}
	var source string
	var err error
	switch name {
	case "terraform":
		var before time.Time
		if h, ok := cliHold(name, holds); ok {
			before = h.since
		}
		pin.sha256, source, err = terraformSums(pin, getURL, before)
	case "tofu":
		pin.sha256, source, err = tofuSums(t, pin, getURL)
	default:
		t.Fatalf("CLI is %q, not terraform or tofu", name)
	}
	if err != nil {
		t.Fatal(err)
	}
	released, err := vendorReleaseTime(name, version, "", getURL)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repoRoot(t), pinFile)
	raw, err := os.ReadFile(path) //nolint:gosec // the repository's pin file
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, withPin(raw, pin, source, released), 0o600); err != nil { //nolint:gosec // the repository's pin file
		t.Fatal(err)
	}
	t.Logf("wrote %s %s into %s: %s", name, version, pinFile, source)
}

// withPin is the pin file with pin's block, its comment, one line per
// platform and its release time, in place of any lines it had for that
// release, or at the end.
func withPin(raw []byte, pin cliPinned, source string, released time.Time) []byte {
	prefix := pin.name + " " + pin.version + " "
	var block []string
	line := "#"
	for _, word := range strings.Fields(source) {
		if len(line)+1+len(word) > 76 {
			block, line = append(block, line), "#"
		}
		line += " " + word
	}
	block = append(block, line)
	for _, p := range cliPlatforms {
		block = append(block, prefix+p+" "+pin.sha256[p])
	}
	block = append(block, prefix+"released "+released.UTC().Format(time.RFC3339Nano))
	var kept []string
	insert := -1
	for _, l := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if !strings.HasPrefix(l, prefix) {
			kept = append(kept, l)
			continue
		}
		for len(kept) > 0 && strings.HasPrefix(kept[len(kept)-1], "#") {
			kept = kept[:len(kept)-1]
		}
		if insert < 0 {
			insert = len(kept)
		}
	}
	if insert < 0 {
		kept, insert = append(kept, ""), len(kept)+1
	}
	return []byte(strings.Join(slices.Concat(kept[:insert], block, kept[insert:]), "\n") + "\n")
}

// terraformSums reads a Terraform release's checksums and a second source
// that agrees, which has to be dated before before when it isn't zero.
func terraformSums(pin cliPinned, get fetcher, before time.Time) (map[string]string, string, error) {
	raw, err := get(fmt.Sprintf("https://releases.hashicorp.com/terraform/%[1]s/terraform_%[1]s_SHA256SUMS", pin.version))
	if err != nil {
		return nil, "", err
	}
	sums, err := shaSums(raw, pin)
	if err != nil {
		return nil, "", err
	}
	first := fmt.Sprintf("releases.hashicorp.com's terraform_%s_SHA256SUMS, read %s", pin.version, time.Now().UTC().Format(time.DateOnly))
	commit, err := tapCommit(pin.version, get)
	if err != nil {
		return nil, "", err
	}
	var pushed time.Time
	if commit != "" {
		if pushed, err = tapPushed(commit, get); err != nil {
			return nil, "", err
		}
	}
	var second map[string]string
	var source string
	switch {
	case commit != "" && (before.IsZero() || (!pushed.IsZero() && pushed.Before(before))):
		formula, fetchErr := get("https://raw.githubusercontent.com/hashicorp/homebrew-tap/" + commit + "/Formula/terraform.rb")
		if fetchErr != nil {
			return nil, "", fetchErr
		}
		second = formulaSums(formula, pin)
		when := "a push older than GitHub's activity log"
		if !pushed.IsZero() {
			when = "pushed " + pushed.UTC().Format(time.RFC3339) + " by GitHub's activity log"
		}
		source = fmt.Sprintf("%s, matches Formula/terraform.rb in github.com/hashicorp/homebrew-tap at %s, %s.", first, commit, when)
	default:
		why := "The tap never carried " + pin.version
		if commit != "" {
			why = "GitHub's activity log doesn't show the tap's commit for " + pin.version + " pushed before " + before.Format(time.DateOnly)
		}
		var captured string
		if second, captured, err = archivedSums(pin, get, before); err != nil {
			return nil, "", fmt.Errorf("%s: %w", why, err)
		}
		source = fmt.Sprintf("%s. %s, so it matches the Internet Archive's copy of each archive (web.archive.org captures %s).", first, why, captured)
	}
	if err := agree(sums, second); err != nil {
		return nil, "", fmt.Errorf("terraform %s: %w", pin.version, err)
	}
	return sums, source, nil
}

// tapCommit is the newest commit whose message moves HashiCorp's formula to
// version, or "" when there's none. Its committer date is the committer's
// claim, so tapPushed dates it.
func tapCommit(version string, get fetcher) (string, error) {
	bump := regexp.MustCompile(`^Bump terraform to ` + regexp.QuoteMeta(version) + `(\s|$)`)
	for page := 1; page <= 5; page++ {
		raw, err := get(fmt.Sprintf("https://api.github.com/repos/hashicorp/homebrew-tap/commits?path=Formula/terraform.rb&per_page=100&page=%d", page))
		if err != nil {
			return "", err
		}
		var commits []struct {
			SHA    string
			Commit struct{ Message string }
		}
		if err := json.Unmarshal(raw, &commits); err != nil {
			return "", fmt.Errorf("the tap's commit list: %w", err)
		}
		for _, c := range commits {
			if bump.MatchString(c.Commit.Message) {
				return c.SHA, nil
			}
		}
		if len(commits) < 100 {
			break
		}
	}
	return "", nil
}

// tapPushed is when GitHub recorded the push that put commit at the tip of
// the tap's main branch, from its activity log, which covers about the last
// 90 days. It's zero when the log has no such push.
func tapPushed(commit string, get fetcher) (time.Time, error) {
	raw, err := get("https://api.github.com/repos/hashicorp/homebrew-tap/activity?ref=refs/heads/main&activity_type=push&per_page=100")
	if err != nil {
		return time.Time{}, err
	}
	var pushes []struct {
		After     string    `json:"after"`
		Timestamp time.Time `json:"timestamp"`
	}
	if err := json.Unmarshal(raw, &pushes); err != nil {
		return time.Time{}, fmt.Errorf("the tap's activity log: %w", err)
	}
	for _, p := range pushes {
		if p.After == commit {
			return p.Timestamp, nil
		}
	}
	return time.Time{}, nil
}

// formulaSums reads each platform's sha256 from a Homebrew formula.
func formulaSums(formula []byte, pin cliPinned) map[string]string {
	sums := map[string]string{}
	for _, m := range regexp.MustCompile(`url "[^"]*/([^"/]+)"\s+sha256 "([0-9a-f]{64})"`).FindAllSubmatch(formula, -1) {
		for _, p := range cliPlatforms {
			if string(m[1]) == pin.filename(p) {
				sums[p] = string(m[2])
			}
		}
	}
	return sums
}

// archivedSums hashes the Internet Archive's newest capture of each
// archive, from before before when it isn't zero, and names the captures.
// A capture's time is the Archive's own.
func archivedSums(pin cliPinned, get fetcher, before time.Time) (map[string]string, string, error) {
	sums := map[string]string{}
	var stamps []string
	for _, p := range cliPlatforms {
		index := "https://web.archive.org/cdx/search/cdx?output=json&filter=statuscode:200&url=" + url.QueryEscape(pin.url(p))
		if !before.IsZero() {
			index += "&to=" + before.Add(-time.Second).UTC().Format("20060102150405")
		}
		raw, err := get(index)
		if err != nil {
			return nil, "", err
		}
		var rows [][]string
		if json.Unmarshal(raw, &rows) != nil || len(rows) < 2 || len(rows[len(rows)-1]) < 2 {
			return nil, "", fmt.Errorf("terraform %s: no Internet Archive capture of %s to check it against. Find another source and write it in the comment above the release's lines", pin.version, pin.filename(p))
		}
		stamp := rows[len(rows)-1][1]
		captured, err := time.Parse("20060102150405", stamp)
		if err != nil {
			return nil, "", fmt.Errorf("terraform %s: Internet Archive capture timestamp %q is malformed: %w", pin.version, stamp, err)
		}
		if captured.Format("20060102150405") != stamp {
			return nil, "", fmt.Errorf("terraform %s: Internet Archive capture timestamp %q is not a 14-digit timestamp", pin.version, stamp)
		}
		if !before.IsZero() && !captured.Before(before) {
			return nil, "", fmt.Errorf("terraform %s: Internet Archive capture %s is not strictly before %s", pin.version, stamp, before.UTC().Format("20060102150405"))
		}
		archive, err := get("https://web.archive.org/web/" + stamp + "id_/" + pin.url(p))
		if err != nil {
			return nil, "", err
		}
		sums[p] = fmt.Sprintf("%x", sha256.Sum256(archive))
		stamps = append(stamps, stamp)
	}
	slices.Sort(stamps)
	return sums, strings.Join(slices.Compact(stamps), " and "), nil
}

func tofuSums(t *testing.T, pin cliPinned, get fetcher) (map[string]string, string, error) {
	base := fmt.Sprintf("https://github.com/opentofu/opentofu/releases/download/v%[1]s/tofu_%[1]s_SHA256SUMS", pin.version)
	files := map[string][]byte{}
	for name, u := range map[string]string{"sums": base, "sums.sig": base + ".gpgsig", "key.asc": "https://get.opentofu.org/opentofu.asc"} {
		raw, err := get(u)
		if err != nil {
			return nil, "", err
		}
		files[name] = raw
	}
	if err := verifyTofuSignature(t.TempDir(), files); err != nil {
		return nil, "", fmt.Errorf("tofu_%s_SHA256SUMS: %w", pin.version, err)
	}
	sums, err := shaSums(files["sums"], pin)
	if err != nil {
		return nil, "", err
	}
	release, err := get("https://api.github.com/repos/opentofu/opentofu/releases/tags/v" + pin.version)
	if err != nil {
		return nil, "", err
	}
	digests, err := assetDigests(release, pin)
	if err != nil {
		return nil, "", err
	}
	if err := agree(sums, digests); err != nil {
		return nil, "", fmt.Errorf("tofu %s: %w", pin.version, err)
	}
	return sums, fmt.Sprintf("tofu_%s_SHA256SUMS on the GitHub release, read %s, whose .gpgsig verifies against OpenTofu's key %s, matches the SHA-256 GitHub computed for each asset at upload.",
		pin.version, time.Now().UTC().Format(time.DateOnly), openTofuSigner), nil
}

// assetDigests reads the SHA-256 GitHub computed for each platform's
// archive from a release record.
func assetDigests(release []byte, pin cliPinned) (map[string]string, error) {
	var r struct {
		Assets []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(release, &r); err != nil {
		return nil, fmt.Errorf("the release record: %w", err)
	}
	digests := map[string]string{}
	for _, a := range r.Assets {
		for _, p := range cliPlatforms {
			if a.Name == pin.filename(p) {
				digests[p] = strings.TrimPrefix(a.Digest, "sha256:")
			}
		}
	}
	return digests, nil
}

// verifyTofuSignature checks sums.sig over sums with key.asc, in a keyring
// of its own, and requires the signer to be openTofuSigner.
func verifyTofuSignature(dir string, files map[string][]byte) error {
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
	}
	// Short, since gpg's sockets go in it and a long test directory breaks them.
	home, err := os.MkdirTemp("", "gpg")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	if out, err := exec.Command("gpg", "--homedir", home, "--batch", "--import", filepath.Join(dir, "key.asc")).CombinedOutput(); err != nil {
		return fmt.Errorf("couldn't import OpenTofu's key: %w: %s", err, out)
	}
	var status bytes.Buffer
	verify := exec.Command("gpg", "--homedir", home, "--batch", "--status-fd=1", "--verify", filepath.Join(dir, "sums.sig"), filepath.Join(dir, "sums"))
	verify.Stdout, verify.Stderr = &status, io.Discard
	if err := verify.Run(); err != nil || !regexp.MustCompile(`(?m)^\[GNUPG:\] VALIDSIG \S+ .* `+openTofuSigner+`$`).Match(status.Bytes()) {
		return fmt.Errorf("the signature doesn't verify against %s", openTofuSigner)
	}
	return nil
}

// shaSums reads each platform's checksum from a SHA256SUMS file, and fails
// when one is missing.
func shaSums(raw []byte, pin cliPinned) (map[string]string, error) {
	sums := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			for _, p := range cliPlatforms {
				if f[1] == pin.filename(p) {
					sums[p] = f[0]
				}
			}
		}
	}
	for _, p := range cliPlatforms {
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(sums[p]) {
			return nil, fmt.Errorf("%s %s's SHA256SUMS has no checksum for %s", pin.name, pin.version, pin.filename(p))
		}
	}
	return sums, nil
}

// agree fails unless two sources give the same checksum for every platform.
func agree(first, second map[string]string) error {
	var problems []error
	for _, p := range cliPlatforms {
		switch {
		case second[p] == "":
			problems = append(problems, fmt.Errorf("the second source has no checksum for %s", p))
		case first[p] != second[p]:
			problems = append(problems, fmt.Errorf("%s is %s in SHA256SUMS and %s in the second source", p, first[p], second[p]))
		}
	}
	return errors.Join(problems...)
}

// The second source has to agree on every platform, and while a hold is on
// it has to be dated before the hold by a server: the tap's push, or the
// Archive's capture. With no hold, the tap counts whenever it was pushed.
// make cli-pin replaces a release's block rather than adding a second.
func TestCLIPinNeedsTwoSourcesThatAgree(t *testing.T) {
	t.Parallel()
	pin := cliPinned{name: "terraform", version: "1.17.3"}
	sums := map[string]string{}
	var lines []string
	for i, p := range cliPlatforms {
		sums[p] = fmt.Sprintf("%x", sha256.Sum256([]byte(p)))
		lines = append(lines, fmt.Sprintf("%s  %s", sums[p], pin.filename(p)), fmt.Sprintf("%064d  terraform_1.17.3_windows_%d.zip", i, i))
	}
	read, err := shaSums([]byte(strings.Join(lines, "\n")), pin)
	if err != nil || agree(sums, read) != nil {
		t.Fatalf("SHA256SUMS read as %v, %v", read, err)
	}
	if _, err = shaSums([]byte(strings.Join(lines[2:], "\n")), pin); err == nil || !strings.Contains(err.Error(), cliPlatforms[0]) {
		t.Fatalf("SHA256SUMS without %s was accepted: %v", cliPlatforms[0], err)
	}
	var formula strings.Builder
	for _, p := range cliPlatforms {
		fmt.Fprintf(&formula, "  if OS.mac?\n    url \"%s\"\n    sha256 \"%s\"\n  end\n", pin.url(p), sums[p])
	}
	if err = agree(sums, formulaSums([]byte(formula.String()), pin)); err != nil {
		t.Fatalf("a formula that agrees was refused: %v", err)
	}
	if err = agree(sums, formulaSums([]byte(strings.Replace(formula.String(), sums["linux_amd64"], strings.Repeat("0", 64), 1)), pin)); err == nil || !strings.Contains(err.Error(), "linux_amd64 is") {
		t.Fatalf("a formula with another linux_amd64 checksum was accepted: %v", err)
	}
	if err = agree(sums, formulaSums([]byte(strings.Replace(formula.String(), pin.filename("darwin_arm64"), "terraform_1.17.3_darwin_arm.zip", 1)), pin)); err == nil || !strings.Contains(err.Error(), "no checksum for darwin_arm64") {
		t.Fatalf("a formula without darwin_arm64 was accepted: %v", err)
	}

	// The tap's commit for 1.17.3, its committer date claiming November, and
	// GitHub's record of when it was really pushed.
	heldFrom := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	archiveStamp := "20261201000000"
	site := func(pushed string, archived bool, formulaText string) fetcher {
		return func(u string) ([]byte, error) {
			switch {
			case strings.Contains(u, "_SHA256SUMS"):
				return []byte(strings.Join(lines, "\n")), nil
			case strings.Contains(u, "/commits?"):
				return []byte(`[{"sha": "x", "commit": {"message": "Bump terraform to 1.17.30"}}, {"sha": "c173", "commit": {"message": "Bump terraform to 1.17.3 (#9)"}}]`), nil
			case strings.Contains(u, "/activity?"):
				return fmt.Appendf(nil, `[{"after": "other", "timestamp": "2026-11-01T00:00:00Z"}, {"after": "c173", "timestamp": %q}]`, pushed), nil
			case strings.Contains(u, "Formula/terraform.rb"):
				return []byte(formulaText), nil
			case strings.Contains(u, "cdx/search"):
				parsed, parseErr := url.Parse(u)
				if parseErr != nil || parsed.Query().Get("to") != "20261204235959" {
					return nil, fmt.Errorf("archive query has the wrong cutoff: %s", u)
				}
				if !archived {
					return []byte(`[]`), nil
				}
				return fmt.Appendf(nil, `[["urlkey","timestamp"],["k",%q]]`, archiveStamp), nil
			case strings.Contains(u, "web.archive.org/web/"):
				for _, p := range cliPlatforms {
					if strings.HasSuffix(u, pin.filename(p)) {
						return []byte(p), nil
					}
				}
			}
			return nil, fmt.Errorf("unexpected fetch %s", u)
		}
	}
	good := formula.String()
	if _, source, sumsErr := terraformSums(pin, site("2026-12-02T15:21:00Z", false, good), heldFrom); sumsErr != nil || !strings.Contains(source, "at c173, pushed 2026-12-02T15:21:00Z by GitHub's activity log") {
		t.Fatalf("a tap commit pushed before the hold was refused: %q, %v", source, sumsErr)
	}
	if _, _, sumsErr := terraformSums(pin, site("2026-12-06T00:00:00Z", false, good), heldFrom); sumsErr == nil || !strings.Contains(sumsErr.Error(), "doesn't show the tap's commit for 1.17.3 pushed before 2026-12-05") {
		t.Fatalf("a tap commit pushed after the hold began was accepted: %v", sumsErr)
	}
	if _, source, sumsErr := terraformSums(pin, site("2026-12-06T00:00:00Z", true, good), heldFrom); sumsErr != nil || !strings.Contains(source, "Internet Archive's copy") {
		t.Fatalf("an Archive capture from before the hold wasn't taken in the tap's place: %q, %v", source, sumsErr)
	}
	for _, stamp := range []string{"20261205165958", "20261205000000", "20261201000000.5", "not-a-timestamp"} {
		archiveStamp = stamp
		if _, _, sumsErr := terraformSums(pin, site("2026-12-06T00:00:00Z", true, good), heldFrom); sumsErr == nil {
			t.Errorf("accepted archive capture %q at or after cutoff %v, or malformed", stamp, heldFrom)
		}
	}
	if _, source, sumsErr := terraformSums(pin, site("2026-12-06T00:00:00Z", false, good), time.Time{}); sumsErr != nil || !strings.Contains(source, "pushed 2026-12-06") {
		t.Fatalf("with no hold, a tap commit pushed after 2026-12-05 was refused: %q, %v", source, sumsErr)
	}
	if _, _, sumsErr := terraformSums(pin, site("2026-12-02T15:21:00Z", false, strings.Replace(good, sums["linux_arm64"], strings.Repeat("1", 64), 1)), heldFrom); sumsErr == nil || !strings.Contains(sumsErr.Error(), "linux_arm64 is") {
		t.Fatalf("a tap formula that disagrees was accepted: %v", sumsErr)
	}

	// OpenTofu's second source: GitHub's digest of each asset.
	tofu := cliPinned{name: "tofu", version: "1.13.11"}
	var assets []string
	for _, p := range cliPlatforms {
		assets = append(assets, fmt.Sprintf(`{"name": %q, "digest": "sha256:%s"}`, tofu.filename(p), sums[p]))
	}
	digests, err := assetDigests([]byte(`{"assets": [`+strings.Join(assets, ",")+`]}`), tofu)
	if err != nil || agree(sums, digests) != nil {
		t.Fatalf("asset digests read as %v, %v", digests, err)
	}
	digests["darwin_amd64"] = strings.Repeat("2", 64)
	if agree(sums, digests) == nil {
		t.Fatal("an asset digest that disagrees was accepted")
	}

	pin = cliPinned{name: "terraform", version: "1.17.2", sha256: sums}
	file := "# header\n\n# old source\nterraform 1.17.2 linux_amd64 " + strings.Repeat("e", 64) + "\nterraform 1.17.2 released 2026-11-11T11:57:56.765Z\n\n# other\ntofu 1.13.11 linux_amd64 " + strings.Repeat("f", 64) + "\n"
	out := string(withPin([]byte(file), pin, "new source", time.Date(2026, 11, 11, 11, 57, 56, 765e6, time.UTC)))
	if strings.Contains(out, "old source") || !strings.Contains(out, "# new source\nterraform 1.17.2 darwin_amd64 ") || strings.Count(out, "terraform 1.17.2 ") != 5 ||
		strings.Count(out, "terraform 1.17.2 released 2026-11-11T11:57:56.765Z\n") != 1 ||
		strings.Index(out, "terraform 1.17.2") > strings.Index(out, "tofu 1.13.11") {
		t.Fatalf("make cli-pin wrote:\n%s", out)
	}
}

// The cutoff comes from the hold: Terraform is held from 2026-12-05 today,
// and a CLI no hold names has no cutoff.
func TestCLIPinCutoffIsTheHolds(t *testing.T) {
	t.Parallel()
	h, ok := cliHold("terraform", holds)
	if !ok || !h.since.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Terraform's hold is %v, %v", h.since, ok)
	}
	if _, ok := cliHold("tofu", holds); ok {
		t.Fatal("a hold covers OpenTofu")
	}
	if _, ok := cliHold("terraform", nil); ok {
		t.Fatal("with the hold lifted, Terraform still has a cutoff")
	}
}
