package repocheck

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	pathpkg "path"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const sonarReviewList = "ci/sonar-issues.tsv"
const sonarExistingReason = "present on main when the gate began"

type sonarFinding struct {
	Key, Rule, Component, Type, Message string
	Line                                int
}

type sonarPaging struct {
	PageIndex int
	Total     *int
}

type sonarIssuePage struct {
	Paging sonarPaging
	Issues []sonarFinding
}

func (s sonarCI) issues(ctx context.Context, project string) ([]sonarFinding, error) {
	query := url.Values{
		"components": {project}, "resolved": {"false"}, "scopes": {"MAIN"},
		"types": {"CODE_SMELL,BUG,VULNERABILITY"}, "ps": {"500"},
	}
	return collectSonarFindings(func(page int) (sonarPaging, []sonarFinding, error) {
		query.Set("p", strconv.Itoa(page))
		var data sonarIssuePage
		err := s.request(ctx, http.MethodGet, "/api/issues/search", query, &data)
		return data.Paging, data.Issues, err
	})
}

func (s sonarCI) hotspots(ctx context.Context, project string) ([]sonarFinding, error) {
	query := url.Values{"project": {project}, "status": {"TO_REVIEW"}, "ps": {"500"}}
	return collectSonarFindings(func(page int) (sonarPaging, []sonarFinding, error) {
		query.Set("p", strconv.Itoa(page))
		var data struct {
			Paging   sonarPaging
			Hotspots []struct {
				sonarFinding
				RuleKey string
			}
		}
		if err := s.request(ctx, http.MethodGet, "/api/hotspots/search", query, &data); err != nil {
			return sonarPaging{}, nil, err
		}
		findings := make([]sonarFinding, 0, len(data.Hotspots))
		for _, hotspot := range data.Hotspots {
			finding := hotspot.sonarFinding
			finding.Rule = hotspot.RuleKey
			findings = append(findings, finding)
		}
		return data.Paging, findings, nil
	})
}

func collectSonarFindings(load func(int) (sonarPaging, []sonarFinding, error)) ([]sonarFinding, error) {
	return collectSonarPages(load, func(finding sonarFinding) string { return finding.Key })
}

func collectSonarPages[T any](load func(int) (sonarPaging, []T, error), key func(T) string) ([]T, error) {
	var findings []T
	seen := make(map[string]bool)
	total := 0
	for page := 1; ; page++ {
		paging, current, err := load(page)
		if err != nil {
			return nil, err
		}
		if paging.Total == nil || paging.PageIndex != page {
			return nil, fmt.Errorf("missing or invalid SonarQube pagination for page %d", page)
		}
		if page == 1 {
			total = *paging.Total
		}
		for _, finding := range current {
			id := key(finding)
			if id == "" || seen[id] {
				return nil, fmt.Errorf("missing or duplicate SonarQube key %q", id)
			}
			seen[id] = true
		}
		findings = append(findings, current...)
		if *paging.Total != total || len(findings) > total || (len(current) == 0 && len(findings) < total) {
			return nil, fmt.Errorf("received %d of %d SonarQube findings by page %d", len(findings), total, page)
		}
		if len(findings) == total {
			return findings, nil
		}
	}
}

type sonarIssueKey struct {
	rule, dir, message string
}

func (key sonarIssueKey) row(status, reason string) string {
	return strings.Join([]string{key.rule, key.dir, key.message, status, reason}, "\t")
}

type sonarReview struct {
	key sonarIssueKey
}

func readSonarReviews(input io.Reader) ([]sonarReview, error) {
	var reviews []sonarReview
	scanner := bufio.NewScanner(input)
	for line := 1; scanner.Scan(); line++ {
		row := scanner.Text()
		if strings.TrimSpace(row) == "" || strings.HasPrefix(row, "#") {
			continue
		}
		fields := strings.Split(row, "\t")
		if len(fields) != 5 || fields[0] == "" || !fs.ValidPath(fields[1]) ||
			strings.HasSuffix(fields[1], ".go") || normalizeSonarMessage(fields[2]) == "" {
			return nil, fmt.Errorf("%s:%d: expected rule, package directory, message, status and reason", sonarReviewList, line)
		}
		switch fields[3] {
		case "existing":
			if fields[4] != sonarExistingReason {
				return nil, fmt.Errorf("%s:%d: existing reason must be %q", sonarReviewList, line, sonarExistingReason)
			}
		case "accepted", "false-positive":
			if strings.TrimSpace(fields[4]) == "" {
				return nil, fmt.Errorf("%s:%d: %s requires a reason", sonarReviewList, line, fields[3])
			}
		default:
			return nil, fmt.Errorf("%s:%d: unknown status %q", sonarReviewList, line, fields[3])
		}
		reviews = append(reviews, sonarReview{sonarIssueKey{fields[0], fields[1], normalizeSonarMessage(fields[2])}})
	}
	return reviews, scanner.Err()
}

type sonarLocatedIssue struct {
	key sonarIssueKey
	sonarFinding
}

func normalizeSonarMessage(message string) string {
	return sonarMessageNumber.ReplaceAllString(strings.Join(strings.Fields(message), " "), "<number>")
}

var sonarMessageNumber = regexp.MustCompile(`[0-9]+`)

func locateSonarIssues(tree fs.FS, findings []sonarFinding) ([]sonarLocatedIssue, error) {
	lineCounts := make(map[string]int)
	located := make([]sonarLocatedIssue, 0, len(findings))
	for _, finding := range findings {
		_, path, ok := strings.Cut(finding.Component, ":")
		message := normalizeSonarMessage(finding.Message)
		if !ok || !fs.ValidPath(path) || !strings.HasSuffix(path, ".go") || finding.Rule == "" || message == "" {
			return nil, fmt.Errorf("unexpected SonarQube finding: %s %s:%d %q", finding.Rule, finding.Component, finding.Line, finding.Message)
		}
		lines, cached := lineCounts[path]
		if !cached {
			source, err := fs.ReadFile(tree, path)
			if err != nil {
				return nil, err
			}
			lines = bytes.Count(source, []byte("\n"))
			if len(source) > 0 && source[len(source)-1] != '\n' {
				lines++
			}
			lineCounts[path] = lines
		}
		if finding.Line < 0 || finding.Line > lines {
			return nil, fmt.Errorf("SonarQube finding line out of range: %s:%d", path, finding.Line)
		}
		key := sonarIssueKey{finding.Rule, pathpkg.Dir(path), message}
		located = append(located, sonarLocatedIssue{key, finding})
	}
	return located, nil
}

type sonarReviewResult struct {
	unlisted []sonarLocatedIssue
}

func matchSonarIssues(issues []sonarLocatedIssue, reviews []sonarReview) sonarReviewResult {
	var result sonarReviewResult
	rows := make(map[sonarIssueKey]int)
	matched := make(map[sonarIssueKey]int)
	for _, review := range reviews {
		rows[review.key]++
	}
	for _, issue := range issues {
		if matched[issue.key] == rows[issue.key] {
			result.unlisted = append(result.unlisted, issue)
		} else {
			matched[issue.key]++
		}
	}
	return result
}

func sonarSourcePath(component string) string {
	_, file, _ := strings.Cut(component, ":")
	return file
}

func (result sonarReviewResult) problems() []string {
	var problems []string
	for _, issue := range result.unlisted {
		problems = append(problems, fmt.Sprintf(
			"unlisted SonarQube issue %s %s:%d: %s\nAfter review, add a row to %s with your reason (use false-positive if the finding is mistaken):\n%s",
			issue.key.rule, sonarSourcePath(issue.Component), issue.Line, issue.Message,
			sonarReviewList, issue.key.row("accepted", "<reason>")))
	}
	return problems
}

func checkSonarIssues(t *testing.T, root string, findings []sonarFinding) {
	t.Helper()
	tree := os.DirFS(root)
	file, err := tree.Open(sonarReviewList)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reviews, err := readSonarReviews(file)
	if err != nil {
		t.Fatal(err)
	}
	issues, err := locateSonarIssues(tree, findings)
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range matchSonarIssues(issues, reviews).problems() {
		t.Error(problem)
	}
}
