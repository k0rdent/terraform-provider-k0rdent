package repocheck

import (
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

type ghWorkflow struct {
	Env  map[string]yaml.Node
	Jobs map[string]struct {
		Env   map[string]yaml.Node
		Steps []struct {
			Name, Run string
			Env       map[string]yaml.Node
		}
	}
}

// ghCall is a gh command in a run block: its first word and its arguments up
// to the end of the command.
var (
	ghCall       = regexp.MustCompile("(?m)(?:^|[\\s;&|(`!])gh\\s+([a-z][a-z-]*)((?:\\\\\\n|[^\\n;&|])*)")
	ghRepoFlag   = regexp.MustCompile(`(?:^|\s)(?:-R|--repo)[ =]`)
	ghRepoValue  = "${{ github.repository }}"
	shellComment = regexp.MustCompile(`(?m)^\s*#.*$`)
)

// needsRepository reports whether gh works out the repository on its own for
// this call. It reads the checkout in the working directory and ignores
// GITHUB_REPOSITORY, so it fails outside one. gh api needs it only to fill
// {owner} and {repo}.
func needsRepository(command, args string) bool {
	switch command {
	case "auth", "version", "help", "config", "extension":
		return false
	case "api":
		return strings.Contains(args, "{owner}") || strings.Contains(args, "{repo}")
	}
	return !ghRepoFlag.MatchString(args)
}

// workflowGHProblems refuses a gh call that depends on where it runs. It holds
// for steps inside the checkout too, since a cd in the script moves them out.
func workflowGHProblems(w workflowFiles, report reportFunc) {
	for _, file := range w.files {
		name := filepath.Base(file)
		var doc ghWorkflow
		if err := yaml.Unmarshal([]byte(w.text[file]), &doc); err != nil {
			report("%s: can't read gh calls: %v", name, err)
			continue
		}
		for _, job := range sortedNames(doc.Jobs) {
			config := doc.Jobs[job]
			for _, step := range config.Steps {
				repository := ""
				for _, env := range []map[string]yaml.Node{doc.Env, config.Env, step.Env} {
					if value, ok := env["GH_REPO"]; ok {
						repository = value.Value
					}
				}
				for _, call := range ghCall.FindAllStringSubmatch(shellComment.ReplaceAllString(step.Run, ""), -1) {
					if needsRepository(call[1], call[2]) && repository != ghRepoValue {
						report("%s: %s step %q runs gh %s without GH_REPO: %s", name, job, step.Name, call[1], ghRepoValue)
					}
				}
			}
		}
	}
}
