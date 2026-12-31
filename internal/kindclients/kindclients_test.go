package kindclients

import (
	"strings"
	"testing"
	"time"
)

func TestTakeKeepsEveryAccountUnderTheLimit(t *testing.T) {
	t.Parallel()
	clients := []Client{{"a", "1"}, {"b", "2"}, {"c", "3"}}
	ledger, start := Ledger{}, time.Unix(1000, 0)
	given := map[string][]time.Time{}
	now := start
	for range 60 {
		c, wait, err := ledger.Take(clients, 2, now)
		if err != nil {
			t.Fatal(err)
		}
		if wait > 0 {
			now = now.Add(wait)
			continue
		}
		given[c.ID] = append(given[c.ID], now, now)
		now = now.Add(time.Second)
	}
	if len(given) != len(clients) {
		t.Fatalf("%d of %d accounts got a command", len(given), len(clients))
	}
	for id, times := range given {
		for i, at := range times {
			n := 0
			for _, other := range times[i:] {
				if other.Sub(at) < time.Minute {
					n++
				}
			}
			if n > 10 {
				t.Errorf("%s took %d tokens in a minute, and the API gives ten", id, n)
			}
		}
	}
}

func TestTakeWaitsOnlyUntilATokenIsFree(t *testing.T) {
	t.Parallel()
	ledger, start := Ledger{}, time.Unix(1000, 0)
	one := []Client{{"a", "1"}}
	for i := range 4 {
		if _, wait, err := ledger.Take(one, 2, start.Add(time.Duration(i)*time.Second)); err != nil || wait != 0 {
			t.Fatalf("command %d waits %s: %v", i, wait, err)
		}
	}
	_, wait, err := ledger.Take(one, 2, start.Add(4*time.Second))
	if err != nil || wait != window-4*time.Second {
		t.Fatalf("the fifth command waits %s, %v, want %s", wait, err, window-4*time.Second)
	}
	c, again, err := ledger.Take(one, 2, start.Add(4*time.Second+wait))
	if err != nil || again != 0 || c.ID != "a" {
		t.Fatalf("after its wait the command got %q and waits %s: %v", c.ID, again, err)
	}
}

func TestTokensCountsWhatACommandConfigures(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]int{
		"plan -input=false -out=a.tfplan": 1, "apply -input=false a.tfplan": 1, "apply -auto-approve": 2,
		"destroy -auto-approve": 2, "-chdir=dir plan": 1, "import address id": 2, "version": 0, "show -json a.tfplan": 0, "": 0,
	} {
		if got := Tokens(strings.Fields(command)); got != want {
			t.Errorf("%q takes %d tokens, want %d", command, got, want)
		}
	}
}

func TestParseNeverShowsTheList(t *testing.T) {
	t.Parallel()
	if got, err := Parse(`[{"id":"a","secret":"s"}]`); err != nil || len(got) != 1 || got[0].Secret != "s" {
		t.Fatalf("parsed %d accounts: %v", len(got), err)
	}
	for _, raw := range []string{"", "[]", `[{"id":"hidden","secret":""}]`, `hidden`} {
		if _, err := Parse(raw); err == nil || strings.Contains(err.Error(), "hidden") {
			t.Errorf("Parse returned %v, want an error without the input", err)
		}
	}
}
