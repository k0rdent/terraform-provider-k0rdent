package main

import (
	_ "embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/internal/gosecbuild"
)

// Embed the scanner and rule sources used by the running tool, including
// when -tree points at an older checkout.
//
//go:embed scanners.go
var scannersSource []byte

//go:embed qlty.go
var qltyExpressionsSource []byte

//go:embed qlty_complexity.go
var qltyComplexitySource []byte

//go:embed cyclomatic.go
var cyclomaticRuleSource []byte

type method struct {
	inputs                        map[string][]byte
	goVersion, lint, vuln, vulnDB string
	qlty                          qltyThresholds
}

func readMethod(tree fs.FS, products []byte) (method, error) {
	m := method{inputs: map[string][]byte{"ci/measure/products": products}, qlty: defaultQltyThresholds()}
	for _, name := range []string{
		"ci/measure/README.md", ".golangci.yml", "ci/gosec/go.mod", "ci/gosec/go.sum",
		"ci/staticcheck/go.mod", "ci/staticcheck/go.sum",
	} {
		raw, err := fs.ReadFile(tree, name)
		if err != nil {
			if name == "ci/measure/README.md" {
				return m, err
			}
			m.inputs[name] = []byte("unavailable")
			continue
		}
		m.inputs[name] = raw
	}
	mod, err := fs.ReadFile(tree, "go.mod")
	if err != nil {
		return m, err
	}
	parsed, err := modfile.ParseLax("go.mod", mod, nil)
	if err != nil {
		return m, err
	}
	if parsed.Go == nil {
		return m, fmt.Errorf("go.mod has no Go version")
	}
	m.goVersion = "go" + parsed.Go.Version
	m.inputs["go.mod:go"] = []byte(parsed.Go.Version)
	m.inputs["measurement:go"] = []byte(runtime.Version())

	makefile, err := fs.ReadFile(tree, "Makefile")
	if err != nil {
		return m, err
	}
	m.inputs["Makefile"] = makefile
	m.lint = makePin(makefile, "GOLANGCI_LINT_VERSION")
	m.vuln = makePin(makefile, "GOVULNCHECK_VERSION")
	m.vulnDB = makePin(makefile, "GOVULNCHECK_DB")
	m.inputs["gocognit:version"] = []byte(dependencyVersion("github.com/uudashr/gocognit"))
	return m, nil
}

func (m method) digest() string {
	m.inputs["scanners.go"] = scannersSource
	m.inputs["gosecbuild.go"] = []byte(gosecbuild.Source)
	m.inputs["qlty:version"] = []byte(qltyVersion)
	m.inputs["qlty.go"] = qltyExpressionsSource
	m.inputs["qlty_complexity.go"] = qltyComplexitySource
	for i, name := range qltyMeasures {
		m.inputs["qlty:"+name] = []byte(strconv.Itoa(m.qlty[i]))
	}
	m.inputs["sonar-go:version"] = []byte(sonarGoVersion)
	m.inputs["cyclomatic.go"] = cyclomaticRuleSource
	m.inputs["cyclomatic:"+cyclomaticMeasure] = []byte(strconv.Itoa(cyclomaticLimit))
	return methodDigest(m.inputs)
}

func makePin(makefile []byte, key string) string {
	for line := range strings.SplitSeq(string(makefile), "\n") {
		name, value, ok := strings.Cut(line, "?=")
		if ok && strings.TrimSpace(name) == key {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func dependencyVersion(module string) string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, dep := range info.Deps {
		if dep.Path == module {
			if dep.Replace != nil {
				return dep.Replace.Path + " " + dep.Replace.Version
			}
			return dep.Version
		}
	}
	return "unknown"
}

func readFile(name string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(name))
}
