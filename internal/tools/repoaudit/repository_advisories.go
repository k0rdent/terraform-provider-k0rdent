package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

const repoAdvisoryAudit = "repo-advisories"
const advisoryHost = "api.github.com"
const advisoryScheme = "https"

type goDependency struct {
	Path, Version string
}

type selectedGoModule struct {
	goDependency
	Replace *goDependency
}

func (a auditSystem) repositoryAdvisories(args []string) (int, error) {
	root := a.root
	switch len(args) {
	case 0:
	case 1:
		root = args[0]
	default:
		return 2, errors.New("repo-advisories accepts one checkout directory")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	return a.scanRepositoryAdvisories(ctx, root)
}

func (a auditSystem) scanRepositoryAdvisories(ctx context.Context, root string) (int, error) {
	checkout, err := os.OpenRoot(root)
	if err != nil {
		return 1, err
	}
	defer checkout.Close()
	tracked := exec.CommandContext(ctx, "git", "ls-files", "-z", "--", "go.mod", ":(glob)**/go.mod")
	tracked.Dir = checkout.Name()
	listed, err := tracked.Output()
	if err != nil {
		return 1, fmt.Errorf("list tracked module manifests: %w", err)
	}
	var manifests []string
	for _, path := range strings.Split(strings.TrimSuffix(string(listed), "\x00"), "\x00") {
		if path != "" {
			manifests = append(manifests, path)
		}
	}
	repos, count, err := groupAdvisoryDependencies(ctx, checkout, manifests)
	if err != nil {
		return 1, err
	}
	client := &http.Client{
		Transport:     &http.Transport{Proxy: http.ProxyFromEnvironment},
		Timeout:       30 * time.Second,
		CheckRedirect: checkAdvisoryRedirect,
	}
	defer client.CloseIdleConnections()
	token := advisoryToken(ctx)
	var findings []string
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		pages, err := fetchAdvisoryPages(ctx, client, repo, token)
		if err != nil {
			return 1, fmt.Errorf("read public advisories for %s: %w", repo, err)
		}
		matches, err := matchRepositoryAdvisories(pages, repos[repo], reviewedFixFrom(ctx, client, token))
		if err != nil {
			return 1, fmt.Errorf("evaluate advisories for %s: %w", repo, err)
		}
		findings = append(findings, matches...)
	}
	fmt.Fprintf(a.stdout, "Checked %d direct and tool module versions in %d GitHub repositories from %d manifests.\n", count, len(repos), len(manifests))
	if len(findings) == 0 {
		return 0, nil
	}
	slices.Sort(findings)
	for _, finding := range slices.Compact(findings) {
		fmt.Fprintln(a.stderr, finding)
	}
	return 1, errors.New("a selected Go module version is in a published repository advisory")
}

func advisoryToken(ctx context.Context) string {
	if token := os.Getenv("GH_TOKEN"); token != "" {
		return token
	}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		return token
	}
	saved, err := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(saved))
}

func checkAdvisoryRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || !isAdvisoryURL(req.URL) {
		return http.ErrUseLastResponse
	}
	return nil
}

func isAdvisoryURL(target *url.URL) bool {
	return target.Scheme == advisoryScheme && target.Host == advisoryHost && target.User == nil &&
		strings.HasSuffix(target.Path, "/security-advisories")
}

func fetchAdvisoryPages(ctx context.Context, client *http.Client, repo, token string) ([][]repositoryAdvisory, error) {
	endpoint := &url.URL{Scheme: advisoryScheme, Host: advisoryHost, Path: "/repos/" + repo + "/security-advisories",
		RawQuery: "state=published&per_page=100"}
	var pages [][]repositoryAdvisory
	for endpoint != nil {
		page, next, err := fetchAdvisoryPage(ctx, client, endpoint, token)
		if err != nil {
			return nil, err
		}
		pages = append(pages, page)
		endpoint = next
	}
	return pages, nil
}

func getAdvisoryJSON(ctx context.Context, client *http.Client, endpoint *url.URL, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return client.Do(req)
}

type reviewedFix func(id, module string) (string, error)

func reviewedFixFrom(ctx context.Context, client *http.Client, token string) reviewedFix {
	return func(id, module string) (string, error) {
		resp, err := getAdvisoryJSON(ctx, client, &url.URL{Scheme: advisoryScheme, Host: advisoryHost, Path: "/advisories/" + id}, token)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return "", nil
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("GitHub answered HTTP %d for the reviewed advisory", resp.StatusCode)
		}
		return reviewedFixFor(resp.Body, module)
	}
}

type reviewedAdvisory struct {
	Vulnerabilities []struct {
		Package      advisoryPackage
		FirstPatched string `json:"first_patched_version"`
	}
}

func reviewedFixFor(body io.Reader, module string) (string, error) {
	var reviewed reviewedAdvisory
	if err := json.NewDecoder(body).Decode(&reviewed); err != nil {
		return "", fmt.Errorf("decode the reviewed advisory: %w", err)
	}
	var fixes []string
	for _, vulnerable := range reviewed.Vulnerabilities {
		if vulnerable.Package.Name != "" && vulnerable.Package.inModule(module) {
			fixes = append(fixes, vulnerable.FirstPatched)
		}
	}
	if len(fixes) != 1 {
		return "", nil
	}
	return fixes[0], nil
}

func fetchAdvisoryPage(ctx context.Context, client *http.Client, endpoint *url.URL, token string) ([]repositoryAdvisory, *url.URL, error) {
	resp, err := getAdvisoryJSON(ctx, client, endpoint, token)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("GitHub answered HTTP %d", resp.StatusCode)
	}
	page, err := decodeAdvisoryPage(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	next, err := nextAdvisoryPage(resp.Header.Get("Link"))
	return page, next, err
}

func decodeAdvisoryPage(body io.Reader) ([]repositoryAdvisory, error) {
	var page []repositoryAdvisory
	limit := &io.LimitedReader{R: body, N: 32<<20 + 1}
	decoder := json.NewDecoder(limit)
	if err := decoder.Decode(&page); err != nil {
		return nil, fmt.Errorf("decode advisory page: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("decode advisory page: multiple JSON values")
		}
		return nil, fmt.Errorf("decode advisory page: %w", err)
	}
	if limit.N == 0 {
		return nil, errors.New("decode advisory page: response exceeds 32 MiB")
	}
	if page == nil {
		return nil, errors.New("the advisory endpoint did not return a collection")
	}
	return page, nil
}

func nextAdvisoryPage(header string) (*url.URL, error) {
	for _, link := range strings.Split(header, ",") {
		target, rel, _ := strings.Cut(link, ";")
		if strings.TrimSpace(rel) != `rel="next"` {
			continue
		}
		next, err := url.Parse(strings.Trim(strings.TrimSpace(target), "<>"))
		if err != nil || !isAdvisoryURL(next) {
			return nil, errors.New("unexpected repository advisory page link")
		}
		return next, nil
	}
	return nil, nil
}

func groupAdvisoryDependencies(ctx context.Context, root *os.Root, manifests []string) (map[string][]goDependency, int, error) {
	if len(manifests) == 0 {
		return nil, 0, errors.New("no tracked Go module manifests")
	}
	seen := make(map[goDependency]bool)
	repos := make(map[string][]goDependency)
	for _, path := range manifests {
		selected, err := directAndToolModules(ctx, root, path)
		if err != nil {
			return nil, 0, fmt.Errorf("read %s: %w", path, err)
		}
		for _, dep := range selected {
			if seen[dep] {
				continue
			}
			repo, err := moduleAdvisoryRepo(dep.Path)
			if err != nil {
				return nil, 0, err
			}
			seen[dep] = true
			repos[repo] = append(repos[repo], dep)
		}
	}
	if len(seen) == 0 {
		return nil, 0, errors.New("no direct or tool modules found")
	}
	return repos, len(seen), nil
}

func directAndToolModules(ctx context.Context, root *os.Root, manifest string) ([]goDependency, error) {
	data, err := root.ReadFile(manifest)
	if err != nil {
		return nil, err
	}
	file, err := modfile.Parse(manifest, data, nil)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "go", "list", "-mod=readonly", "-m", "-json", "all")
	cmd.Dir = filepath.Join(root.Name(), filepath.Dir(manifest))
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=auto")
	listed, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("resolve the selected module graph: %w", err)
	}
	modules, err := decodeSelectedModules(listed)
	if err != nil {
		return nil, err
	}
	return pickAdvisoryModules(file, modules)
}

func decodeSelectedModules(listed []byte) (map[string]selectedGoModule, error) {
	modules := make(map[string]selectedGoModule)
	decoder := json.NewDecoder(bytes.NewReader(listed))
	for {
		var module selectedGoModule
		err := decoder.Decode(&module)
		if errors.Is(err, io.EOF) {
			return modules, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decode selected modules: %w", err)
		}
		modules[module.Path] = module
	}
}

func pickAdvisoryModules(file *modfile.File, modules map[string]selectedGoModule) ([]goDependency, error) {
	wanted := make(map[string]bool)
	for _, require := range file.Require {
		if !require.Indirect {
			wanted[require.Mod.Path] = true
		}
	}
	for _, tool := range file.Tool {
		owner := toolModule(tool.Path, modules)
		if owner == "" {
			return nil, fmt.Errorf("no selected module owns tool %s", tool.Path)
		}
		if owner != file.Module.Mod.Path {
			wanted[owner] = true
		}
	}
	selected := make([]goDependency, 0, len(wanted))
	for _, path := range slices.Sorted(maps.Keys(wanted)) {
		mod := modules[path]
		dep := mod.goDependency
		if mod.Replace != nil {
			dep = *mod.Replace
		}
		if !semver.IsValid(dep.Version) {
			return nil, fmt.Errorf("module %s has no selected upstream version", path)
		}
		selected = append(selected, dep)
	}
	return selected, nil
}

func toolModule(tool string, modules map[string]selectedGoModule) string {
	var owner string
	for path := range modules {
		if len(path) > len(owner) && (tool == path || strings.HasPrefix(tool, path+"/")) {
			owner = path
		}
	}
	return owner
}

func moduleAdvisoryRepo(path string) (string, error) {
	parts := strings.Split(path, "/")
	if len(parts) >= 3 && parts[0] == "github.com" {
		return parts[1] + "/" + parts[2], nil
	}
	if len(parts) >= 3 && parts[0] == "golang.org" && parts[1] == "x" {
		return "golang/" + parts[2], nil
	}
	switch path {
	case "go.yaml.in/yaml/v3":
		return "yaml/go-yaml", nil
	case "google.golang.org/protobuf":
		return "protocolbuffers/protobuf-go", nil
	case "honnef.co/go/tools":
		return "dominikh/go-tools", nil
	case "k8s.io/apimachinery":
		return "kubernetes/apimachinery", nil
	case "k8s.io/client-go":
		return "kubernetes/client-go", nil
	default:
		return "", fmt.Errorf("record the upstream advisory repository for %s", path)
	}
}

type advisoryPackage struct {
	Name      string
	Ecosystem string
}

type repositoryAdvisory struct {
	ID              string `json:"ghsa_id"`
	State           string
	WithdrawnAt     string `json:"withdrawn_at"`
	Vulnerabilities []struct {
		Package advisoryPackage
		Range   string `json:"vulnerable_version_range"`
		Patched string `json:"patched_versions"`
	}
}

func matchRepositoryAdvisories(pages [][]repositoryAdvisory, selected []goDependency, reviewed reviewedFix) ([]string, error) {
	if len(pages) == 0 || slices.ContainsFunc(pages, func(page []repositoryAdvisory) bool { return page == nil }) {
		return nil, errors.New("the advisory endpoint did not return a collection")
	}
	var findings []string
	for _, page := range pages {
		for _, advisory := range page {
			matches, err := advisory.matchModules(selected, reviewed)
			if err != nil {
				return nil, err
			}
			findings = append(findings, matches...)
		}
	}
	return findings, nil
}

func (a repositoryAdvisory) matchModules(selected []goDependency, reviewed reviewedFix) ([]string, error) {
	if a.ID == "" || a.State == "" {
		return nil, errors.New("an advisory is missing its identifier or state")
	}
	if a.State != "published" || a.WithdrawnAt != "" {
		return nil, nil
	}
	var findings []string
	for _, vulnerable := range a.Vulnerabilities {
		owner := vulnerable.Package.longestMatchingModule(selected)
		if owner < 0 {
			continue
		}
		path := selected[owner].Path
		for _, dep := range selected {
			if dep.Path != path {
				continue
			}
			match, err := inAdvisoryRange(dep.Version, vulnerable.Range)
			if err != nil {
				return nil, fmt.Errorf("%s for %s: %w", a.ID, dep.Path, err)
			}
			if match && atOrAfterOnlyPatch(dep.Version, vulnerable.Patched) {
				fixed, err := reviewed(a.ID, dep.Path)
				if err != nil {
					return nil, fmt.Errorf("%s for %s: %w", a.ID, dep.Path, err)
				}
				match = !atOrAfterOnlyPatch(dep.Version, fixed)
			}
			if match {
				findings = append(findings, fmt.Sprintf("%s %s is affected by %s (%s)", dep.Path, dep.Version, a.ID, vulnerable.Range))
			}
		}
	}
	return findings, nil
}

func (p advisoryPackage) longestMatchingModule(selected []goDependency) int {
	owner := -1
	for i, dep := range selected {
		if p.inModule(dep.Path) && (owner < 0 || len(dep.Path) > len(selected[owner].Path)) {
			owner = i
		}
	}
	return owner
}

func atOrAfterOnlyPatch(version, patched string) bool {
	reference := "v" + strings.TrimPrefix(strings.TrimSpace(patched), "v")
	return semver.IsValid(reference) && semver.Compare(version, reference) >= 0
}

var goMajorDir = regexp.MustCompile(`^v(?:[2-9]|[1-9][0-9]+)$`)

func (p advisoryPackage) inModule(module string) bool {
	if p.Ecosystem != "go" {
		return false
	}
	if p.Name == module || p.Name == "" {
		return true
	}
	suffix, ok := strings.CutPrefix(p.Name, module+"/")
	first, _, _ := strings.Cut(suffix, "/")
	return ok && !goMajorDir.MatchString(first)
}

var advisoryTerm = regexp.MustCompile(`^\s*(<=|>=|<|>|=)?\s*(v?[0-9][^\s,]*)\s*$`)

var advisoryThroughTerm = regexp.MustCompile(`^\s*(?:>=\s*)?(v?[0-9][^\s,]*)\s+through\s+(v?[0-9][^\s,]*)\s*$`)

func advisoryTerms(sequence string) []string {
	var terms []string
	for _, term := range strings.Split(sequence, ",") {
		if bounds := advisoryThroughTerm.FindStringSubmatch(term); bounds != nil {
			terms = append(terms, ">= "+bounds[1], "<= "+bounds[2])
			continue
		}
		terms = append(terms, term)
	}
	return terms
}

func inAdvisoryRange(version, sequence string) (bool, error) {
	match := true
	for _, term := range advisoryTerms(sequence) {
		parts := advisoryTerm.FindStringSubmatch(term)
		if parts == nil {
			return false, fmt.Errorf("unsupported Go version range %q", sequence)
		}
		reference := "v" + strings.TrimPrefix(parts[2], "v")
		if !semver.IsValid(reference) {
			return false, fmt.Errorf("invalid Go version %q in advisory", parts[2])
		}
		match = compareAdvisoryVersion(semver.Compare(version, reference), parts[1]) && match
	}
	return match, nil
}

func compareAdvisoryVersion(cmp int, op string) bool {
	switch op {
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	default:
		return cmp == 0
	}
}
