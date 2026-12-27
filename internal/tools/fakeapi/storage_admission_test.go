package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// What a list of file stores admits in its query: `state`, `shareType` and
// `consumer` each narrow it, a value one of them cannot match is refused, and
// what is left is answered newest first.

// storesNewestThird holds three stores made in an order their ids don't sort
// in: `b` and then `c`, both read until they are active, and then `a`, which
// is still creating.
func storesNewestThird(t *testing.T) *state {
	t.Helper()
	s := newState()
	for _, store := range [][2]string{
		{"b", `"shareType":"general","capacityGiB":10,"consumers":[{"ref":"10.0.0.1"}]`},
		{"c", `"shareType":"high-speed","capacityGiB":10,"consumers":[{"ref":"10.0.0.1"},{"ref":"10.0.0.2"}]`},
	} {
		if code, made := in(t, s.createFileStore, http.MethodPost, "r", "p", nil, `{"id":"`+store[0]+`",`+store[1]+`}`); code != http.StatusCreated {
			t.Fatalf("create: %d %v", code, made)
		}
		for range settleAfter + 1 {
			call(t, s.getFileStore, http.MethodGet, store[0], "")
		}
	}
	if code, made := in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
		`{"id":"a","shareType":"general","capacityGiB":10}`); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, made)
	}
	return s
}

// listStores asks for the whole list in one page, narrowed by query.
func listStores(t *testing.T, s *state, query string) (int, map[string]any) {
	t.Helper()
	return in(t, func(w http.ResponseWriter, r *http.Request) {
		r.URL.RawQuery = "pageSize=200&" + query
		s.listFileStores(w, r)
	}, http.MethodGet, "r", "p", nil, "")
}

// listedStores is the ids a narrowed list answers, in its order.
func listedStores(t *testing.T, s *state, query string) string {
	t.Helper()
	code, out := listStores(t, s, query)
	if code != http.StatusOK {
		t.Fatalf("list %q: %d %v", query, code, out)
	}
	var ids []string
	for _, row := range listOf(t, out["fileStores"]) {
		ids = append(ids, fmt.Sprint(object(t, row)["id"]))
	}
	return strings.Join(ids, " ")
}

func TestAStoreListIsNewestFirst(t *testing.T) {
	if got := listedStores(t, storesNewestThird(t), ""); got != "a c b" {
		t.Errorf("the list answered %q, want the newest first, a c b", got)
	}
}

// A filter keeps the stores it matches, filters sent together each narrow
// what the others left, and a parameter sent empty narrows nothing.
func TestAStoreListKeepsWhatEveryFilterMatches(t *testing.T) {
	s := storesNewestThird(t)
	for query, want := range map[string]string{
		"state=active":       "c b",
		"state=deleting":     "",
		"shareType=general":  "a b",
		"consumer=10.0.0.1":  "c b",
		"consumer=10.0.0.2":  "c",
		"consumer=10.0.0.99": "",
		"state=active&shareType=general&consumer=10.0.0.1": "b",
		"state=creating&consumer=10.0.0.1":                 "",
		"state=&shareType=&consumer=":                      "a c b",
	} {
		if got := listedStores(t, s, query); got != want {
			t.Errorf("%s answered %q, want %q", query, got, want)
		}
	}
}

// A value a filter cannot match is a 422 that says which, never an empty
// page, and a query wrong in two filters is told the state first.
func TestAStoreListRefusesAFilterValueItCannotMatch(t *testing.T) {
	s := storesNewestThird(t)
	for query, want := range map[string]string{
		"state=bogus":                "state must be creating, active, deleting or failed, got bogus",
		"state=quiescing":            "state must be creating, active, deleting or failed, got quiescing",
		"shareType=nope":             "no share type named nope in this region",
		"shareType=nope&state=bogus": "state must be creating, active, deleting or failed, got bogus",
	} {
		code, out := listStores(t, s, query)
		if code != http.StatusUnprocessableEntity || detailReason(out) != "INVALID_ARGUMENT" || errorMessage(out) != want {
			t.Errorf("%s answered %d %v, want 422 INVALID_ARGUMENT %q", query, code, out, want)
		}
	}
}
