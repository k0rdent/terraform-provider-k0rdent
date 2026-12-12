package repocheck

import (
	"bufio"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"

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
	var findings []sonarFinding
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
			if finding.Key == "" || seen[finding.Key] {
				return nil, fmt.Errorf("missing or duplicate SonarQube key %q", finding.Key)
			}
			seen[finding.Key] = true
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
	rule, file, function string
}

func (key sonarIssueKey) row(status, reason string) string {
	return strings.Join([]string{key.rule, key.file, key.function, status, reason}, "\t")
}

type sonarReview struct {
	key sonarIssueKey
	row string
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
			!strings.HasSuffix(fields[1], ".go") || fields[2] == "" {
			return nil, fmt.Errorf("%s:%d: expected rule, Go file, function, status and reason", sonarReviewList, line)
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
		reviews = append(reviews, sonarReview{sonarIssueKey{fields[0], fields[1], fields[2]}, row})
	}
	return reviews, scanner.Err()
}

type sonarLocatedIssue struct {
	key sonarIssueKey
	sonarFinding
}

type sonarGoFile struct {
	set  *token.FileSet
	file *ast.File
}

func locateSonarIssues(tree fs.FS, findings []sonarFinding) ([]sonarLocatedIssue, error) {
	files := make(map[string]sonarGoFile)
	located := make([]sonarLocatedIssue, 0, len(findings))
	for _, finding := range findings {
		_, path, ok := strings.Cut(finding.Component, ":")
		if !ok || !fs.ValidPath(path) || !strings.HasSuffix(path, ".go") || finding.Rule == "" {
			return nil, fmt.Errorf("unexpected SonarQube finding location: %s %s:%d", finding.Rule, finding.Component, finding.Line)
		}
		goFile, cached := files[path]
		if !cached {
			source, err := fs.ReadFile(tree, path)
			if err != nil {
				return nil, err
			}
			goFile.set = token.NewFileSet()
			goFile.file, err = parser.ParseFile(goFile.set, path, source, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			files[path] = goFile
		}
		if finding.Line < 0 || finding.Line > goFile.set.File(goFile.file.Pos()).LineCount() {
			return nil, fmt.Errorf("SonarQube finding line out of range: %s:%d", path, finding.Line)
		}
		function, err := goFile.functionAt(finding.Line)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, finding.Line, err)
		}
		key := sonarIssueKey{finding.Rule, path, function}
		located = append(located, sonarLocatedIssue{key, finding})
	}
	return located, nil
}

func (f sonarGoFile) functionAt(line int) (string, error) {
	for _, declaration := range f.file.Decls {
		fn, ok := declaration.(*ast.FuncDecl)
		if !ok || line < f.set.PositionFor(fn.Pos(), false).Line || line > f.set.PositionFor(fn.End(), false).Line {
			continue
		}
		return sonarFunctionName(fn)
	}
	return "<file>", nil
}

func sonarFunctionName(fn *ast.FuncDecl) (string, error) {
	if fn.Recv == nil {
		return fn.Name.Name, nil
	}
	receiver := ast.Unparen(fn.Recv.List[0].Type)
	if pointer, ok := receiver.(*ast.StarExpr); ok {
		receiver = ast.Unparen(pointer.X)
	}
	switch expr := receiver.(type) {
	case *ast.IndexExpr:
		receiver = expr.X
	case *ast.IndexListExpr:
		receiver = expr.X
	}
	name, ok := receiver.(*ast.Ident)
	if !ok {
		return "", fmt.Errorf("expected a named receiver type for %s", fn.Name.Name)
	}
	return name.Name + "." + fn.Name.Name, nil
}

type sonarReviewResult struct {
	unlisted []sonarLocatedIssue
	stale    []sonarReview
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
	for _, review := range reviews {
		if matched[review.key] == 0 {
			result.stale = append(result.stale, review)
		} else {
			matched[review.key]--
		}
	}
	return result
}

func (result sonarReviewResult) problems() []string {
	var problems []string
	for _, issue := range result.unlisted {
		problems = append(problems, fmt.Sprintf(
			"unlisted SonarQube issue %s %s:%d (%s): %s\nAfter review, add a row to %s with your reason (use false-positive if the finding is mistaken):\n%s",
			issue.key.rule, issue.key.file, issue.Line, issue.key.function, issue.Message,
			sonarReviewList, issue.key.row("accepted", "<reason>")))
	}
	for _, review := range result.stale {
		problems = append(problems, fmt.Sprintf("stale SonarQube row in %s, delete it:\n%s", sonarReviewList, review.row))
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
