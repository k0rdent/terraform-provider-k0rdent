package main

import (
	"encoding/csv"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// sonarFile holds the per-file columns of the peer ranking's receipts.
type sonarFile struct{ total, named, nodes, over, pointSum int }

// sonarFunction is one N row of testdata/sonar/reference.tsv.
type sonarFunction struct {
	line    int
	name    string
	score   int
	hasBody bool
}

func sonarScores(t *testing.T, name string, body []byte) (sonarFile, []sonarFunction) {
	t.Helper()
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, name, body, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	stats := sonarFile{total: decisionPoints(file), over: complexCyclomaticFunctions(file)}
	var functions []sonarFunction
	ast.Inspect(file, func(n ast.Node) bool {
		var f sonarFunction
		switch n := n.(type) {
		case *ast.FuncDecl:
			f = sonarFunction{name: n.Name.Name, score: cyclomaticComplexity(n), hasBody: n.Body != nil}
			stats.named++
			if f.hasBody {
				stats.total++
			}
		case *ast.FuncLit:
			f = sonarFunction{name: "-", score: decisionPoints(n), hasBody: true}
		default:
			return true
		}
		f.line = positions.Position(n.Pos()).Line
		stats.nodes++
		stats.pointSum += f.score
		functions = append(functions, f)
		return true
	})
	return stats, functions
}

func TestSonarCyclomaticReference(t *testing.T) {
	const dir = "testdata/sonar"
	files := make(map[string]sonarFile)
	functions := make(map[string][]sonarFunction)
	for _, fields := range readTSV(t, dir+"/reference.tsv") {
		switch {
		case fields[0] == "F" && fields[1] != "file":
			files[fields[1]] = sonarFileRow(t, fields[2:])
		case fields[0] == "N":
			functions[fields[1]] = append(functions[fields[1]], sonarFunction{
				line: atoi(t, fields[2]), name: fields[3], score: atoi(t, fields[4]), hasBody: fields[5] == "body",
			})
		}
	}
	names, err := fs.Glob(os.DirFS(dir), "*.go.txt")
	for i, name := range names {
		names[i] = strings.TrimSuffix(name, ".txt")
	}
	if err != nil || len(names) == 0 || !slices.Equal(names, slices.Sorted(maps.Keys(files))) {
		t.Fatalf("fixtures %v, reference files %v: %v", names, slices.Sorted(maps.Keys(files)), err)
	}
	for _, name := range names {
		gotFile, gotFunctions := sonarScores(t, name, readQltyReference(t, dir+"/"+name+".txt"))
		if gotFile != files[name] {
			t.Errorf("%s: got %+v, Sonar reports %+v", name, gotFile, files[name])
		}
		if !slices.Equal(gotFunctions, functions[name]) {
			t.Errorf("%s functions:\ngot   %+v\nSonar %+v", name, gotFunctions, functions[name])
		}
	}
}

// TestSonarCyclomaticReceipt compares every file of a peer ranking receipt,
// made by SonarCyclomaticFiles.java on the same plugin, with the Go rule. It
// also checks that each Go file the measure counts in that checkout is in the
// receipt, and logs the named functions over 15 by product.
func TestSonarCyclomaticReceipt(t *testing.T) {
	dir, receipt := os.Getenv("MEASURE_SONAR_TREE"), os.Getenv("MEASURE_SONAR_RECEIPT")
	if dir == "" || receipt == "" {
		t.Skip("set MEASURE_SONAR_TREE to a Git checkout and MEASURE_SONAR_RECEIPT to its Sonar cyclomatic receipt")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	owners, err := ownership(dir, readQltyReference(t, "../../../"+productsPath))
	if err != nil {
		t.Fatal(err)
	}
	rows := readTSV(t, receipt)
	if want := []string{"file", "cyclomatic_total", "named_functions", "function_nodes", "named_over_15", "function_point_sum"}; !slices.Equal(rows[0], want) {
		t.Fatalf("receipt header %v, want %v", rows[0], want)
	}
	inReceipt := make(map[string]bool)
	over, receiptOver, files := make(map[string]int), make(map[string]int), make(map[string]int)
	for _, fields := range rows[1:] {
		name, want := fields[0], sonarFileRow(t, fields[1:])
		body, err := root.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := sonarScores(t, name, body)
		if got != want {
			t.Errorf("%s: got %+v, Sonar reports %+v", name, got, want)
		}
		inReceipt[name] = true
		bucket := owners[name]
		files[bucket]++
		over[bucket] += got.over
		receiptOver[bucket] += want.over
		if got.over > 0 {
			t.Logf("%s %s: %d over 15 (Sonar %d)", bucket, name, got.over, want.over)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(owners)) {
		body, err := root.ReadFile(name)
		if err != nil || !strings.HasSuffix(name, ".go") {
			continue
		}
		if counted := cyclomaticSource(name, body); counted != inReceipt[name] {
			t.Logf("%s: in the measure's scope %v, in the receipt %v", name, counted, inReceipt[name])
			if counted {
				t.Errorf("%s is counted by the measure but missing from the receipt", name)
			}
		}
	}
	for _, bucket := range slices.Sorted(maps.Keys(files)) {
		t.Logf("%s: %d files, %d named functions over 15 (Sonar %d)", bucket, files[bucket], over[bucket], receiptOver[bucket])
	}
}

func TestCyclomaticCountsSonarMainSources(t *testing.T) {
	planted := switchFunction("planted", cyclomaticLimit)
	tree, owners := fstest.MapFS{}, make(map[string]string)
	for name, body := range map[string]string{
		"internal/provider/planted.go":          "package provider\n" + planted,
		"internal/provider/planted_test.go":     "package provider\n" + planted,
		"internal/provider/testdata/planted.go": "package fixture\n" + planted,
		"internal/provider/vendor/x/planted.go": "package x\n" + planted,
		"internal/provider/planted.gen.go":      "// Code generated by fixture. DO NOT EDIT.\n\npackage provider\n" + planted,
		"internal/provider/marked.go":           "package provider\n\n// Code generated by fixture. DO NOT EDIT.\n" + planted,
	} {
		tree[name] = &fstest.MapFile{Data: []byte(body)}
		owners[name] = provider
	}
	result := parseSources(tree, owners, defaultQltyThresholds())
	if result.readErr != nil || result.parseErr != nil {
		t.Fatalf("parse sources: read %v, parse %v", result.readErr, result.parseErr)
	}
	if want := []string{"internal/provider/planted.go"}; !slices.Equal(result.cyclomatic, want) {
		t.Fatalf("cyclomatic findings in %v, want only %v", result.cyclomatic, want)
	}
}

func TestComplexityComparesFunctionIdentities(t *testing.T) {
	const name = "internal/provider/planted.go"
	base := fstest.MapFS{name: {Data: []byte("package provider\n" +
		switchFunction("(*Widget[T]) existing", cyclomaticLimit) +
		switchFunction("atLimit", cyclomaticLimit-1))}}
	for _, tc := range []struct {
		name, code, want string
	}{
		{"existing shifted", switchFunction("(*Widget[T]) existing", cyclomaticLimit+1), ""},
		{"different receiver", switchFunction("(Other) existing", cyclomaticLimit), ""},
		{"new function", switchFunction("(*Widget[T]) existing", cyclomaticLimit) + switchFunction("planted", cyclomaticLimit), "planted"},
		{"crosses limit", switchFunction("(*Widget[T]) existing", cyclomaticLimit) + switchFunction("atLimit", cyclomaticLimit), "atLimit"},
		{"at limit", switchFunction("atLimit", cyclomaticLimit-1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := fstest.MapFS{name: {Data: []byte("package provider\n\n\n" + tc.code)}}
			previous, err := overLimitFunctions(base, name)
			if err != nil {
				t.Fatal(err)
			}
			functions, err := overLimitFunctions(current, name)
			if err != nil {
				t.Fatal(err)
			}
			findings := comparePackageComplexity(functions, previous)
			if tc.want == "" && len(findings) != 0 || tc.want != "" &&
				(len(findings) != 1 || !strings.Contains(findings[0].Error(), tc.want)) {
				t.Fatalf("findings = %v, want %q", findings, tc.want)
			}
		})
	}
}

// switchFunction returns a function that scores 1 plus cases.
func switchFunction(name string, cases int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "func %s(x int) int {\n\tswitch x {\n", name)
	for i := 1; i <= cases; i++ {
		fmt.Fprintf(&b, "\tcase %d:\n\t\treturn %d\n", i, i)
	}
	b.WriteString("\t}\n\treturn 0\n}\n")
	return b.String()
}

func readTSV(t *testing.T, name string) [][]string {
	t.Helper()
	in := csv.NewReader(strings.NewReader(string(readQltyReference(t, name))))
	in.Comma = '\t'
	in.FieldsPerRecord = -1
	records, err := in.ReadAll()
	if err != nil || len(records) == 0 {
		t.Fatalf("read %s: %v", name, err)
	}
	return records
}

func sonarFileRow(t *testing.T, fields []string) sonarFile {
	t.Helper()
	if len(fields) != 5 {
		t.Fatalf("want 5 per-file columns, got %v", fields)
	}
	return sonarFile{atoi(t, fields[0]), atoi(t, fields[1]), atoi(t, fields[2]), atoi(t, fields[3]), atoi(t, fields[4])}
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
