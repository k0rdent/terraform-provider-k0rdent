package repocheck

import (
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUpstreamDeprecationSuppressionsAreReviewed(t *testing.T) {
	reviewed := []string{
		// Standalone staticcheck and golangci-lint use separate directives.
		"internal/k0rdent/kubeconfig/reader.go k0rdent.ClientInterface.ListKubeconfigs",
		"internal/k0rdent/kubeconfig/reader.go k0rdent.ClientInterface.ListKubeconfigs",
	}

	root := repoRoot(t)
	cmd := exec.CommandContext(t.Context(), "git", "ls-files", "-c", "-o", "--exclude-standard", "-z", "--", "*.go")
	cmd.Dir = root
	files, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for name := range strings.SplitSeq(strings.TrimSuffix(string(files), "\x00"), "\x00") {
		found = append(found, upstreamSuppressions(t, root, name)...)
	}
	slices.Sort(found)
	if !slices.Equal(found, reviewed) {
		t.Errorf("upstream deprecation suppressions changed. Review the item and removal condition:\nfound %q\nreviewed %q", found, reviewed)
	}
}

func upstreamSuppressions(t *testing.T, root, name string) []string {
	t.Helper()
	positions := token.NewFileSet()
	src, err := parser.ParseFile(positions, filepath.Join(root, name), nil, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var entries []string
	for _, group := range src.Comments {
		for _, comment := range group.List {
			reason, ok := upstreamSuppressionReason(comment.Text)
			if !ok {
				continue
			}
			where := positions.Position(comment.Pos())
			item, condition, ok := strings.Cut(reason, ". Remove when ")
			if !ok || !strings.Contains(item, ".") || strings.Trim(condition, " .") == "" {
				t.Errorf("%s:%d: name the upstream item and use 'Remove when' to give its end condition", name, where.Line)
				continue
			}
			t.Logf("%s:%d: %s", name, where.Line, reason)
			entries = append(entries, name+" "+item)
		}
	}
	return entries
}

func upstreamSuppressionReason(comment string) (string, bool) {
	if rest, ok := strings.CutPrefix(comment, "//nolint:"); ok {
		linters, reason, _ := strings.Cut(rest, "//")
		for linter := range strings.SplitSeq(linters, ",") {
			if strings.TrimSpace(linter) == "staticcheck" {
				reason = strings.TrimSpace(reason)
				return strings.TrimPrefix(reason, "SA1019 "), !strings.HasPrefix(reason, "ST1003 ")
			}
		}
	}
	fields := strings.Fields(comment)
	if len(fields) >= 2 && (fields[0] == "//lint:ignore" || fields[0] == "//lint:file-ignore") && slices.Contains(strings.Split(fields[1], ","), "SA1019") {
		return strings.Join(fields[2:], " "), true
	}
	return "", false
}
