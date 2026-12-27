package repocheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

const useVerifiedCLI = `export PATH := $(VERIFIED_CLI_DIR):$(PATH)`

var installCLIRecipe = regexp.MustCompile(`(?m)^install-cli:[^\n]*\n(?:\t[^\n]*\n)+`)

func workflowCLIPathProblems(w workflowFiles, report reportFunc) {
	makefile, err := os.ReadFile(filepath.Join(w.root, "Makefile"))
	if err != nil || !strings.Contains(string(makefile), "ifneq ($(VERIFIED_CLI_DIR),)\n"+useVerifiedCLI+"\nendif") {
		report("Makefile does not use the workflow's verified CLI directory")
	}
	if strings.Contains(installCLIRecipe.FindString(string(makefile)), "GITHUB_PATH") {
		report("Makefile's install-cli changes PATH for later steps")
	}
	for _, file := range w.files {
		if filepath.Dir(file) != filepath.Join(w.root, ".github", "workflows") {
			continue
		}
		name := filepath.Base(file)
		var doc struct{ Jobs map[string]releaseDispatchJob }
		if err := yaml.Unmarshal([]byte(w.text[file]), &doc); err != nil {
			report("%s: can't read CLI steps: %v", name, err)
			continue
		}
		for job, config := range doc.Jobs {
			checkCLIPath(name, job, config, report)
		}
	}
}

func checkCLIPath(file, job string, config releaseDispatchJob, report reportFunc) {
	dirs := map[string]string{}
	var terraformIf string
	for _, step := range config.Steps {
		run := strings.TrimSpace(step.Run)
		terraform, tf := step.Env["TERRAFORM_VERSION"]
		tofu, ot := step.Env["TOFU_VERSION"]
		if !tf && !ot && !strings.Contains(run, "install-cli") {
			continue
		}
		switch {
		case strings.Contains(run, "${{"):
			report("%s: %s must pass the CLI version through env", file, job)
		case run != installCLI:
			report("%s: %s must install the CLI with %s", file, job, installCLI)
		case tf == ot:
			report("%s: %s doesn't set exactly one of TERRAFORM_VERSION and TOFU_VERSION", file, job)
		case len(step.Env) != 1:
			report("%s: %s must give %s only the CLI version in env", file, job, installCLI)
		default:
			cli, key, version := "tofu", "TOFU_VERSION", tofu
			if tf {
				cli, key, version = "terraform", "TERRAFORM_VERSION", terraform
				terraformIf = step.If
			}
			if !exactVersion.MatchString(version) && version != "${{ matrix."+cli+" }}" {
				report("%s: %s doesn't pin %s to an exact version or its CLI matrix", file, job, key)
			}
			dirs[cli] = cli + "-" + version
		}
	}
	if file == "release-dispatch.yml" {
		// The CBD jobs run the binary by absolute path from the tag checkout.
		return
	}
	path := config.Env["VERIFIED_CLI_DIR"]
	if len(dirs) == 0 {
		if path != "" {
			report("%s: %s must install the CLI with %s before using VERIFIED_CLI_DIR", file, job, installCLI)
		}
		return
	}
	want := dirs["terraform"] + dirs["tofu"]
	if len(dirs) == 2 {
		want = "${{ " + terraformIf + " && '" + dirs["terraform"] + "' || '" + dirs["tofu"] + "' }}"
	}
	if path != "${{ github.workspace }}/.tools/cli/"+want {
		report("%s: %s does not select the directory of the CLI it installed", file, job)
	}
}
