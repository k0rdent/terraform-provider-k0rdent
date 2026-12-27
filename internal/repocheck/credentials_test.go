package repocheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What the pages owe a credential: no page builds or runs the
// provider from a fixed path under /tmp, which another user can create
// first, and none has a client secret typed on an export line, which goes
// into the shell's history. The real-API runs' own checks are in
// internal/realapi, and the demo's in internal/tools/demo.
func TestCredentialsStayOutOfThePagesHistory(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, root string) []string {
		t.Helper()
		var problems []string
		for _, doc := range []string{"walkthrough.md", "walkthrough-hardware.md", "walkthrough-api.md"} {
			body, err := os.ReadFile(filepath.Join(root, "docs", "guides", doc))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), "/tmp/") {
				problems = append(problems, "docs/guides/"+doc+" builds or runs the provider from a fixed path in /tmp")
			}
		}
		assignment := regexp.MustCompile(`(?m)(?:^|[ \t;&|])(?:export[ \t]+)?K0RDENT_CLIENT_SECRET=("[^"\n]*"|'[^'\n]*'|[^\s;&|]+)`)
		reference := regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*$|^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
		for _, doc := range []string{"README.md", "TESTING.md", "docs/index.md", "docs/guides/authentication.md",
			"templates/guides/authentication.md.tmpl", "docs/guides/auth-service-account.md",
			"templates/guides/auth-service-account.md.tmpl", "examples/provider/provider.tf"} {
			body, err := os.ReadFile(filepath.Join(root, doc))
			if err != nil {
				t.Fatal(err)
			}
			for _, match := range assignment.FindAllStringSubmatch(string(body), -1) {
				value := strings.TrimSpace(match[1])
				if strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) && len(value) >= 2 {
					value = value[1 : len(value)-1]
				}
				if !reference.MatchString(value) {
					problems = append(problems, doc+" has the client secret typed on the command line")
				}
			}
		}
		return problems
	}
	t.Run("current pages", func(t *testing.T) {
		for _, problem := range check(t, repoRoot(t)) {
			t.Error(problem)
		}
	})
	fixture := func(readme string) string {
		files := map[string]string{"README.md": readme}
		for _, name := range []string{"TESTING.md", "docs/index.md", "docs/guides/authentication.md", "templates/guides/authentication.md.tmpl", "docs/guides/auth-service-account.md",
			"templates/guides/auth-service-account.md.tmpl", "examples/provider/provider.tf",
			"docs/guides/walkthrough.md", "docs/guides/walkthrough-hardware.md", "docs/guides/walkthrough-api.md"} {
			files[name] = ""
		}
		return writeTree(t, files)
	}
	t.Run("unquoted literal", func(t *testing.T) {
		problems := check(t, fixture("```sh\nexport K0RDENT_CLIENT_SECRET=example-client-secret\n```\n"))
		if len(problems) == 0 || !strings.Contains(problems[0], "README.md has the client secret typed on the command line") {
			t.Fatalf("the unquoted client secret passed: %q", problems)
		}
	})
	t.Run("literal in a command sequence", func(t *testing.T) {
		problems := check(t, fixture("```sh\nprintf 'client secret: ' >&2 && export K0RDENT_CLIENT_SECRET=example-client-secret\n```\n"))
		if len(problems) == 0 || !strings.Contains(problems[0], "README.md has the client secret typed on the command line") {
			t.Fatalf("the command-sequence client secret passed: %q", problems)
		}
	})
	t.Run("reference with a literal suffix", func(t *testing.T) {
		problems := check(t, fixture("```sh\nexport K0RDENT_CLIENT_SECRET=$REFERENCE-example-client-secret\n```\n"))
		if len(problems) == 0 || !strings.Contains(problems[0], "README.md has the client secret typed on the command line") {
			t.Fatalf("the client secret suffix passed: %q", problems)
		}
	})
	t.Run("read without echo", func(t *testing.T) {
		readme := "```sh\nprintf 'client secret: ' >&2\nread -rs K0RDENT_CLIENT_SECRET && export K0RDENT_CLIENT_SECRET && echo >&2\n```\n"
		if problems := check(t, fixture(readme)); len(problems) > 0 {
			t.Fatalf("the documented read -rs form was refused: %q", problems)
		}
	})
}
