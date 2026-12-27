package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const (
	ghBodyFlag        = "--body"
	githubActionsUser = "github-actions[bot]"
)

type labeledIssue struct {
	Number      int             `json:"number"`
	PullRequest json.RawMessage `json:"pull_request"`
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
}

type issueComment struct {
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

func remind(dueFile string, e env, gh gh, stdout *cliout.Writer) error {
	issues, err := rotationIssues(e["GH_REPO"], gh)
	if err != nil {
		return err
	}
	number := managedRotationIssue(issues)
	due, err := readDue(dueFile)
	if err != nil {
		return err
	}
	if len(due) == 0 {
		if e["RESULT"] == "success" && number != "" {
			_, closeErr := gh("issue", "close", number, "--comment", "Rotated: the signing key check finds nothing due. "+e["RUN_URL"])
			return closeErr
		}
		return nil
	}

	title, body := rotationIssue(due, e["RUN_URL"])

	number, err = updateRotationIssue(gh, e["RUN_URL"], number, title, body, stdout)
	if err != nil {
		return err
	}
	return pointToRotationIssue(gh, e["GH_REPO"], issues, number)
}

const rotationLabel = "signing-key-rotation"

func rotationIssues(repo string, gh gh) ([]labeledIssue, error) {
	// The issues endpoint also returns pull requests, which this scan omits.
	out, err := gh("api", "repos/"+repo+"/issues?state=open&labels="+rotationLabel+"&sort=created&direction=asc&per_page=100")
	if err != nil {
		return nil, err
	}
	var issues []labeledIssue
	if err := json.Unmarshal(out, &issues); err != nil {
		return nil, fmt.Errorf("reading the labeled issues: %w", err)
	}
	issues = slices.DeleteFunc(issues, func(i labeledIssue) bool {
		return len(i.PullRequest) > 0 && string(i.PullRequest) != "null"
	})

	return issues, nil
}

func managedRotationIssue(issues []labeledIssue) string {
	for _, issue := range issues {
		if issue.User.Login == githubActionsUser {
			return strconv.Itoa(issue.Number)
		}
	}
	return ""
}

func updateRotationIssue(gh gh, runURL, number, title, body string, stdout *cliout.Writer) (string, error) {
	if number == "" {
		if _, err := gh("label", "create", rotationLabel, "--color", "FBCA04", "--description", "The release signing key is due to rotate"); err != nil {
			stdout.Printf("label %s not created, as it exists already or: %v\n", rotationLabel, err)
		}
		url, err := gh("issue", "create", "--title", title, "--label", rotationLabel, ghBodyFlag, body)
		if err != nil {
			return "", err
		}
		stdout.Println(strings.TrimSpace(string(url)))
		number = filepath.Base(strings.TrimSpace(string(url)))
	} else {
		before, err := gh("issue", "view", number, "--json", "title", "--jq", ".title")
		if err != nil {
			return "", err
		}
		if _, err := gh("issue", "edit", number, "--title", title, ghBodyFlag, body); err != nil {
			return "", err
		}
		if strings.TrimSpace(string(before)) != title {
			if _, err := gh("issue", "comment", number, ghBodyFlag, "Now due: "+title+". "+runURL); err != nil {
				return "", err
			}
		}
	}

	return number, nil
}

func pointToRotationIssue(gh gh, repo string, issues []labeledIssue, number string) error {
	const pointer = "<!-- signing-key-rotation pointer -->"
	for _, i := range issues {
		other := strconv.Itoa(i.Number)
		if other == number {
			continue
		}
		out, err := gh("api", "--paginate", "repos/"+repo+"/issues/"+other+"/comments?per_page=100")
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(out)) == "" {
			return fmt.Errorf("reading #%s's comments: empty response", other)
		}
		var comments []issueComment
		if err := decodePages(out, &comments); err != nil {
			return fmt.Errorf("reading #%s's comments: %w", other, err)
		}
		if slices.ContainsFunc(comments, func(c issueComment) bool {
			return c.User.Login == githubActionsUser && strings.Contains(c.Body, pointer)
		}) {
			continue
		}
		if _, err := gh("issue", "comment", other, ghBodyFlag, "The signing key rotation is tracked in #"+number+", which the nightly keeps up to date. This issue isn't changed by it. "+pointer); err != nil {
			return err
		}
	}
	return nil
}

func readDue(dueFile string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Clean(dueFile))
	if err != nil {
		return nil, fmt.Errorf("read the signing key due file: %w", err)
	}
	var due []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) != "" {
			due = append(due, line)
		}
	}
	return due, nil
}

func rotationIssue(due []string, runURL string) (title, body string) {
	var b strings.Builder
	var kinds, dates []string
	b.WriteString("The release signing key is due to rotate.\n\n")
	for _, line := range due {
		f := append(strings.Split(line, "\t"), "", "", "", "")
		kind := f[0]
		if kind == "signing subkey" {
			kind = "subkey"
		}
		kinds = append(kinds, kind)
		dates = append(dates, f[2])
		fmt.Fprintf(&b, "- **%s** `%s`: rotate by %s, expires %s\n", f[0], f[1], f[2], f[3])
	}
	slices.Sort(kinds)
	slices.Sort(dates)
	title = fmt.Sprintf("Rotate the release signing %s (due %s)", strings.Join(slices.Compact(kinds), " and "), dates[0])
	b.WriteString("\nHow to rotate: the maintainers' runbook, kept with the key. After rotating, commit the new public key to `docs/signing-key.asc` and run **Check release signing**, as [docs/release-signing.md](docs/release-signing.md) says.\n")
	b.WriteString("\nThis issue closes itself once the nightly's signing key check finds nothing due.")
	if runURL != "" {
		b.WriteString(" Latest run: " + runURL)
	}
	return title, b.String()
}
