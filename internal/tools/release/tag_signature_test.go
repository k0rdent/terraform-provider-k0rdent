package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func TestReleaseRequiresVerifiedTag(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testGit(t, dir, "init", "-q", "-b", "main")
	testGit(t, dir, "commit", "-q", "--allow-empty", "-m", "release")
	commit := testGit(t, dir, "rev-parse", "HEAD")
	testGit(t, dir, "update-ref", mainRef, commit)
	testGit(t, dir, "tag", "v0.1.0")
	testGit(t, dir, "tag", "-a", "-m", "release", "v0.1.1")
	tagObject := testGit(t, dir, "rev-parse", "v0.1.1")
	for _, tc := range []struct {
		name, tag, responseSHA, responseCommit, reason string
		verified, ok                                   bool
	}{
		{name: "lightweight", tag: "v0.1.0"},
		{name: "unsigned annotated", tag: "v0.1.1", responseSHA: tagObject, responseCommit: commit, reason: "unsigned"},
		{name: "unknown key", tag: "v0.1.1", responseSHA: tagObject, responseCommit: commit, reason: "unknown_key"},
		{name: "wrong object", tag: "v0.1.1", responseSHA: commit, responseCommit: commit, verified: true, reason: "valid"},
		{name: "wrong target", tag: "v0.1.1", responseSHA: tagObject, responseCommit: tagObject, verified: true, reason: "valid"},
		{name: "verified", tag: "v0.1.1", responseSHA: tagObject, responseCommit: commit, verified: true, reason: "valid", ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			output := filepath.Join(t.TempDir(), "output")
			query := func(args ...string) ([]byte, error) {
				switch path := args[len(args)-1]; path {
				case "repos/k0rdent/test/releases?per_page=100":
					return []byte("[]"), nil
				case "repos/k0rdent/test/git/tags/" + tagObject:
					return verifiedTagResponse(tc.responseSHA, tc.tag, tc.responseCommit, tc.verified, tc.reason), nil
				default:
					return nil, fmt.Errorf("unexpected GitHub query %q", path)
				}
			}
			code := validateTag(tagValidation{env: env{"GITHUB_REF": "refs/heads/main", "GITHUB_REPOSITORY": "k0rdent/test",
				"GITHUB_OUTPUT": output, "RELEASE_TAG": tc.tag}, gh: query, dir: dir, out: cliout.New(&out)})
			if tc.ok {
				if code != 0 {
					t.Fatalf("the verified tag was refused: %s", &out)
				}
				return
			}
			if code != 1 || !strings.Contains(out.String(), "Release tag signature") {
				t.Fatalf("exit %d, want signature refusal: %s", code, &out)
			}
			if _, err := os.Stat(output); !os.IsNotExist(err) {
				t.Errorf("refused tag wrote release outputs: %v", err)
			}
		})
	}
}

func verifiedTagResponse(id, tag, commit string, verified bool, reason string) []byte {
	return fmt.Appendf(nil, `{"sha":%q,"tag":%q,"object":{"type":"commit","sha":%q},"verification":{"verified":%t,"reason":%q}}`,
		id, tag, commit, verified, reason)
}
