package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
)

func TestGitHubRESTFollowsPagesAndClosesIssueOnce(t *testing.T) {
	var state atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer env-token" {
			t.Error("REST request lost the release token")
		}
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/test/fixture/issues":
			body = []int{1}
			if r.URL.Query().Get("page") == "2" {
				body = []int{2}
			} else {
				w.Header().Set("Link", "<https://"+r.Host+r.URL.Path+"?page=2>; rel=\"next\"")
			}
		case "GET /repos/test/fixture/issues/1":
			name := "open"
			if state.Load() == 2 {
				name = "closed"
			}
			body = map[string]string{"state": name}
		case "POST /repos/test/fixture/issues/1/comments":
			if !state.CompareAndSwap(0, 1) {
				t.Error("posted a duplicate comment or commented after closing")
			}
			body = map[string]int{"id": 101}
		case "PATCH /repos/test/fixture/issues/1":
			var update map[string]string
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil || update["state"] != "closed" {
				t.Errorf("invalid close request %v, %v", update, err)
			}
			if !state.CompareAndSwap(1, 2) {
				t.Error("the close ran before the comment or ran twice")
			}
			body = map[string]string{"state": "closed"}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	base, err := url.Parse(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	e := env{"GH_TOKEN": "env-token", "GITHUB_TOKEN": "lower-priority-token"}
	api := githubREST{base: *base, client: server.Client(), repo: "test/fixture",
		token: func() string { return githubToken(e, publicGitHub) }}
	raw, err := api.query("api", "--paginate", "repos/test/fixture/issues")
	var items []int
	if err != nil {
		t.Fatal(err)
	}
	if err := decodePages(raw, &items); err != nil || !slices.Equal(items, []int{1, 2}) {
		t.Fatalf("paginated response = %v, %v", items, err)
	}
	for range 2 {
		if _, err := api.query("issue", "close", "1", "--comment", "Rotated"); err != nil {
			t.Fatal(err)
		}
	}
	if state.Load() != 2 {
		t.Fatal("the rotation issue was not closed")
	}
}
