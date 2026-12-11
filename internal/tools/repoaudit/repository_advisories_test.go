package main

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
)

func TestRepositoryAdvisoriesRejectVulnerableGeneratorPin(t *testing.T) {
	t.Parallel()
	const generator = "github.com/oapi-codegen/oapi-codegen/v2"
	const advisoryID = "GHSA-test-fixture"
	const payload = `[{"ghsa_id":"GHSA-test-fixture","state":"published","vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/oapi-codegen/oapi-codegen/v2"},"vulnerable_version_range":">= 2.8.0, <= v2.8.1"}]}]`
	for _, tc := range []struct {
		name, pin string
		want      bool
	}{
		{name: "vulnerable", pin: "v2.8.0", want: true},
		{name: "patched", pin: "v2.8.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page, err := decodeAdvisoryPage(strings.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			got, err := matchRepositoryAdvisories([][]repositoryAdvisory{page}, []goDependency{{Path: generator, Version: tc.pin}})
			if err != nil {
				t.Fatal(err)
			}
			if hasFinding := strings.Contains(strings.Join(got, "\n"), advisoryID); hasFinding != tc.want {
				t.Fatalf("pin %s: findings %v, want %s present: %t", tc.pin, got, advisoryID, tc.want)
			}
		})
	}
}

func TestRepositoryAdvisoriesCheckSelectedDirectAndToolModules(t *testing.T) {
	t.Parallel()
	const manifest = `module example.org/provider

go 1.26.11

require (
    github.com/example/runtime v1.0.0
    github.com/example/tool v1.0.0 // indirect
    github.com/example/tool/v2 v2.0.0 // indirect
)
tool github.com/example/tool/v2/cmd/runner
`
	file, err := modfile.Parse("go.mod", []byte(manifest), nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime := goDependency{Path: "github.com/example/runtime", Version: "v1.1.0"}
	tool := goDependency{Path: "github.com/example/tool/v2", Version: "v2.2.0"}
	got, err := pickAdvisoryModules(file, map[string]selectedGoModule{
		runtime.Path:              {goDependency: runtime},
		tool.Path:                 {goDependency: tool},
		"github.com/example/tool": {goDependency: goDependency{Path: "github.com/example/tool", Version: "v1.0.0"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []goDependency{runtime, tool}; !slices.Equal(got, want) {
		t.Fatalf("selected modules %v, want %v", got, want)
	}
}

func TestRepositoryAdvisoriesRejectIncompleteCollection(t *testing.T) {
	t.Parallel()
	for _, response := range []string{"", "{}", "null"} {
		if _, err := decodeAdvisoryPage(strings.NewReader(response)); err == nil {
			t.Errorf("incomplete advisory response %q was accepted", response)
		}
	}
	if _, err := matchRepositoryAdvisories([][]repositoryAdvisory{{{}}}, nil); err == nil {
		t.Error("advisory missing its identifier and state was accepted")
	}
}

func TestRepositoryAdvisoriesFollowOnlyGitHubAdvisoryPages(t *testing.T) {
	t.Parallel()
	const next = "https://api.github.com/repositories/123/security-advisories?after=cursor"
	page, err := nextAdvisoryPage(`<` + next + `>; rel="next", <https://api.github.com/repositories/123/security-advisories?before=cursor>; rel="prev"`)
	if err != nil || page == nil || page.String() != next {
		t.Fatalf("next page = %v, %v", page, err)
	}
	if _, err := nextAdvisoryPage(`<https://example.org/security-advisories>; rel="next"`); err == nil {
		t.Fatal("pagination accepted a different host")
	}
}
