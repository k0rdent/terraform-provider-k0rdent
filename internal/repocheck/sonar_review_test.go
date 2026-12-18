package repocheck

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

const sonarFixtureSource = `package example

func revise() {
	println("first")
	println("second")
}
`

const sonarFixtureKey = "go:S3776\texample.go\trevise"

func TestSonarIssueReview(t *testing.T) {
	accepted := sonarFixtureKey + "\taccepted\tThe full sequence belongs together.\n"
	emptyReason := sonarFixtureKey + "\taccepted\t \n"
	falsePositive := sonarFixtureKey + "\tfalse-positive\tThe rule missed this guard.\n"
	issue := "unlisted SonarQube issue go:S3776 example.go:4 (revise): Review this function.\n"
	row := sonarFixtureKey + "\taccepted\t<reason>"
	stale := "stale SonarQube row in ci/sonar-issues.tsv, delete it:\n" + strings.TrimSpace(accepted)
	for _, test := range []struct {
		name, source, reviews string
		count                 int
		lines                 []int
		want                  []string
	}{
		{name: "unlisted", count: 1, source: sonarFixtureSource, lines: []int{4}, want: []string{issue, row}},
		{name: "stale", count: 1, source: sonarFixtureSource, reviews: accepted, want: []string{stale}},
		{name: "duplicate needs another row", count: 1, source: sonarFixtureSource, reviews: accepted, lines: []int{3, 4}, want: []string{issue, row}},
		{name: "duplicate with two rows", source: sonarFixtureSource, reviews: accepted + falsePositive, lines: []int{3, 4}},
		{name: "extra duplicate row is stale", count: 1, source: sonarFixtureSource, reviews: accepted + falsePositive, lines: []int{4}, want: []string{strings.Replace(stale, strings.TrimSpace(accepted), strings.TrimSpace(falsePositive), 1)}},
		{name: "line moved within the function", source: "\n" + sonarFixtureSource, reviews: accepted, lines: []int{5}},
		{name: "function renamed", count: 2, source: strings.Replace(sonarFixtureSource, "revise", "renamed", 1), reviews: accepted, lines: []int{4},
			want: []string{"unlisted SonarQube issue go:S3776 example.go:4 (renamed): Review this function.", "go:S3776\texample.go\trenamed\taccepted\t<reason>", stale}},
		{name: "accepted without a reason", count: 1, source: sonarFixtureSource, reviews: emptyReason, lines: []int{4},
			want: []string{"ci/sonar-issues.tsv:1: accepted requires a reason"}},
		{name: "false positive without a reason", count: 1, source: sonarFixtureSource, reviews: strings.Replace(emptyReason, "accepted", "false-positive", 1), lines: []int{4},
			want: []string{"ci/sonar-issues.tsv:1: false-positive requires a reason"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			findings, err := collectSonarFindings(func(page int) (sonarPaging, []sonarFinding, error) {
				var data sonarIssuePage
				payload := fmt.Sprintf(`{"paging":{"pageIndex":%d,"total":%d},"issues":[]}`, page, len(test.lines))
				if page <= len(test.lines) {
					payload = fmt.Sprintf(`{"paging":{"pageIndex":%d,"total":%d},"issues":[{"key":"id-%d","rule":"go:S3776","component":"fixture:example.go","line":%d,"message":"Review this function."}]}`,
						page, len(test.lines), page, test.lines[page-1])
				}
				err := json.Unmarshal([]byte(payload), &data)
				return data.Paging, data.Issues, err
			})
			if err != nil {
				t.Fatal(err)
			}
			tree := fstest.MapFS{"example.go": {Data: []byte(test.source)}}
			got := sonarFixtureProblems(t, tree, findings, test.reviews)
			if len(got) != test.count {
				t.Fatalf("expected %d problems, got %q", test.count, got)
			}
			combined := strings.Join(got, "\n")
			for _, want := range test.want {
				if !strings.Contains(combined, want) {
					t.Errorf("missing %q in review problems %q", want, got)
				}
			}
		})
	}
}

func sonarFixtureProblems(t *testing.T, tree fstest.MapFS, findings []sonarFinding, list string) []string {
	t.Helper()
	reviews, err := readSonarReviews(strings.NewReader(list))
	if err != nil {
		return []string{err.Error()}
	}
	issues, err := locateSonarIssues(tree, findings)
	if err != nil {
		t.Fatal(err)
	}
	return matchSonarIssues(issues, reviews).problems()
}

func TestSonarSearchQueriesAndReview(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		var payload string
		switch r.URL.Path {
		case "/api/issues/search":
			if query.Get("components") != "fixture" || query.Get("scopes") != "MAIN" ||
				query.Get("types") != "CODE_SMELL,BUG,VULNERABILITY" || query.Get("resolved") != "false" {
				t.Errorf("unexpected issue search query %v", query)
			}
			payload = `{"paging":{"pageIndex":1,"total":1},"issues":[{"key":"issue","type":"BUG","rule":"go:S1","component":"fixture:example.go","line":3,"message":"A bug."}]}`
		case "/api/hotspots/search":
			if query.Get("project") != "fixture" || query.Get("status") != "TO_REVIEW" {
				t.Errorf("unexpected hotspot search query %v", query)
			}
			payload = `{"paging":{"pageIndex":1,"total":1},"hotspots":[{"key":"hotspot","ruleKey":"go:S2","component":"fixture:example.go","line":4,"message":"A hotspot."}]}`
		default:
			http.NotFound(w, r)
			return
		}
		if _, err := io.WriteString(w, payload); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	client := sonarCI{api: server.URL, client: server.Client()}
	issues, err := client.issues(t.Context(), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	hotspots, err := client.hotspots(t.Context(), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	findings := slices.Concat(issues, hotspots)
	tree := fstest.MapFS{"example.go": {Data: []byte(sonarFixtureSource)}}
	bug := "go:S1\texample.go\trevise\taccepted\tReviewed bug.\n"
	hotspot := "go:S2\texample.go\trevise\tfalse-positive\tReviewed hotspot.\n"
	got := sonarFixtureProblems(t, tree, findings, bug)
	if len(got) != 1 || !strings.Contains(got[0], "go:S2 example.go:4 (revise): A hotspot.") {
		t.Fatalf("expected an unlisted hotspot, got %q", got)
	}
	if got := sonarFixtureProblems(t, tree, findings, bug+hotspot); len(got) != 0 {
		t.Fatalf("reviewed findings did not match: %q", got)
	}
}

func TestSonarIssueScopeUsesPhysicalGoLines(t *testing.T) {
	tree := fstest.MapFS{"example.go": {Data: []byte(`package example
type Sample[A, B any] struct{}
var x = 1
//line fake.go:300
func (*Sample[A, B]) revise() {}
`)}}
	findings := []sonarFinding{
		{Rule: "go:S1", Component: "fixture:example.go", Line: 3},
		{Rule: "go:S2", Component: "fixture:example.go", Line: 5},
	}
	list := "go:S1\texample.go\t<file>\taccepted\tReviewed declaration.\n" +
		"go:S2\texample.go\tSample.revise\taccepted\tReviewed method.\n"
	if got := sonarFixtureProblems(t, tree, findings, list); len(got) != 0 {
		t.Fatalf("unexpected review problems: %q", got)
	}
}
