// Package kindclients shares a local kind stack's service accounts between the
// Terraform commands of a release run. The API gives each account ten tokens a
// minute, so a run with one account waits for most of its time.
package kindclients

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// Fixed set to 1 keeps the command's own account.
	Fixed = "KIND_TERRAFORM_FIXED_CLIENT"
	// window is the API's minute, and a second for the two clocks.
	window = 61 * time.Second
	// limit is one under the API's ten.
	limit = 9
)

// Client is one service account.
type Client struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

// Parse reads the list that make real-api-stack writes.
func Parse(raw string) ([]Client, error) {
	var clients []Client
	if err := json.Unmarshal([]byte(raw), &clients); err != nil {
		// The decoder's error can quote the list, which holds secrets.
		return nil, errors.New("the service account list isn't valid JSON")
	}
	if len(clients) == 0 || slices.ContainsFunc(clients, func(c Client) bool { return c.ID == "" || c.Secret == "" }) {
		return nil, errors.New("the service account list has an empty entry or none")
	}
	return clients, nil
}

// Tokens is how many tokens a Terraform command may take. Terraform configures
// the provider once to plan and again to apply, and a saved plan is only
// applied.
func Tokens(args []string) int {
	var words []string
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			words = append(words, arg)
		}
	}
	if len(words) == 0 {
		return 0
	}
	switch words[0] {
	case "plan", "query", "test":
		return 1
	case "apply":
		if len(words) > 1 {
			return 1
		}
		return 2
	case "destroy", "import", "refresh":
		return 2
	}
	return 0
}

// Ledger is when each account was given to a command, oldest first.
type Ledger map[string][]time.Time

// Take gives the command the account with the most tokens left this minute. If
// none has enough, it returns how long until one might.
func (l Ledger) Take(clients []Client, tokens int, now time.Time) (Client, time.Duration, error) {
	if tokens > limit || len(clients) == 0 {
		return Client{}, 0, fmt.Errorf("no account can give %d tokens in a minute", tokens)
	}
	best, wait := 0, window
	for i, c := range clients {
		l[c.ID] = slices.DeleteFunc(l[c.ID], func(at time.Time) bool { return now.Sub(at) >= window })
		if len(l[c.ID]) < len(l[clients[best].ID]) {
			best = i
		}
	}
	for _, c := range clients {
		if used := l[c.ID]; len(used)+tokens > limit {
			wait = min(wait, used[len(used)+tokens-limit-1].Add(window).Sub(now))
		}
	}
	chosen := clients[best]
	if len(l[chosen.ID])+tokens > limit {
		return Client{}, wait, nil
	}
	for range tokens {
		l[chosen.ID] = append(l[chosen.ID], now)
	}
	return chosen, 0, nil
}
