// Command cbdgate reads the `go test -v` output of the release's CBD recovery
// test and passes only if its five gate cases passed. A cluster and a network
// with a fixed create_token are replaced unchanged under
// create_before_destroy, a failing dependent or one SIGINT stops the apply,
// and the next apply must keep the object.
//
// The release workflow runs the whole parent test in a job of its own, which
// uploads only the log. A job that never checks out the tag builds this
// checker from main, fetches the log's artifact by id and runs
// `cbdgate ARTIFACT_ZIP SHA256`: the zip's digest has to be the one the
// upload reported before its one file is read. `cbdgate LOG` reads a log
// directly.
//
// A -run that matches no test passes in Go and a skipped case isn't a tested
// one, so each case has to pass exactly once by its exact name. Go renames a
// second subtest with a name already taken to name#01, so a test that runs a
// case's name first would push the real case out from under that name. Any
// #NN name is refused.
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// cbdRecoveryTest is the acceptance test that holds the five cases.
const cbdRecoveryTest = "TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject"

// cbdRecoveryCases are the five cases' full names.
var cbdRecoveryCases = []string{
	cbdRecoveryTest + "/cluster/fixed-token/interrupted-claim",
	cbdRecoveryTest + "/cluster/fixed-token/dependent-fails",
	cbdRecoveryTest + "/cluster/fixed-token/sigint",
	cbdRecoveryTest + "/network/fixed-token/dependent-fails",
	cbdRecoveryTest + "/network/fixed-token/sigint",
}

// maxLog bounds what the checker reads from an artifact. The whole parent
// test's -v log is a few megabytes.
const maxLog = 64 << 20

var (
	// testResult is the line go test -v prints when a test ends.
	testResult = regexp.MustCompile(`^\s*--- (PASS|FAIL|SKIP): (\S+) \(`)
	// parentPass is the parent's own result line, which go test prints at
	// the start of a line only once every subtest has passed.
	parentPass = regexp.MustCompile(`^--- PASS: ` + regexp.QuoteMeta(cbdRecoveryTest) + ` \(`)
	// failedOrSkipped is that line for a failure or a skip anywhere in a
	// line, so output that runs into it still counts.
	failedOrSkipped = regexp.MustCompile(`--- (FAIL|SKIP):`)
	// renamed is a subtest of the parent that Go renamed because an earlier
	// subtest took its name, anywhere in a line.
	renamed = regexp.MustCompile(regexp.QuoteMeta(cbdRecoveryTest) + `/\S*#[0-9]+`)
	// sha256Hex is the digest upload-artifact reports, without its prefix.
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 && len(args) != 2 {
		fmt.Fprintln(stderr, "usage: cbdgate GO_TEST_V_LOG\n       cbdgate ARTIFACT_ZIP SHA256")
		return 2
	}
	log, err := readLog(args)
	if err != nil {
		fmt.Fprintf(stderr, "cbdgate: %v\n", err)
		return 1
	}
	problems, err := check(bytes.NewReader(log))
	if err != nil {
		fmt.Fprintf(stderr, "cbdgate: read %s: %v\n", args[0], err)
		return 1
	}
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(stderr, "cbdgate: %s\n", p)
		}
		fmt.Fprintf(stderr, "cbdgate: want %s to pass, with each of these %d cases passing once under its own name, and nothing failed, skipped or renamed:\n  %s\n",
			cbdRecoveryTest, len(cbdRecoveryCases), strings.Join(cbdRecoveryCases, "\n  "))
		return 1
	}
	fmt.Fprintf(stdout, "cbdgate: %d of %d CBD recovery cases passed\n", len(cbdRecoveryCases), len(cbdRecoveryCases))
	return 0
}

// readLog reads a log, or the one file in an artifact zip whose sha256 is
// the second argument.
func readLog(args []string) ([]byte, error) {
	raw, err := readFile(args[0])
	if err != nil {
		return nil, err
	}
	if len(args) == 1 {
		return raw, nil
	}
	return artifactLog(raw, args[1])
}

func readFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(path))
}

func artifactLog(raw []byte, digest string) ([]byte, error) {
	want := strings.TrimPrefix(digest, "sha256:")
	if !sha256Hex.MatchString(want) {
		return nil, fmt.Errorf("the artifact digest %q isn't a sha256 in hex", digest)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != want {
		return nil, fmt.Errorf("the artifact's sha256 is %s, and its upload reported %s", got, want)
	}
	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("the artifact isn't a zip: %w", err)
	}
	if len(archive.File) != 1 || !archive.File[0].Mode().IsRegular() {
		var names []string
		for _, f := range archive.File {
			names = append(names, f.Name)
		}
		return nil, fmt.Errorf("the artifact must hold one log file, and it holds %q", names)
	}
	f, err := archive.File[0].Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	log, err := io.ReadAll(io.LimitReader(f, maxLog+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("read %s from the artifact: %w", archive.File[0].Name, err)
	case len(log) > maxLog:
		return nil, errors.New("the artifact's log is over 64 MiB")
	}
	return log, nil
}

// check reads go test -v output and returns why it isn't the parent test
// passing with each of the five cases passing once under its own name.
func check(r io.Reader) ([]string, error) {
	cases := cbdCaseResults{passed: map[string]int{}, empty: map[string]int{}}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		cases.addLine(scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return cases.verdict(), nil
}

func (cases *cbdCaseResults) verdict() []string {
	problems := cases.problems
	if cases.parents != 1 {
		problems = append(problems, fmt.Sprintf("%s passed %d times, want once", cbdRecoveryTest, cases.parents))
	}
	for _, name := range cbdRecoveryCases {
		switch n := cases.passed[name]; n {
		case 1:
			if cases.empty[name] != 1 {
				problems = append(problems, name+" needs exactly one empty final plan")
			}
		case 0:
			problems = append(problems, name+" didn't pass")
		default:
			problems = append(problems, fmt.Sprintf("%s passed %d times", name, n))
		}
	}
	return problems
}

type cbdCaseResults struct {
	passed, empty map[string]int
	parents       int
	problems      []string
}

func (cases *cbdCaseResults) addLine(line string) {
	if _, name, ok := strings.Cut(line, "CBD empty plan "); ok {
		cases.empty[strings.TrimSpace(name)]++
	}
	if m := failedOrSkipped.FindStringSubmatch(line); m != nil {
		cases.problems = append(cases.problems, fmt.Sprintf("a test reported %s: %s", m[1], strings.TrimSpace(line)))
		return
	}
	if m := renamed.FindString(line); m != "" {
		cases.problems = append(cases.problems, fmt.Sprintf("%s ran: Go renames a subtest whose name an earlier one took, so the case may not be the one that passed under its name", m))
		return
	}
	if parentPass.MatchString(line) {
		cases.parents++
		return
	}
	m := testResult.FindStringSubmatch(line)
	if m == nil {
		return
	}
	switch name := m[2]; {
	case slices.Contains(cbdRecoveryCases, name):
		cases.passed[name]++
	case strings.HasPrefix(name, cbdRecoveryTest+"/"):
	default:
		cases.problems = append(cases.problems, fmt.Sprintf("%s passed, and it isn't part of %s", name, cbdRecoveryTest))
	}
}
