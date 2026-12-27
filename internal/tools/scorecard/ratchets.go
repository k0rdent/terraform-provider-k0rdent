package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

const (
	notMeasured = "Not measured in this invocation"
	unavailable = "Unavailable"
)

type ratchetRow struct {
	measure  string
	current  string
	limit    string
	evidence string
}

type runChecker func(string, ...string) (string, error)

func executeChecker(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

func printRatchets(w io.Writer, rows []ratchetRow) {
	fmt.Fprintln(w, "\n## Repository ratchets")
	fmt.Fprintln(w, "\n| Measure | Current | Checked-in limit | Evidence |")
	fmt.Fprintln(w, "| --- | --- | --- | --- |")
	for _, row := range rows {
		fmt.Fprintf(w, "| %s | %s | %s | %s |\n", row.measure, row.current, row.limit, row.evidence)
	}
}

func collectRatchets(tree fs.FS, sonarPath string, run runChecker, tests repoTests) ([]ratchetRow, error) {
	rows, sonarErr := sonarRatchets(tree, sonarPath)
	local, localErr := localRatchets(tree, tests)
	comments := commentRatchets(run)
	weighted, weightedErr := weightedRatchets(tree, run)
	api, apiErr := realAPIRatchets(tree, run)
	ux, uxErr := userExperienceRatchets(tree)
	rows = append(rows, local...)
	rows = append(rows, comments...)
	rows = append(rows, weighted...)
	rows = append(rows, api...)
	rows = append(rows, ux...)
	return rows, errors.Join(sonarErr, localErr, weightedErr, apiErr, uxErr)
}

const (
	buildScriptTest = "TestBuildAndTestScriptsHaveNotGrown"
	fileCycleTest   = "TestProviderFileCycleHasNotGrown"
	cognitiveTest   = "TestCognitiveComplexityHasNotGrown"
)

var (
	shellFailure      = regexp.MustCompile(`build and test shell has ([0-9]+) nonblank`)
	fileCycleFailure  = regexp.MustCompile(`([0-9]+) files in internal/provider reach each other`)
	cognitiveCodeFail = regexp.MustCompile(`([0-9]+) functions in internal/provider and internal/k0rdent's code score over`)
	cognitiveTestFail = regexp.MustCompile(`([0-9]+) functions in internal/provider and internal/k0rdent's tests score over`)
)

func localRatchets(tree fs.FS, tests repoTests) ([]ratchetRow, error) {
	shellCap, shellErr := sourceLimit(tree, "internal/repocheck/script_lines_test.go", "maxBuildAndTestShellLines")
	cycleCap, cycleErr := sourceLimit(tree, "internal/repocheck/file_cycle_test.go", "maxProviderFileCycle")
	counts, countErr := fs.ReadFile(tree, "ci/cognitive-complexity.tsv")
	codeCap, testCap := namedLimit(counts, "code"), namedLimit(counts, "tests")
	if countErr == nil && (codeCap == "" || testCap == "") {
		countErr = errors.New("ci/cognitive-complexity.tsv is missing the code or test limit")
	}
	rows := []ratchetRow{
		exactTestRow("Build and test Python files outside examples", "0", buildScriptTest, tests, nil),
		exactTestRow("Build and test shell lines outside examples", shellCap, buildScriptTest, tests, shellFailure),
		exactTestRow("Files in largest provider dependency cycle", cycleCap, fileCycleTest, tests, fileCycleFailure),
		exactTestRow("Provider/API production functions over 15 gocognit points", codeCap, cognitiveTest, tests, cognitiveCodeFail),
		exactTestRow("Provider/API test functions over 15 gocognit points", testCap, cognitiveTest, tests, cognitiveTestFail),
	}
	if n := strings.Count(tests.output[buildScriptTest], "build and test tooling has a Python file:"); n != 0 {
		rows[0].current = strconv.Itoa(n)
	}
	return rows, errors.Join(shellErr, cycleErr, countErr, errorsFromTests(tests, buildScriptTest, fileCycleTest, cognitiveTest))
}

func sourceLimit(tree fs.FS, file, name string) (string, error) {
	raw, err := fs.ReadFile(tree, file)
	if err != nil {
		return "", err
	}
	pattern := regexp.MustCompile(`(?m)^const\s+` + regexp.QuoteMeta(name) + `\s*=\s*([0-9]+)\s*$`)
	match := pattern.FindSubmatch(raw)
	if match == nil {
		return "", fmt.Errorf("%s is missing the %s limit", file, name)
	}
	return string(match[1]), nil
}

func namedLimit(raw []byte, name string) string {
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == name {
			return fields[1]
		}
	}
	return ""
}

func exactTestRow(measure, limit, name string, tests repoTests, failure *regexp.Regexp) ratchetRow {
	evidence := "FAIL · `" + name + "`"
	current := unavailable
	if tests.passed[name] {
		evidence = "PASS · `" + name + "` checks equality"
		current = limit
	} else if failure != nil {
		if match := failure.FindStringSubmatch(tests.output[name]); match != nil {
			current = match[1]
		}
	}
	if limit == "" {
		limit = unavailable
		current = unavailable
	}
	return ratchetRow{measure, current, limit, evidence}
}

func errorsFromTests(tests repoTests, names ...string) error {
	failures := tests.failures(names...)
	if len(failures) == 0 {
		return nil
	}
	return errors.New(strings.Join(failures, "\n"))
}

const commentDensityCap = "ci/comment-density.tsv"
const commentFileCap = "ci/comment-lines.tsv"

var (
	densityOutput    = regexp.MustCompile(`(?m)^Go comments: ([0-9]+) over ([0-9]+) code lines, ([0-9.]+) per 100$`)
	densityReference = regexp.MustCompile(`(?m)^Provider comment reference: ([0-9]+) over ([0-9]+) code lines$`)
	perFileOutput    = regexp.MustCompile(`(?m)^Provider per-file comments: ([0-9]+) lines, recorded ([0-9]+) across ([0-9]+) files$`)
	sdkCommentOutput = regexp.MustCompile(`(?m)^SDK non-doc comments: ([0-9]+) lines, recorded ([0-9]+)$`)
)

func commentRatchets(run runChecker) []ratchetRow {
	density, output := reportComments(run, "Go comment density and total", "-density-baseline", commentDensityCap)
	if match := densityOutput.FindStringSubmatch(output); match != nil {
		density.current = fmt.Sprintf("%s per 100 (%s comments)", match[3], match[1])
	}
	if match := densityReference.FindStringSubmatch(output); match != nil {
		density.limit = fmt.Sprintf("%s comments over %s code lines", match[1], match[2])
	}
	perFile, output := reportComments(run, "Go per-file comments", "-baseline", commentFileCap)
	if match := perFileOutput.FindStringSubmatch(output); match != nil {
		perFile.current = fmt.Sprintf("%s lines across %s files", match[1], match[3])
		perFile.limit = match[2] + " recorded lines"
	}
	sdk, output := reportComments(run, "SDK non-doc comments", "-sdk-baseline", commentDensityCap)
	if match := sdkCommentOutput.FindStringSubmatch(output); match != nil {
		sdk.current = match[1] + " lines"
		sdk.limit = match[2] + " recorded lines"
	}
	return []ratchetRow{density, perFile, sdk}
}

func reportComments(run runChecker, measure, mode, baseline string) (ratchetRow, string) {
	output, err := run("go", "run", "./internal/tools/commentratchet", mode, baseline)
	evidence := "info only · `commentratchet " + mode + "`"
	switch {
	case err != nil:
		evidence += " · measurement unavailable"
	case strings.Contains(strings.ToLower(output), "warning:"):
		evidence += " · warning: over recorded reference"
	}
	return ratchetRow{measure, unavailable, unavailable, evidence}, output
}

func checkerStatus(err error, command string) string {
	status := "PASS"
	if err != nil {
		status = "FAIL"
	}
	return status + " · `" + command + "`"
}

func checkerError(err error, name string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s checker: %w", name, err)
}

func weightedRatchets(tree fs.FS, run runChecker) ([]ratchetRow, error) {
	rows := []ratchetRow{
		{"Weighted CRUD lines", notMeasured, unavailable, "Weighted CRUD gate unavailable on this checkout"},
		{"Weighted CRUD lines per managed resource", notMeasured, unavailable, "Weighted CRUD gate unavailable on this checkout"},
	}
	_, err := fs.Stat(tree, "internal/tools/providerlines/check.go")
	if errors.Is(err, fs.ErrNotExist) {
		return rows, nil
	}
	if err != nil {
		return rows, err
	}
	output, err := run("make", "--no-print-directory", "weighted-crud-check")
	for i, name := range []string{"Weighted CRUD lines", "Weighted CRUD lines per resource"} {
		rows[i].current, rows[i].limit = checkerTableValues(output, name)
		rows[i].evidence = checkerStatus(err, "make weighted-crud-check")
	}
	if err == nil && (rows[0].current == unavailable || rows[1].current == unavailable) {
		return rows, errors.New("weighted CRUD checker did not report both current values and limits")
	}
	return rows, checkerError(err, "weighted CRUD")
}

func checkerTableValues(output, name string) (string, string) {
	for line := range strings.SplitSeq(output, "\n") {
		cells := strings.Split(strings.Trim(line, " |"), "|")
		if len(cells) == 3 && strings.TrimSpace(cells[0]) == name {
			return strings.TrimSpace(cells[1]), strings.TrimSpace(cells[2])
		}
	}
	return unavailable, unavailable
}
