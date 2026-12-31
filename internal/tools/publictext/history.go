package main

import (
	"bytes"
	"os/exec"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/publictext"
)

type historyCommit struct{ id string }
type historyBlob struct{ path, id string }

func newHistoryCommit(id string) (historyCommit, error) {
	id, err := execpath.GitObjectID(id)
	return historyCommit{id}, err
}

func (c historyCommit) label() string { return "commit " + c.id[:12] }

func (c historyCommit) blobs() ([]historyBlob, error) {
	// Include the merge's resulting changes even when a side parent is outside the range.
	cmd := exec.Command("git", "diff-tree", "-r", "-z", "--raw", "--root", "--no-commit-id", "--no-renames", "--no-ext-diff", "-m", "--first-parent", "--stdin")
	cmd.Stdin = strings.NewReader(c.id + "\n")
	raw, err := gitOutput(cmd)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	parts := strings.Split(string(raw), "\x00")
	if len(parts)%2 != 1 || parts[len(parts)-1] != "" {
		return nil, cantRun("invalid Git file changes for %s", c.label())
	}
	return c.parseBlobs(parts[:len(parts)-1])
}

func (c historyCommit) parseBlobs(parts []string) ([]historyBlob, error) {
	var blobs []historyBlob
	for i := 0; i < len(parts); i += 2 {
		fields := strings.Fields(parts[i])
		if len(fields) != 5 || parts[i+1] == "" {
			return nil, cantRun("invalid Git file change for %s", c.label())
		}
		switch fields[1] {
		case "100644", "100755", "120000":
			id, err := execpath.GitObjectID(fields[3])
			if err != nil {
				return nil, err
			}
			blobs = append(blobs, historyBlob{parts[i+1], id})
		}
	}
	return blobs, nil
}

func (rep *report) scanHistory(r publictext.Rules, commits []historyCommit) error {
	seen := make(map[historyBlob]bool)
	for _, commit := range commits {
		blobs, err := commit.blobs()
		if err != nil {
			return err
		}
		for _, blob := range blobs {
			if seen[blob] {
				continue
			}
			if err := rep.scanHistoryBlob(r, commit, blob); err != nil {
				return err
			}
			seen[blob] = true
		}
	}
	return nil
}

func (rep *report) scanHistoryBlob(r publictext.Rules, commit historyCommit, blob historyBlob) error {
	cmd := exec.Command("git", "cat-file", "--batch=%(objecttype)")
	cmd.Stdin = strings.NewReader(blob.id + "\n")
	data, err := gitOutput(cmd)
	if err != nil {
		return err
	}
	data, isBlob := bytes.CutPrefix(data, []byte("blob\n"))
	data, complete := bytes.CutSuffix(data, []byte("\n"))
	if !isBlob || !complete {
		return cantRun("cannot read Git blob %s for %s %s", blob.id, commit.label(), blob.path)
	}
	label := commit.label() + " " + blob.path
	r.Scan(blob.path, string(data), r.Deny, true, func(name, pattern string, line int, token string) {
		rep.add(name, pattern, hit{label, line, token})
	})
	return nil
}
