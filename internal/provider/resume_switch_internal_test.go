package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// resumedStopSwitch is the function that chooses how an Update that resumes a
// create reports a wait that stopped again.
const resumedStopSwitch = "reportStopped"

// stillRunningOutputs is where TestStillRunningCreateOutputs writes, when set.
const stillRunningOutputs = "K0RDENT_STILL_RUNNING_OUTPUTS"

// TestTheResumedSwitchIsNotTheInitialOne misclassifies a still-running timeout
// in the resumed switch, by building this package again with every
// `stillRunning(err)` in it read as false, and compares what a create's first
// wait and the Update that resumes it say when the wait stops while the
// platform is still building, for a cluster and an instance group. The resumed
// output must change, and the first wait's must stay byte for byte the same,
// so the two can't share the selector.
func TestTheResumedSwitchIsNotTheInitialOne(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the package twice")
	}
	overlay := misclassifyStillRunning(t, resumedStopSwitch)
	plain, mutated := runStillRunningOutputs(t, ""), runStillRunningOutputs(t, overlay)
	if len(plain) == 0 {
		t.Fatal("TestStillRunningCreateOutputs wrote nothing")
	}
	for _, key := range slices.Sorted(maps.Keys(plain)) {
		switch {
		case strings.HasSuffix(key, "/first wait") && mutated[key] != plain[key]:
			t.Errorf("misclassifying the resumed switch changed %s, so a Create shares the resume's selector:\nbefore:\n%s\nafter:\n%s",
				key, plain[key], mutated[key])
		case strings.HasSuffix(key, "/resume") && mutated[key] == plain[key]:
			t.Errorf("misclassifying the resumed switch left %s unchanged, so %s isn't the resume's switch:\n%s",
				key, resumedStopSwitch, plain[key])
		}
	}
}

// misclassifyStillRunning writes a copy of the file declaring fn with every
// `stillRunning(err)` in fn's body read as false, and answers a build overlay
// that swaps it in.
func misclassifyStillRunning(t *testing.T, fn string) string {
	t.Helper()
	fset := token.NewFileSet()
	file, body := funcBodyFile(t, fset, fn)
	src, err := os.ReadFile(file) //nolint:gosec // a file of this package
	if err != nil {
		t.Fatal(err)
	}
	start, end := fset.Position(body.Pos()).Offset, fset.Position(body.End()).Offset
	inner := string(src[start:end])
	if !strings.Contains(inner, "stillRunning(err)") {
		t.Fatalf("%s doesn't ask stillRunning(err), so there's nothing to misclassify", fn)
	}
	mutated := string(src[:start]) + strings.ReplaceAll(inner, "stillRunning(err)", "false") + string(src[end:])
	return overlayFile(t, file, mutated)
}

// funcBodyFile answers the one file of this package, tests left out, that
// declares the function fn, and fn's body.
func funcBodyFile(t *testing.T, fset *token.FileSet, fn string) (string, *ast.BlockStmt) {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var file string
	var body *ast.BlockStmt
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, parseErr := parser.ParseFile(fset, p, nil, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		for _, b := range funcBodies(f, fn) {
			if body != nil {
				t.Fatalf("found %s twice, so this test can't tell which to change", fn)
			}
			file, body = p, b
		}
	}
	if body == nil {
		t.Fatalf("found no %s, so this test is reading the wrong source", fn)
	}
	return file, body
}

// funcBodies answers the body of each function f declares named fn.
func funcBodies(f *ast.File, fn string) []*ast.BlockStmt {
	var out []*ast.BlockStmt
	for _, decl := range f.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == fn && fd.Body != nil {
			out = append(out, fd.Body)
		}
	}
	return out
}

// overlayFile writes mutated to a temporary copy of file, and answers a build
// overlay that swaps the copy in.
func overlayFile(t *testing.T, file, mutated string) string {
	t.Helper()
	dir := t.TempDir()
	copyPath := filepath.Join(dir, file)
	if writeErr := os.WriteFile(copyPath, []byte(mutated), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {abs: copyPath}})
	if err != nil {
		t.Fatal(err)
	}
	overlayPath := filepath.Join(dir, "overlay.json")
	if writeErr := os.WriteFile(overlayPath, overlay, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	return overlayPath
}

// runStillRunningOutputs runs TestStillRunningCreateOutputs in a new build, with
// overlay when it's set, and answers what it wrote.
func runStillRunningOutputs(t *testing.T, overlay string) map[string]string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "outputs.json")
	args := []string{"test", "-count=1", "-run", "^TestStillRunningCreateOutputs$"}
	if overlay != "" {
		args = append(args, "-overlay", overlay)
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Env = append(os.Environ(), stillRunningOutputs+"="+out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, b)
	}
	b, err := os.ReadFile(out) //nolint:gosec // our own temp file
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// TestStillRunningCreateOutputs records, for TestTheResumedSwitchIsNotTheInitialOne,
// every diagnostic a create's first wait and the Update resuming it say when
// the platform is still building. It runs only when that test asks.
func TestStillRunningCreateOutputs(t *testing.T) {
	out := os.Getenv(stillRunningOutputs)
	if out == "" {
		t.Skip("run by TestTheResumedSwitchIsNotTheInitialOne")
	}
	got := map[string]string{}
	for _, kind := range slices.Sorted(maps.Keys(hardwareKinds)) {
		platform := hardwarePlatform(t, kind)
		run := hardwareRun(t, kind, platform, nil, map[string]string{"create": "100ms", "update": "100ms"})
		null := tftypes.NewValue(run.obj, nil)
		first := run.apply(context.Background(), null, run.plan(null, nil))
		refreshed, private := run.read(first.state, first.private)
		second := run.apply(context.Background(), refreshed, run.plan(refreshed, private))
		if n := platform.sent(http.MethodPost, ""); n != 1 {
			t.Fatalf("%s: %d creates sent, want one", kind, n)
		}
		got[kind+"/first wait"] = diagnosticText(first.diags)
		got[kind+"/resume"] = diagnosticText(second.diags)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// diagnosticText is every diagnostic in order, with its severity, summary,
// detail and attribute path.
func diagnosticText(diags []*tfprotov6.Diagnostic) string {
	var b strings.Builder
	for _, d := range diags {
		fmt.Fprintf(&b, "%s | %s | %s | %v\n", d.Severity, d.Summary, d.Detail, d.Attribute)
	}
	return b.String()
}
