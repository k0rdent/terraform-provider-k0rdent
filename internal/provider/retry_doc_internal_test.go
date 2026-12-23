package provider

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// statusNumber is a three-digit HTTP status as prose writes one.
var statusNumber = regexp.MustCompile(`\b[1-5][0-9]{2}\b`)

// answersToAResentDelete are the statuses the section names as what a DELETE
// sent twice can be answered with. They're answers the provider reads, not
// statuses it retries, so the section may name them in any paragraph.
var answersToAResentDelete = map[string]bool{"204": true, "409": true}

// notRetriedLead opens the paragraph that names what isn't retried.
const notRetriedLead = "Nothing else is retried"

// everyRetriedStatusIsDocumented holds the "Behavior under load" section of
// the page at doc to retriedStatuses, which reads them from the
// retry code, both ways. Every retried status is named in it. A status the
// "Nothing else is retried" paragraph names isn't retried. Any other status
// it names is retried, or is an answer to a resent DELETE.
func everyRetriedStatusIsDocumented(page, doc string) error {
	const heading = "## Behavior under load"
	_, section, found := strings.Cut(page, heading)
	if !found {
		return fmt.Errorf("%s has no %q section", doc, heading)
	}
	if end := strings.Index(section, "\n## "); end >= 0 {
		section = section[:end]
	}
	retried := map[string]bool{}
	var all []string
	for _, status := range retriedStatuses() {
		retried[strconv.Itoa(status)] = true
		all = append(all, strconv.Itoa(status))
	}

	named, problems := checkRetryParagraphs(section, doc, retried)
	var missing []string
	for _, s := range all {
		if !named[s] {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		problems = append(problems, fmt.Sprintf("the provider retries %s and %s's %q doesn't say so",
			strings.Join(missing, ", "), doc, heading))
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

func checkRetryParagraphs(section, doc string, retried map[string]bool) (map[string]bool, []string) {
	named := map[string]bool{}
	var problems []string
	for _, para := range strings.Split(section, "\n\n") {
		refusing := strings.HasPrefix(strings.TrimSpace(para), notRetriedLead)
		for _, s := range statusNumber.FindAllString(para, -1) {
			named[s] = true
			switch {
			case refusing && retried[s]:
				problems = append(problems, fmt.Sprintf("%s says %s isn't retried and the provider retries it", doc, s))
			case !refusing && !retried[s] && !answersToAResentDelete[s]:
				problems = append(problems, fmt.Sprintf("%s says %s is retried and the provider doesn't retry it", doc, s))
			}
		}
	}
	return named, problems
}

// retriedStatuses is every status some request is retried on, in order, read
// from retryable itself so docs/guides/known-limitations.md is held to what the
// provider does. A DELETE isn't asked about: destroy_rule_internal_test.go
// keeps it to the destroy path.
func retriedStatuses() []int {
	var out []int
	for status := 100; status < 600; status++ {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut,
			http.MethodPost, http.MethodPatch} {
			if _, ok := retryable(method, "", status); ok {
				out = append(out, status)
				break
			}
		}
	}
	return out
}

func TestEveryRetriedStatusIsDocumented(t *testing.T) {
	full := "## Behavior under load\n\nA 429, a 503, and a 502 or 504 are waited out.\n\n## Next\n"
	if err := everyRetriedStatusIsDocumented(
		full, "docs/guides/known-limitations.md"); err != nil {
		t.Fatalf("refused: %v", err)
	}
	// The number has to be in the section, not anywhere on the page.
	short := "## Behavior under load\n\nA 429 is waited out.\n\n## Next\n503 502 504\n"
	err := everyRetriedStatusIsDocumented(
		short, "docs/guides/known-limitations.md")
	if err == nil || !strings.Contains(err.Error(), "502, 503, 504") {
		t.Fatalf("err = %v", err)
	}
}

// The other way round: a status the section says is retried, and the
// provider doesn't retry, fails too, and so does one the "Nothing else is
// retried" paragraph names that the provider does retry.
func TestADocumentedRetryTheProviderDoesntMakeFails(t *testing.T) {
	const retried = "A 429, a 503, and a 502 or 504 are waited out."
	for name, tc := range map[string]struct{ section, want string }{
		"a retry the code doesn't make": {retried + "\n\nA 418 is waited out the same way.",
			"says 418 is retried and the provider doesn't retry it"},
		"a refusal the code retries": {retried + "\n\nNothing else is retried, deliberately. A 503 is reported at once.",
			"says 503 isn't retried and the provider retries it"},
		"answers to a resent delete": {retried + "\n\nA resent DELETE can meet a 409, or a 204 by the contract." +
			"\n\nNothing else is retried, deliberately. A 401 or a 500 is reported.", ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := everyRetriedStatusIsDocumented("## Behavior under load\n\n"+tc.section+"\n\n## Next\n", "docs/guides/known-limitations.md")
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestTheRepositorysRetriesAreDocumented(t *testing.T) {
	const doc = "docs/guides/known-limitations.md"
	page, err := os.ReadFile(filepath.Join("..", "..", doc))
	if err != nil {
		t.Fatal(err)
	}
	if err := everyRetriedStatusIsDocumented(string(page), doc); err != nil {
		t.Error(err)
	}
}
