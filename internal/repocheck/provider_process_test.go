package repocheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestShippedProviderStartsNoProcesses(t *testing.T) {
	root := repoRoot(t)
	moduleBytes, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	module := strings.Fields(string(moduleBytes))[1]
	seen := make(map[string]bool)
	var scanPackage func(string)
	scanPackage = func(pkg string) {
		if seen[pkg] {
			return
		}
		seen[pkg] = true
		checkProviderProcessStarts(t, filepath.Join(root, pkg), func(importPath string) {
			if subpkg, ok := strings.CutPrefix(importPath, module+"/"); ok {
				scanPackage(subpkg)
			}
		})
	}
	scanPackage(".")
}

// Scan all platform variants in each package reachable from main.
func checkProviderProcessStarts(t *testing.T, dir string, visitImport func(string)) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		imports := make(map[string]string)
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			visitImport(path)
			switch path {
			case "os/exec", "golang.org/x/sys/execabs":
				t.Errorf("%s: shipped provider code may not import %s", files.Position(spec.Pos()), path)
			case "os", "syscall", "golang.org/x/sys/unix", "golang.org/x/sys/windows":
				local := filepath.Base(path)
				if spec.Name != nil {
					local = spec.Name.Name
				}
				if local == "." {
					t.Errorf("%s: process APIs must use a qualified import", files.Position(spec.Pos()))
				}
				imports[local] = path
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			sel, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || imports[pkg.Name] == "" {
				return true
			}
			switch sel.Sel.Name {
			case "StartProcess", "ForkExec", "Exec", "PosixSpawn", "CreateProcess", "CreateProcessAsUser",
				"ShellExecute", "SYS_EXECVE", "SYS_EXECVEAT", "SYS_POSIX_SPAWN":
				t.Errorf("%s: shipped provider code may not start a process", files.Position(sel.Pos()))
			}
			return true
		})
	}
}
