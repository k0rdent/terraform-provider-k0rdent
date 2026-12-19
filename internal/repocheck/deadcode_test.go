package repocheck

import (
	"bufio"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// deadCodeKept lists each function the provider binary never reaches that
// stays anyway, one per line: package path from the module root, a dot, the
// name, a tab and the reason.
const deadCodeKept = "ci/deadcode-kept.tsv"

// TestDeadCodeProblemsSeesBothWays shows the comparison refuses an unlisted
// function and a listed one that's reachable again.
func TestDeadCodeProblemsSeesBothWays(t *testing.T) {
	unreachable := map[string]string{"internal/p.a": "internal/p/a.go:3", "internal/p.b": "internal/p/b.go:3"}
	kept := map[string]string{"internal/p.a": "used by a test", "internal/p.c": "used by a tool"}
	got := deadCodeProblems(unreachable, kept)
	if len(got) != 2 || !strings.Contains(got[0], "internal/p.b") || !strings.Contains(got[1], "internal/p.c") {
		t.Errorf("deadCodeProblems = %q, want the unlisted internal/p.b, then the reachable internal/p.c", got)
	}
	if got := deadCodeProblems(unreachable, map[string]string{"internal/p.a": "x", "internal/p.b": "y"}); len(got) != 0 {
		t.Errorf("deadCodeProblems = %q for a list that matches, want none", got)
	}
}

func TestReadDeadCodeKeptWantsAReason(t *testing.T) {
	for _, body := range []string{"internal/p.a\n", "internal/p.a\t \n", "internal/p.a\tx\ninternal/p.a\ty\n"} {
		p := filepath.Join(t.TempDir(), "kept.tsv")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readDeadCodeKept(p); err == nil {
			t.Errorf("readDeadCodeKept(%q) = nil error, want one", body)
		}
	}
}

func readDeadCodeKept(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	kept := map[string]string{}
	scanner := bufio.NewScanner(f)
	for line := 1; scanner.Scan(); line++ {
		name, reason, _ := strings.Cut(scanner.Text(), "\t")
		switch {
		case strings.TrimSpace(reason) == "":
			return nil, fmt.Errorf("%s:%d: %q has no reason after a tab", path, line, name)
		case kept[name] != "":
			return nil, fmt.Errorf("%s:%d: %q is listed twice", path, line, name)
		}
		kept[name] = reason
	}
	return kept, scanner.Err()
}

func deadCodeProblems(unreachable, kept map[string]string) []string {
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(unreachable)) {
		if _, ok := kept[name]; !ok {
			problems = append(problems, fmt.Sprintf("%s (%s) is never reached from the provider's main package. "+
				"Delete it, or add it to %s with the reason it stays", name, unreachable[name], deadCodeKept))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		if _, ok := unreachable[name]; !ok {
			problems = append(problems, fmt.Sprintf("%s is listed in %s but is reached now, or is gone. Take its line out",
				name, deadCodeKept))
		}
	}
	return problems
}
