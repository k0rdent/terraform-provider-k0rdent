package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

func (a auditSystem) osv(args []string) (int, error) {
	flags := []string{"scan", "source", "--recursive", "--x-plugins=github/actions"}
	if len(args) == 0 {
		return a.invokeAudit(osvAudit, append(flags, ".")...)
	}
	if len(args) != 1 || args[0] != "--test" {
		return 2, errors.New("use osv-scanner or osv-scanner --test")
	}
	binary, err := a.install(osvAudit)
	if err != nil {
		return 2, err
	}
	flags = append(flags, "--format=json", ".")
	if err := a.testOSV(binary, flags, "v0.3.6", 1); err != nil {
		return 1, err
	}
	if err := a.testOSV(binary, flags, "v0.43.0", 0); err != nil {
		return 1, err
	}
	fmt.Fprintln(a.stdout, "OSV-Scanner found GO-2021-0113 with the old module and passed with the fixed module")
	return 0, nil
}

func (a auditSystem) testOSV(binary string, args []string, version string, want int) error {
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
	code, err := a.runAudit(binary, args...)
	if code != want || err != nil || bytes.Contains(report.Bytes(), []byte(`"GO-2021-0113"`)) != (want == 1) {
		return fmt.Errorf("OSV fixture at %s wanted exit %d and matching advisory status, got exit %d: %v\n%s", version, want, code, err, report.String())
	}
	return nil
}
