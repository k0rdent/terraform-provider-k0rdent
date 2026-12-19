package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

// fakeIssues stands in for gh against a repository's issues, keeping each
// issue's author, whether it's open, its title and body, and how many
// pointer comments it has.
type fakeIssues struct {
	issues map[int]*fakeIssue
	calls  []string
}

type fakeIssue struct {
	author, title, body  string
	open                 bool
	pointers             int
	fullCommentPage      bool
	blankCommentResponse bool
	commentResponse      string
}

func flagValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func (f *fakeIssues) gh(args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if args[0] == "label" {
		return nil, nil
	}
	if args[0] == "api" {
		paginate := args[1] == "--paginate"
		path := args[1]
		if paginate {
			path = args[2]
		}
		return f.listIssuesOrComments(path, paginate)
	}
	n, err := strconv.Atoi(args[2])
	if err != nil && args[1] != "create" {
		return nil, err
	}
	switch args[0] + " " + args[1] {
	case "issue create":
		n = 7
		for k := range f.issues {
			n = max(n, k+1)
		}
		f.issues[n] = &fakeIssue{author: githubActionsUser, open: true, title: flagValue(args, "--title"), body: flagValue(args, "--body")}
		return fmt.Appendf(nil, "https://github.com/k0rdent/terraform-provider-k0rdent/issues/%d\n", n), nil
	case "issue view":
		return []byte(f.issues[n].title + "\n"), nil
	case "issue edit":
		f.issues[n].title, f.issues[n].body = flagValue(args, "--title"), flagValue(args, "--body")
	case "issue comment":
		if strings.Contains(flagValue(args, "--body"), "signing-key-rotation pointer") {
			f.issues[n].pointers++
		}
	case "issue close":
		f.issues[n].open = false
	}
	return nil, nil
}

func (f *fakeIssues) count(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// The rotation reminder keeps one issue of its own: it opens it, keeps it
// current without a notification a night, closes it once the key rotates,
// and never touches an issue someone else labeled.
func TestSigningKeyReminder(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(work, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	due1 := write("due1", "signing subkey\tABCD\t2027-10-23\t2028-10-22\n")
	due2 := write("due2", "parent\tEF01\t2031-10-23\t2036-10-20\nsigning subkey\tABCD\t2027-10-23\t2028-10-22\n")
	none := write("none", "")
	remindWith := func(f *fakeIssues, result, dueFile string) {
		t.Helper()
		var out bytes.Buffer
		if err := remind(dueFile, env{"GH_REPO": "k0rdent/terraform-provider-k0rdent", "RESULT": result, "RUN_URL": "https://example.invalid/run"}, f.gh, cliout.New(&out)); err != nil {
			t.Fatalf("the reminder failed: %v\n%s", err, out.String())
		}
	}
	fresh := func() *fakeIssues { return &fakeIssues{issues: map[int]*fakeIssue{}} }

	checkSigningReminderLifecycle(t, fresh(), remindWith, due1, due2, none)

	checkSigningReminderLeavesOtherAuthors(t, fresh(), remindWith, due1, none)

	checkDuplicateSigningReminders(t, fresh(), remindWith, due1, none)

	unreadable := fresh()
	unreadable.issues[7] = &fakeIssue{author: githubActionsUser, open: true}
	var out bytes.Buffer
	err := remind(work, env{"GH_REPO": "k0rdent/terraform-provider-k0rdent", "RESULT": "success", "RUN_URL": "https://example.invalid/run"}, unreadable.gh, cliout.New(&out))
	if err == nil {
		t.Fatal("an unreadable due file did not fail the reminder")
	}
	if unreadable.count("issue close") != 0 || !unreadable.issues[7].open {
		t.Fatalf("an unreadable due file closed the rotation issue: calls %q, open %t", unreadable.calls, unreadable.issues[7].open)
	}
}

func (f *fakeIssues) listIssuesOrComments(path string, paginate bool) ([]byte, error) {
	if strings.Contains(path, "/comments") {
		n, err := strconv.Atoi(strings.Split(strings.Split(path, "/issues/")[1], "/")[0])
		if err != nil {
			return nil, err
		}
		if f.issues[n].blankCommentResponse {
			return nil, nil
		}
		if f.issues[n].commentResponse != "" {
			return []byte(f.issues[n].commentResponse), nil
		}
		comments := make([]map[string]any, 0)
		for range f.issues[n].pointers {
			comments = append(comments, map[string]any{"body": "<!-- signing-key-rotation pointer -->", "user": map[string]string{"login": githubActionsUser}})
		}
		if f.issues[n].fullCommentPage {
			first := make([]map[string]any, 100)
			for i := range first {
				first[i] = map[string]any{"body": "a person's comment", "user": map[string]string{"login": "someone"}}
			}
			if !paginate {
				return json.Marshal(first)
			}
			firstPage, err := json.Marshal(first)
			if err != nil {
				return nil, err
			}
			secondPage, err := json.Marshal(comments)
			return append(firstPage, append([]byte("\n"), secondPage...)...), err
		}
		return json.Marshal(append(comments, map[string]any{"body": "a person's comment", "user": map[string]string{"login": "someone"}}))
	}
	var open []map[string]any
	for _, n := range slices.Sorted(maps.Keys(f.issues)) {
		if f.issues[n].open {
			open = append(open, map[string]any{"number": n, "user": map[string]string{"login": f.issues[n].author}})
		}
	}
	// A pull request carrying the label, which the endpoint returns too.
	open = append(open, map[string]any{"number": 99, "pull_request": map[string]string{"url": "x"}, "user": map[string]string{"login": githubActionsUser}})
	return json.Marshal(open)
}

func TestMissingCommentResponseStopsPosting(t *testing.T) {
	t.Parallel()
	f := &fakeIssues{issues: map[int]*fakeIssue{
		1: {author: githubActionsUser, open: true, pointers: 1, blankCommentResponse: true},
	}}
	err := pointToRotationIssue(f.gh, "k0rdent/test", []labeledIssue{{Number: 1}}, "7")
	if err == nil {
		t.Fatal("a blank comments response was accepted as an empty list")
	}
	if got := f.count("issue comment"); got != 0 {
		t.Fatalf("blank comments response led to %d pointer comments, want 0", got)
	}
}

func TestExplicitEmptyCommentPageIsAccepted(t *testing.T) {
	t.Parallel()
	f := &fakeIssues{issues: map[int]*fakeIssue{}}
	if err := pointToRotationIssue(f.gh, "k0rdent/test", nil, "7"); err != nil {
		t.Fatal(err)
	}
	f.issues[1] = &fakeIssue{author: githubActionsUser, open: true, commentResponse: "[]"}
	if err := pointToRotationIssue(f.gh, "k0rdent/test", []labeledIssue{{Number: 1}}, "7"); err != nil {
		t.Fatalf("an explicit empty comment array was refused: %v", err)
	}
}

func TestNullCommentPageIsRejected(t *testing.T) {
	t.Parallel()
	f := &fakeIssues{issues: map[int]*fakeIssue{
		1: {author: githubActionsUser, open: true, pointers: 1, commentResponse: "null"},
	}}
	err := pointToRotationIssue(f.gh, "k0rdent/test", []labeledIssue{{Number: 1}}, "7")
	if err == nil {
		t.Fatal("a null comments page was accepted as an empty array")
	}
	if got := f.count("issue comment"); got != 0 {
		t.Fatalf("a null comments page led to %d pointer comments, want 0", got)
	}
}

func checkSigningReminderLifecycle(t *testing.T, f *fakeIssues, remindWith func(*fakeIssues, string, string), due1, due2, none string) {
	t.Helper()
	const subkeyTitle = "Rotate the release signing subkey (due 2027-10-23)"
	const bothKeysTitle = "Rotate the release signing parent and subkey (due 2027-10-23)"
	remindWith(f, "failure", due1)
	f.requireIssueWrites(t, "first due key", issueWrites{create: 1})
	if got := f.issues[7].title; got != subkeyTitle {
		t.Fatalf("wrong issue title %q", got)
	}
	for _, needle := range []string{"ABCD", "rotate by 2027-10-23", "expires 2028-10-22", "the maintainers' runbook, kept with the key"} {
		if !strings.Contains(f.issues[7].body, needle) {
			t.Fatalf("the issue body doesn't say %s\n%s", needle, f.issues[7].body)
		}
	}
	if regexp.MustCompile(`@[A-Za-z0-9]`).MatchString(f.issues[7].body) {
		t.Fatal("the issue body mentions someone")
	}

	updated := issueWrites{create: 1, edit: 2, comment: 1}
	closed := issueWrites{create: 1, edit: 2, comment: 1, close: 1}
	for _, tc := range []struct {
		name, result, dueFile, title string
		writes                       issueWrites // cumulative across nightly runs
		open                         bool
	}{
		{"same key is due again", "success", due1, subkeyTitle, issueWrites{create: 1, edit: 1}, true},
		{"parent comes due too", "success", due2, bothKeysTitle, updated, true},
		{"failed check keeps the issue open", "failure", none, bothKeysTitle, updated, true},
		{"rotation closes the issue", "success", none, bothKeysTitle, closed, false},
		{"nothing due and nothing open", "success", none, bothKeysTitle, closed, false},
	} {
		remindWith(f, tc.result, tc.dueFile)
		f.requireIssueWrites(t, tc.name, tc.writes)
		if got := f.issues[7]; got.title != tc.title || got.open != tc.open {
			t.Fatalf("%s: issue title %q, open %t, want %q, %t", tc.name, got.title, got.open, tc.title, tc.open)
		}
	}
}

type issueWrites struct{ create, edit, comment, close int }

func (f *fakeIssues) requireIssueWrites(t *testing.T, name string, want issueWrites) {
	t.Helper()
	got := issueWrites{
		create:  f.count("issue create"),
		edit:    f.count("issue edit"),
		comment: f.count("issue comment"),
		close:   f.count("issue close"),
	}
	if got != want {
		t.Fatalf("%s: issue writes %+v, want %+v\n%q", name, got, want, f.calls)
	}
}

func checkSigningReminderLeavesOtherAuthors(t *testing.T, f *fakeIssues, remindWith func(*fakeIssues, string, string), due1, none string) {
	t.Helper()
	// Someone else put the label on an issue. It's never adopted, edited or
	// closed. The workflow opens its own and points there once.
	f.issues[3] = &fakeIssue{author: "someone", open: true, title: "theirs"}
	remindWith(f, "failure", due1)
	if f.count("issue create") != 1 {
		t.Fatal("a labeled issue someone else opened stopped the reminder opening its own")
	}
	if f.count("issue edit 3 ") != 0 || f.issues[3].pointers != 1 {
		t.Fatalf("someone else's issue was edited, or not pointed to the reminder: %q", f.calls)
	}
	remindWith(f, "success", due1)
	if f.count("issue edit 3 ") != 0 {
		t.Fatal("the reminder edited someone else's issue")
	}
	if f.issues[3].pointers != 1 {
		t.Fatalf("someone else's labeled issue was pointed to the reminder %d times, want once", f.issues[3].pointers)
	}
	remindWith(f, "success", none)
	if !f.issues[3].open || f.issues[7].open {
		t.Fatal("the reminder closed someone else's issue, or not its own")
	}

}

func checkDuplicateSigningReminders(t *testing.T, f *fakeIssues, remindWith func(*fakeIssues, string, string), due1, none string) {
	t.Helper()
	// Two of the workflow's own: the oldest is managed, the other pointed to
	// it once and otherwise left alone.
	f.issues[10] = &fakeIssue{author: githubActionsUser, open: true, title: "theirs"}
	f.issues[11] = &fakeIssue{author: githubActionsUser, open: true, title: "theirs", fullCommentPage: true}
	remindWith(f, "success", due1)
	if f.count("issue create") != 0 || f.count("issue edit 10 ") != 1 || f.count("issue edit 11 ") != 0 {
		t.Fatalf("the oldest reminder wasn't the one updated: %q", f.calls)
	}
	remindWith(f, "success", due1)
	if f.issues[11].pointers != 1 {
		t.Fatalf("the newer reminder was pointed %d times, want once", f.issues[11].pointers)
	}
	remindWith(f, "success", none)
	if !f.issues[11].open || f.issues[10].open {
		t.Fatal("the newer reminder was closed, or the managed one wasn't")
	}
}
