package main

import (
	"context"
	"errors"
	"io"
	"net/http"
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
			got, err := matchRepositoryAdvisories([][]repositoryAdvisory{page}, []goDependency{{Path: generator, Version: tc.pin}}, noReviewedAdvisory)
			if err != nil {
				t.Fatal(err)
			}
			if hasFinding := strings.Contains(strings.Join(got, "\n"), advisoryID); hasFinding != tc.want {
				t.Fatalf("pin %s: findings %v, want %s present: %t", tc.pin, got, advisoryID, tc.want)
			}
		})
	}
}

func TestRepositoryAdvisoriesReadInclusiveThroughRanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		version, sequence string
		want              bool
	}{
		{version: "v0.135.9", sequence: " >= 0.136.0 through v0.144.0"},
		{version: "v0.136.0", sequence: " >= 0.136.0 through v0.144.0", want: true},
		{version: "v0.144.0", sequence: " >= 0.136.0 through v0.144.0", want: true},
		{version: "v0.152.0", sequence: " >= 0.136.0 through v0.144.0"},
		{version: "v1.2.0", sequence: "1.0.0 through 1.2.0", want: true},
		{version: "v1.2.1", sequence: "1.0.0 through 1.2.0"},
	} {
		got, err := inAdvisoryRange(tc.version, tc.sequence)
		if err != nil {
			t.Fatalf("%s in %q: %v", tc.version, tc.sequence, err)
		}
		if got != tc.want {
			t.Errorf("%s in %q = %t, want %t", tc.version, tc.sequence, got, tc.want)
		}
	}
	for _, sequence := range []string{"0.1.0 to 0.2.0", "through 0.2.0", "0.1.0 through"} {
		if _, err := inAdvisoryRange("v0.1.5", sequence); err == nil {
			t.Errorf("unknown range form %q was accepted", sequence)
		}
	}
}

func noReviewedAdvisory(string, string) (string, error) { return "", nil }

func TestRepositoryAdvisoriesClearOnlyWhenTheReviewedAdvisoryAgrees(t *testing.T) {
	t.Parallel()
	const module = "github.com/getkin/kin-openapi"
	for _, tc := range []struct {
		name, patched, reviewed, pin string
		reviewErr                    error
		want                         bool
	}{
		{name: "before the patch", patched: "v0.141.0", reviewed: "0.141.0", pin: "v0.140.0", want: true},
		{name: "both agree at the patch", patched: "v0.141.0", reviewed: "0.141.0", pin: "v0.141.0"},
		{name: "both agree after the patch", patched: "0.141.0", reviewed: "0.141.0", pin: "v0.152.0"},
		{name: "reviewed fix is later", patched: "0.141.0", reviewed: "0.160.0", pin: "v0.152.0", want: true},
		{name: "no reviewed advisory", patched: "0.141.0", pin: "v0.152.0", want: true},
		{name: "no patch", reviewed: "0.141.0", pin: "v0.152.0", want: true},
		{name: "several patches", patched: "0.141.0, 0.139.4", reviewed: "0.141.0", pin: "v0.152.0", want: true},
		{name: "unreadable patch", patched: "next", reviewed: "0.141.0", pin: "v0.152.0", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := `[{"ghsa_id":"GHSA-test-fixture","state":"published","vulnerabilities":[{"package":{"ecosystem":"go","name":"` + module + `"},"vulnerable_version_range":">= v0.10.0","patched_versions":"` + tc.patched + `"}]}]`
			page, err := decodeAdvisoryPage(strings.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			reviewed := func(id, path string) (string, error) {
				if id != "GHSA-test-fixture" || path != module {
					t.Errorf("reviewed advisory asked for %s %s", id, path)
				}
				return tc.reviewed, nil
			}
			got, err := matchRepositoryAdvisories([][]repositoryAdvisory{page}, []goDependency{{Path: module, Version: tc.pin}}, reviewed)
			if err != nil {
				t.Fatal(err)
			}
			if affected := len(got) > 0; affected != tc.want {
				t.Fatalf("pin %s, patched %q, reviewed %q: findings %v, want affected %t", tc.pin, tc.patched, tc.reviewed, got, tc.want)
			}
		})
	}
	failing := func(string, string) (string, error) {
		return "", errors.New("GitHub answered HTTP 502 for the reviewed advisory")
	}
	payload := `[{"ghsa_id":"GHSA-test-fixture","state":"published","vulnerabilities":[{"package":{"ecosystem":"go","name":"` + module + `"},"vulnerable_version_range":">= v0.10.0","patched_versions":"0.141.0"}]}]`
	page, err := decodeAdvisoryPage(strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchRepositoryAdvisories([][]repositoryAdvisory{page}, []goDependency{{Path: module, Version: "v0.152.0"}}, failing); err == nil {
		t.Error("a failed reviewed advisory read cleared the finding instead of failing the check")
	}
}

func TestRepositoryAdvisoriesReadTheReviewedFixForTheModule(t *testing.T) {
	t.Parallel()
	const module = "github.com/getkin/kin-openapi"
	for _, tc := range []struct {
		name, body, want string
	}{
		{name: "one match", body: `{"vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/getkin/kin-openapi"},"first_patched_version":"0.141.0"}]}`, want: "0.141.0"},
		{name: "subpackage", body: `{"vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/getkin/kin-openapi/openapi3filter"},"first_patched_version":"0.141.0"}]}`, want: "0.141.0"},
		{name: "other module", body: `{"vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/example/other"},"first_patched_version":"0.141.0"}]}`},
		{name: "unnamed package", body: `{"vulnerabilities":[{"package":{"ecosystem":"go","name":""},"first_patched_version":"0.141.0"}]}`},
		{name: "two branches", body: `{"vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/getkin/kin-openapi"},"first_patched_version":"0.141.0"},{"package":{"ecosystem":"go","name":"github.com/getkin/kin-openapi"},"first_patched_version":"0.139.4"}]}`},
		{name: "other ecosystem", body: `{"vulnerabilities":[{"package":{"ecosystem":"npm","name":"github.com/getkin/kin-openapi"},"first_patched_version":"0.141.0"}]}`},
	} {
		got, err := reviewedFixFor(strings.NewReader(tc.body), module)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: reviewed fix %q, want %q", tc.name, got, tc.want)
		}
	}
	if _, err := reviewedFixFor(strings.NewReader("not json"), module); err == nil {
		t.Error("an unreadable reviewed advisory was accepted")
	}
}

type cannedAdvisoryTransport struct {
	status int
	body   string
	asked  *string
}

func (c cannedAdvisoryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	*c.asked = req.URL.String()
	return &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(c.body)), Header: http.Header{}, Request: req}, nil
}

func TestRepositoryAdvisoriesAskGitHubForTheReviewedAdvisory(t *testing.T) {
	t.Parallel()
	const module = "github.com/getkin/kin-openapi"
	for _, tc := range []struct {
		name, body, want string
		status           int
		wantErr          bool
	}{
		{name: "reviewed", status: http.StatusOK, body: `{"vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/getkin/kin-openapi"},"first_patched_version":"0.141.0"}]}`, want: "0.141.0"},
		{name: "no reviewed advisory", status: http.StatusNotFound, body: `{"message":"Not Found"}`},
		{name: "GitHub failed", status: http.StatusBadGateway, wantErr: true},
	} {
		var asked string
		client := &http.Client{Transport: cannedAdvisoryTransport{status: tc.status, body: tc.body, asked: &asked}}
		got, err := reviewedFixFrom(context.Background(), client, "")("GHSA-test-fixture", module)
		if asked != "https://api.github.com/advisories/GHSA-test-fixture" {
			t.Errorf("%s: asked %q", tc.name, asked)
		}
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%s: reviewed fix %q, error %v; want %q, error %t", tc.name, got, err, tc.want, tc.wantErr)
		}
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

func TestRepositoryAdvisoriesUseLongestMatchingModule(t *testing.T) {
	t.Parallel()
	const payload = `[{"ghsa_id":"GHSA-fixture","state":"published","vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/aws/aws-sdk-go-v2/service/s3"},"vulnerable_version_range":"< 1.4.0"}]}]`
	page, err := decodeAdvisoryPage(strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	core := goDependency{Path: "github.com/aws/aws-sdk-go-v2", Version: "v1.2.0"}
	for _, tc := range []struct {
		name, version string
		want          []string
	}{
		{name: "patched nested module", version: "v1.9.0"},
		{name: "vulnerable nested module", version: "v1.3.0", want: []string{"github.com/aws/aws-sdk-go-v2/service/s3 v1.3.0 is affected by GHSA-fixture (< 1.4.0)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s3 := goDependency{Path: "github.com/aws/aws-sdk-go-v2/service/s3", Version: tc.version}
			got, err := matchRepositoryAdvisories([][]repositoryAdvisory{page}, []goDependency{core, s3}, noReviewedAdvisory)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("findings %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReviewAdvisoryChecksAllSelectedVersions(t *testing.T) {
	t.Parallel()
	const payload = `[{"ghsa_id":"GHSA-fixture","state":"published","vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/aws/aws-sdk-go-v2/service/s3"},"vulnerable_version_range":"< 1.4.0"}]}]`
	page, err := decodeAdvisoryPage(strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	selected := []goDependency{
		{Path: "github.com/aws/aws-sdk-go-v2/service/s3", Version: "v1.9.0"},
		{Path: "github.com/aws/aws-sdk-go-v2/service/s3", Version: "v1.3.0"},
	}
	got, err := matchRepositoryAdvisories([][]repositoryAdvisory{page}, selected, noReviewedAdvisory)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.Contains(got[0], "v1.3.0") {
		t.Errorf("fixture findings=%v, want the selected v1.3.0 finding", got)
	}
}

func TestRepositoryAdvisoriesRejectIncompleteCollection(t *testing.T) {
	t.Parallel()
	for _, response := range []string{"", "{}", "null", "[]\n{", "[] trailing garbage"} {
		if _, err := decodeAdvisoryPage(strings.NewReader(response)); err == nil {
			t.Errorf("incomplete advisory response %q was accepted", response)
		}
	}
	if _, err := matchRepositoryAdvisories([][]repositoryAdvisory{{{}}}, nil, noReviewedAdvisory); err == nil {
		t.Error("advisory missing its identifier and state was accepted")
	}
}

func TestRepositoryAdvisoriesRejectOversizedPage(t *testing.T) {
	t.Parallel()
	payload := "[]" + strings.Repeat(" ", 32<<20)
	if _, err := decodeAdvisoryPage(strings.NewReader(payload)); err == nil {
		t.Fatal("an advisory page larger than 32 MiB was accepted as complete")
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
