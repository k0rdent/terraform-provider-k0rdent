package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func TestVerifySignaturesIgnoresGitSignatureDisplay(t *testing.T) {
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		value, present := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if present {
				t.Setenv(key, value)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
	dir := t.TempDir()
	testGit(t, dir, "init", "-q")
	testGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	key := filepath.Join(t.TempDir(), "signing-key")
	cmd := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create signing key: %v\n%s", err, output)
	}
	publicKey, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	allowedSigners := filepath.Join(filepath.Dir(key), "allowed-signers")
	if err := os.WriteFile(allowedSigners, append([]byte("t@example.invalid "), publicKey...), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "config", "gpg.format", "ssh")
	testGit(t, dir, "config", "gpg.ssh.allowedSignersFile", allowedSigners)
	testGit(t, dir, "-c", "user.signingkey="+key, "commit", "-S", "--allow-empty", "-qm", "signed fixture")
	testGit(t, dir, "config", "log.showSignature", "true")
	commit := testGit(t, dir, "rev-parse", "HEAD")
	if display := testGit(t, dir, "log", "-1", "--format=%H"); display == commit {
		t.Fatal("Git did not display the fixture signature")
	}

	var calls []string
	query := func(args ...string) ([]byte, error) {
		id := strings.TrimPrefix(args[1], "repos/test/fixture/commits/")
		calls = append(calls, id)
		if id != commit {
			return nil, fmt.Errorf("signature display became part of the commit ID %q", id)
		}
		return []byte("true valid\n"), nil
	}
	var stdout, stderr bytes.Buffer
	got := verifySignatures(dir, commit+"^.."+commit, "test/fixture", query, cliout.New(&stdout), cliout.New(&stderr))
	if got != 0 || !slices.Equal(calls, []string{commit}) || stdout.String() != "signatures: 1 of 1 verified\nsignatures: PASS\n" || stderr.String() != "" {
		t.Fatalf("exit %d, calls %q, stdout %q, stderr %q", got, calls, stdout.String(), stderr.String())
	}
}

func TestSignatureLookupFailureIncludesGitHubDiagnostic(t *testing.T) {
	dir := t.TempDir()
	testGit(t, dir, "init", "-q")
	testGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	testGit(t, dir, "commit", "--allow-empty", "-qm", "head")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/repos/test/fixture/commits/") ||
			r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Errorf("unexpected verification request: %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusBadGateway)
		if _, err := io.WriteString(w, `{"message":"upstream unavailable"}`); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	base, err := url.Parse(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	api := githubREST{base: *base, client: server.Client(), token: func() string { return "fixture-token" }}
	var stdout, stderr bytes.Buffer
	code := verifySignatures(dir, "HEAD^..HEAD", "test/fixture", api.query, cliout.New(&stdout), cliout.New(&stderr))
	text := stderr.String()
	if code != 1 || !strings.Contains(text, "verification lookup failed") || !strings.Contains(text, "HTTP 502 Bad Gateway") || strings.Contains(text, "not-on-remote") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), text)
	}
}

func TestVerifySignatures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testGit(t, dir, "init", "-q")
	commit := func(subject string) string {
		t.Helper()
		testGit(t, dir, "commit", "--allow-empty", "-qm", subject)
		return testGit(t, dir, "rev-parse", "HEAD")
	}
	base := commit("base is outside the range")
	testGit(t, dir, "branch", "_base", base)
	good := commit("verified")
	bad := commit("unverified")
	missing := commit("not published")
	if err := os.WriteFile(filepath.Join(dir, "docs.md"), []byte("documentation\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "add", "docs.md")
	commit("track documentation")
	const repo = "test/fixture"
	responses := map[string]struct {
		body []byte
		err  error
	}{
		good:    {body: []byte("true valid\n")},
		bad:     {body: []byte("false unknown_key\n")},
		missing: {err: errors.New("commit is absent on the remote")},
	}
	for _, c := range []struct {
		name, rev, stdout, stderr string
		want                      int
		calls                     []string
	}{
		{name: "verified", rev: base + ".." + good, want: 0, calls: []string{good}, stdout: "signatures: 1 of 1 verified\nsignatures: PASS\n"},
		{name: "underscore ref", rev: "_base.." + good, want: 0, calls: []string{good}, stdout: "signatures: 1 of 1 verified\nsignatures: PASS\n"},
		{name: "mixed", rev: base + ".." + missing, want: 1, calls: []string{missing, bad, good},
			stdout: fmt.Sprintf("::error title=Unsigned commit::%s (unknown_key) by t: unverified\nsignatures: 1 of 3 verified\n", bad),
			stderr: fmt.Sprintf("  %s  verification lookup failed: commit is absent on the remote  t  not published\n  %s  unknown_key  t  unverified\nsignatures: FAIL - 2 commit(s) are not verified by GitHub against a key their author registered\n", missing, bad)},
		{name: "empty", rev: good + ".." + good, want: 0, stdout: "signatures: nothing to check in " + good + ".." + good + "\n"},
		{name: "invalid range", rev: "--all", want: 2, stderr: "signatures: invalid revision range"},
		{name: "tracked path", rev: "docs.md", want: 2, stderr: "signatures: invalid revision range"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			var calls []string
			query := func(args ...string) ([]byte, error) {
				t.Helper()
				if len(args) != 4 || args[0] != "api" || !strings.HasPrefix(args[1], "repos/"+repo+"/commits/") ||
					args[2] != "--jq" || !strings.Contains(args[3], ".commit.verification.verified") {
					t.Fatalf("unexpected verification request: %v", args)
				}
				id := strings.TrimPrefix(args[1], "repos/"+repo+"/commits/")
				calls = append(calls, id)
				response, ok := responses[id]
				if !ok {
					t.Fatalf("unexpected commit: %s", id)
				}
				return response.body, response.err
			}
			got := verifySignatures(dir, c.rev, repo, query, cliout.New(&stdout), cliout.New(&stderr))
			if got != c.want || !slices.Equal(calls, c.calls) || stdout.String() != c.stdout {
				t.Fatalf("exit %d, calls %v, stdout %q, stderr %q", got, calls, stdout.String(), stderr.String())
			}
			if c.name == "invalid range" || c.name == "tracked path" {
				if !strings.HasPrefix(stderr.String(), c.stderr) {
					t.Fatalf("invalid range stderr %q", stderr.String())
				}
			} else if stderr.String() != c.stderr {
				t.Fatalf("stderr %q, want %q", stderr.String(), c.stderr)
			}
		})
	}
}
