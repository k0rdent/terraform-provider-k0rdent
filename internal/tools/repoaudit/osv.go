package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func (a auditSystem) osv(args []string) (int, error) {
	if len(args) != 0 && (len(args) != 1 || args[0] != "--test") {
		return 2, errors.New("use osv-scanner or osv-scanner --test")
	}
	binary, err := a.install(osvAudit)
	if err != nil {
		return 2, err
	}
	if len(args) == 0 {
		return a.runAudit(osvCommand(binary, false))
	}
	if err := a.testOSV(binary, "v0.3.6", 1); err != nil {
		return 1, err
	}
	if err := a.testOSV(binary, "v0.43.0", 0); err != nil {
		return 1, err
	}
	fmt.Fprintln(a.stdout, "OSV-Scanner found GO-2021-0113 with the old module and passed with the fixed module")
	return 0, nil
}

func osvCommand(binary installedAudit, test bool) *exec.Cmd {
	if test {
		// #nosec G204 -- install provides the pinned OSV scanner. The source scan flags and input directory are fixed.
		return exec.Command(binary.path, "scan", "source", "--recursive", "--x-plugins=github/actions", "--all-packages", "--format=json", ".")
	}
	// #nosec G204 -- install provides the pinned OSV scanner. The source scan flags and input directory are fixed.
	return exec.Command(binary.path, "scan", "source", "--recursive", "--x-plugins=github/actions", ".")
}

func (a auditSystem) testOSV(binary installedAudit, version string, want int) error {
	fixture, err := os.MkdirTemp(a.temp, "osv-fixture.")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(fixture)
	if err != nil {
		return err
	}
	defer root.Close()
	module := "module example.com/osv-fixture\n\ngo 1.26.11\n\nrequire golang.org/x/text " + version + "\n"
	if err = root.WriteFile("go.mod", []byte(module), 0o600); err != nil {
		return err
	}
	const source = `package main

import "golang.org/x/text/language"

func main() {
	language.ParseAcceptLanguage("en-US")
}
`
	if err = root.WriteFile("main.go", []byte(source), 0o600); err != nil {
		return err
	}
	a.root = fixture
	if code, modErr := a.command(exec.Command("go", "mod", "tidy")); code != 0 || modErr != nil {
		return fmt.Errorf("couldn't prepare the OSV fixture at %s: exit %d: %v", version, code, modErr)
	}
	var report bytes.Buffer
	a.stdout = &report
	code, err := a.runAudit(osvCommand(binary, true))
	if code != want || err != nil {
		return fmt.Errorf("OSV fixture at %s wanted exit %d, got exit %d: %v\n%s", version, want, code, err, report.String())
	}
	if err := validateOSVReport(report.Bytes(), version, want == 1); err != nil {
		return fmt.Errorf("OSV fixture at %s: %w\n%s", version, err, report.String())
	}
	return nil
}

func validateOSVReport(raw []byte, version string, wantFinding bool) error {
	var report struct {
		Results []struct {
			Packages []struct {
				Package struct {
					Name      string
					Version   string
					Ecosystem string
				}
				Vulnerabilities []struct{ ID string }
			}
		}
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return fmt.Errorf("decode the JSON scan report: %w", err)
	}
	matchedPackage := false
	found := false
	for _, result := range report.Results {
		for _, pkg := range result.Packages {
			if pkg.Package.Name != "golang.org/x/text" || pkg.Package.Ecosystem != "Go" ||
				strings.TrimPrefix(pkg.Package.Version, "v") != strings.TrimPrefix(version, "v") {
				continue
			}
			matchedPackage = true
			for _, vulnerability := range pkg.Vulnerabilities {
				found = found || vulnerability.ID == "GO-2021-0113"
			}
		}
	}
	if !matchedPackage {
		return errors.New("the report has no golang.org/x/text package at the fixture version")
	}
	if found != wantFinding {
		return fmt.Errorf("GO-2021-0113 presence is %t, want %t", found, wantFinding)
	}
	return nil
}
