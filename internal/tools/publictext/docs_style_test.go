package main

import (
	"strings"
	"testing"
)

func TestDocsStyleFindsEachPlantedRule(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, body, rule string }{
		{"dash", "Read — then plan.", "em-dash"},
		{"semicolon", "Read first; then plan.", "semicolon"},
		{"numeric semicolon entity", "Read first&#59; then plan.", "semicolon"},
		{"named semicolon entity", "Read first&semi; then plan.", "semicolon"},
		{"list label", "- **State:** ready.", "bold-label"},
		{"ordered label", "1. **State**: ready.", "bold-label"},
		{"garnering", "The tool is garnering interest.", "vocabulary"},
		{"bolstering", "The check is bolstering confidence.", "vocabulary"},
		{"nuanced", "That is a nuanced answer.", "vocabulary"},
		{"quietly", "It quietly runs the check.", "vocabulary"},
		{"valuable", "This is valuable.", "vocabulary"},
		{"enhance", "The change is enhancing it.", "vocabulary"},
		{"enduring", "The fix is enduring.", "vocabulary"},
		{"align", "The chart aligns with the notes.", "vocabulary"},
		{"showcase", "The video is showcasing it.", "vocabulary"},
		{"wrapped phrase", "It is worth\nnoting that the provider returned a plan.", "stock-phrase"},
		{"two sentence contrast", "It isn't a cache. It's a queue.", "binary-contrast"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			hits := scanDocsStyle([]byte(test.body))
			if got := hits[test.rule]; len(got) != 1 || got[0] != 1 {
				t.Fatalf("expected one %s hit on line 1, got %v", test.rule, hits)
			}
		})
	}
}

func TestDocsStyleReportsThePhysicalMatchLine(t *testing.T) {
	t.Parallel()
	hits := scanDocsStyle([]byte("Read first\n; then plan."))
	if got := hits["semicolon"]; len(got) != 1 || got[0] != 2 {
		t.Fatalf("semicolon on physical line 2 reported as %v", got)
	}
}

func TestDocsStyleSkipsMarkdownSyntax(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		"Visit https://example.net/queue?a=1;b=3 for details.",
		"Visit <https://example.net/queue?a=1;b=3> for details.",
		"Visit [the docs](https://example.net/queue?a=1;b=3) for details.",
		"Reading &amp; writing use separate calls. &#38; works too.",
		"Pass `a;b` to the parser.\n\n~~~text\nSet A; set B.\n~~~",
		"- **Read this page** before running the command.",
		"---\ndescription: 'Ready; when needed.'\n---\n\nRead the queue.",
		"It is worth keeping the record.\n\nNoting the time helps reviewers.",
	} {
		if hits := scanDocsStyle([]byte(body)); len(hits) != 0 {
			t.Errorf("unexpected hits in %q: %v", body, hits)
		}
	}
}

func TestDocsStyleCeilingRejectsAnIncreaseInTheBudget(t *testing.T) {
	t.Parallel()
	s := newScratch(t)
	const page = "docs/queue.md"
	s.write(page, "Read the queue.")
	s.write(docsStyleFile, "")
	s.git("add", ".")
	s.git("commit", "-qm", "baseline")
	base := s.git("rev-parse", "HEAD")
	s.run(0, "--docs-style", "--base", base)

	s.write(page, "Read the queue — then create a cluster.")
	if got := s.run(1, "--docs-style", "--base", base); !strings.Contains(got, "em-dash has 1 hit(s), 0 allowed") {
		t.Fatalf("wrong planted failure: %s", got)
	}
	counts := s.run(0, "--docs-style", "--counts")
	s.write(docsStyleFile, counts+"\n")
	if got := s.run(1, "--docs-style", "--base", base); !strings.Contains(got, "em-dash ceiling rose from 0 to 1") {
		t.Fatalf("the added ceiling escaped the ratchet: %s", got)
	}
	s.write(page, "Read the queue before creating a cluster.")
	s.write(docsStyleFile, "")
	s.run(0, "--docs-style", "--base", base)
}
