package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const publicGitHub = "github.com"

var githubHost = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*(?::[0-9]+)?$`)

func githubQueries(e env) gh {
	host := strings.ToLower(cmp.Or(e["GH_HOST"], publicGitHub))
	if !githubHost.MatchString(host) {
		return func(...string) ([]byte, error) { return nil, errors.New("invalid GH_HOST") }
	}
	base := url.URL{Scheme: "https", Host: host, Path: "/api/v3/"}
	if host == publicGitHub || strings.HasSuffix(host, ".ghe.com") {
		base.Host, base.Path = "api."+host, "/"
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second,
		},
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !sameGitHubOrigin(req.URL, base) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	api := githubREST{
		base: base, client: client, repo: e["GH_REPO"],
		token: func() string { return githubToken(e, host) },
	}
	return api.query
}

func githubToken(e env, host string) string {
	var token string
	if host == publicGitHub || strings.HasSuffix(host, ".ghe.com") {
		token = cmp.Or(e["GH_TOKEN"], e["GITHUB_TOKEN"])
	} else {
		token = cmp.Or(e["GH_ENTERPRISE_TOKEN"], e["GITHUB_ENTERPRISE_TOKEN"])
	}
	if token != "" {
		return token
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// The CLI resolves the active account, including secure storage and token refresh.
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	cmd.Env = append(e.List(), "GH_HOST="+host)
	raw, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

type githubREST struct {
	base   url.URL
	client *http.Client
	repo   string
	token  func() string
}

func (g githubREST) query(args ...string) ([]byte, error) {
	switch args[0] {
	case "api":
		return g.read(args[1:])
	case "label":
		raw, _, err := g.request(http.MethodPost, g.repoPath("labels"), map[string]string{
			"name": args[2], "color": args[4], "description": args[6],
		})
		return raw, err
	case "issue":
		return g.issue(args[1:])
	}
	return nil, fmt.Errorf("unsupported GitHub operation %q", args[0])
}

func (g githubREST) read(args []string) ([]byte, error) {
	if args[0] == "--paginate" {
		return g.pages(g.endpoint(args[1]))
	}
	raw, _, err := g.request(http.MethodGet, g.endpoint(args[0]), nil)
	if err != nil || len(args) == 1 {
		return raw, err
	}
	var result struct {
		Commit struct {
			Verification struct {
				Verified bool   `json:"verified"`
				Reason   string `json:"reason"`
			} `json:"verification"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	v := result.Commit.Verification
	if v.Reason == "" {
		return nil, errors.New("GitHub did not return a commit verification result")
	}
	return fmt.Appendf(nil, "%t %s\n", v.Verified, v.Reason), nil
}

func (g githubREST) issue(args []string) ([]byte, error) {
	if args[0] == "create" {
		raw, _, err := g.request(http.MethodPost, g.repoPath("issues"), map[string]any{
			"title": args[2], "labels": []string{args[4]}, "body": args[6],
		})
		return githubText(raw, err, "html_url")
	}
	path := "issues/" + url.PathEscape(args[1])
	switch args[0] {
	case "view":
		raw, _, err := g.request(http.MethodGet, g.repoPath(path), nil)
		return githubText(raw, err, "title")
	case "edit":
		raw, _, err := g.request(http.MethodPatch, g.repoPath(path), map[string]string{"title": args[3], "body": args[5]})
		return raw, err
	case "close":
		// The CLI leaves already closed issues alone and posts the comment before closing.
		raw, _, err := g.request(http.MethodGet, g.repoPath(path), nil)
		state, err := githubText(raw, err, "state")
		if err != nil || strings.TrimSpace(string(state)) == "closed" {
			return nil, err
		}
		if _, _, commentErr := g.request(http.MethodPost, g.repoPath(path+"/comments"), map[string]string{"body": args[3]}); commentErr != nil {
			return nil, commentErr
		}
		raw, _, err = g.request(http.MethodPatch, g.repoPath(path), map[string]string{"state": "closed"})
		return raw, err
	case "comment":
		raw, _, err := g.request(http.MethodPost, g.repoPath(path+"/comments"), map[string]string{"body": args[3]})
		return raw, err
	}
	return nil, fmt.Errorf("unsupported GitHub issue operation %q", args[0])
}

func githubText(raw []byte, err error, field string) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	var text string
	if err := json.Unmarshal(result[field], &text); err != nil {
		return nil, fmt.Errorf("read GitHub %s: %w", field, err)
	}
	return []byte(text + "\n"), nil
}

func (g githubREST) endpoint(path string) string {
	return g.base.String() + path
}

func (g githubREST) repoPath(path string) string {
	owner, name, ok := strings.Cut(g.repo, "/")
	if !ok {
		return ""
	}
	return g.endpoint("repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/" + path)
}
