package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

const qltyReference = "05db9f389"

func TestQltyReferenceLocations(t *testing.T) {
	const dir = "testdata/qlty"
	tree := os.DirFS(dir)
	names, err := fs.Glob(tree, "*.go")
	if err != nil || len(names) == 0 {
		t.Fatalf("list Go fixtures in %s: %v (found %d)", dir, err, len(names))
	}
	checkQltyLocations(t, tree, names, readQltyReference(t, dir+"/reference.sarif"))
}

func TestStructureMeasuresSkipTestdata(t *testing.T) {
	tree := fstest.MapFS{}
	owners := map[string]string{}
	fixtures := map[string]int{"parameters.go": functionParameters, "boolean.go": booleanLogic, "control.go": fileComplexity}
	for name := range fixtures {
		body := readQltyReference(t, "testdata/qlty/"+name)
		for _, dir := range []string{"testdata/", "internal/testdata/", "internal/testdata_tools/"} {
			file := dir + name
			tree[file] = &fstest.MapFile{Data: body}
			owners[file] = "dev-tools"
		}
	}
	result := parseSources(tree, owners, defaultQltyThresholds())
	if result.readErr != nil || result.parseErr != nil {
		t.Fatalf("parse sources: read %v, parse %v", result.readErr, result.parseErr)
	}
	for name, measure := range fixtures {
		paths := result.qlty[measure]
		if len(paths) == 0 {
			t.Errorf("%s: missing findings outside testdata", qltyMeasures[measure])
		}
		for _, path := range paths {
			if path != "internal/testdata_tools/"+name {
				t.Errorf("%s: unexpected finding in %s", qltyMeasures[measure], path)
			}
		}
	}
}

func TestQltyFullTreeReferenceLocations(t *testing.T) {
	archive := os.Getenv("MEASURE_QLTY_REFERENCE_TREE")
	if archive == "" {
		t.Skip("set MEASURE_QLTY_REFERENCE_TREE to the archived " + qltyReference + " provider files")
	}
	root, err := os.OpenRoot(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const ref = "../../../.ref/"
	names := strings.Fields(string(readQltyReference(t, ref+"provider-files-"+qltyReference+".txt")))
	checkQltyLocations(t, root.FS(), names, readQltyReference(t, ref+"qlty-"+qltyReference+"-smells.sarif"))
}

func checkQltyLocations(t *testing.T, tree fs.FS, names []string, sarif []byte) {
	t.Helper()
	want := loadQltyLocations(t, sarif)
	got := make(map[string]int)
	var totals [len(qltyMeasures)]int
	for _, name := range names {
		body, err := fs.ReadFile(tree, name)
		if err != nil {
			t.Fatal(err)
		}
		for i, findings := range scanQltyFixture(t, name, body) {
			totals[i] += len(findings)
			for _, f := range findings {
				count := ""
				if i != booleanLogic {
					count = fmt.Sprint(f.count)
				}
				got[qltyLocation(qltyMeasures[i], name, count, f.start.Line, f.start.Column, f.end.Line, f.end.Column)]++
			}
		}
	}
	for i, name := range qltyMeasures {
		t.Logf("%s: %d findings", name, totals[i])
	}
	for location, n := range want {
		if got[location] < n {
			t.Errorf("missing %d × %s", n-got[location], location)
		}
	}
	for location, n := range got {
		if want[location] < n {
			t.Errorf("extra %d × %s", n-want[location], location)
		}
	}
}

func readQltyReference(t *testing.T, path string) []byte {
	t.Helper()
	body, err := readFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

type qltySARIFLocation struct {
	PhysicalLocation struct {
		ArtifactLocation struct{ URI string }
		Region           struct{ StartLine, StartColumn, EndLine, EndColumn int }
	}
}

func loadQltyLocations(t *testing.T, body []byte) map[string]int {
	t.Helper()
	var receipt struct {
		Runs []struct {
			Results []struct {
				RuleID    string
				Message   struct{ Text string }
				Locations []qltySARIFLocation
			}
		}
	}
	if err := json.Unmarshal(body, &receipt); err != nil {
		t.Fatal(err)
	}
	counts := regexp.MustCompile(`\(count = ([0-9]+)\)`)
	locations := make(map[string]int)
	for _, run := range receipt.Runs {
		for _, result := range run.Results {
			rule := strings.TrimPrefix(result.RuleID, "qlty:")
			switch rule {
			case qltyMeasures[functionParameters], qltyMeasures[booleanLogic], qltyMeasures[fileComplexity]:
				count := counts.ReplaceAllString(counts.FindString(result.Message.Text), "$1")
				for _, location := range result.Locations {
					p := location.PhysicalLocation
					r := p.Region
					locations[qltyLocation(rule, p.ArtifactLocation.URI, count, r.StartLine, r.StartColumn, r.EndLine, r.EndColumn)]++
				}
			}
		}
	}
	return locations
}

func qltyLocation(rule, path, count string, startLine, startCol, endLine, endCol int) string {
	return fmt.Sprintf("%s %s:%d:%d-%d:%d %s", rule, path, startLine, startCol, endLine, endCol, count)
}
