//go:build unix && !aix && !solaris

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindclients"
)

func kindClientsFixture() env {
	return env{
		kindClientID: "project", "K0RDENT_CLIENT_SECRET": "p", kindMainClientID: "project",
		"REAL_API_ORG_CLIENT_ID": "organization", "REAL_API_ORG_CLIENT_SECRET": "o",
		kindProjectClients: `[{"id":"project-1","secret":"p1"},{"id":"project-2","secret":"p2"},{"id":"project-3","secret":"p3"}]`,
		kindOrgClients:     `[{"id":"organization-1","secret":"o1"},{"id":"organization-2","secret":"o2"}]`,
	}
}

func TestKindCommandsShareAccountsWithTheSameAccess(t *testing.T) {
	t.Parallel()
	ledger := filepath.Join(t.TempDir(), "accounts.json")
	var mu sync.Mutex
	used := map[string]int{}
	var commands sync.WaitGroup
	for range 12 {
		commands.Go(func() {
			e := kindClientsFixture()
			if err := useKindClient(nil, e, ledger, kindclients.Tokens([]string{"apply"})); err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			used[e[kindClientID]+"/"+e["K0RDENT_CLIENT_SECRET"]]++
		})
	}
	commands.Wait()
	if used["project-1/p1"] != 4 || used["project-2/p2"] != 4 || used["project-3/p3"] != 4 {
		t.Errorf("12 commands at once used %v, want 4 on each project account", used)
	}

	for _, tc := range []struct {
		name, command, want string
		change              func(env)
	}{
		{"the organization's credential", "plan", "organization-1", func(e env) { e[kindClientID], e["K0RDENT_CLIENT_SECRET"] = "organization", "o" }},
		{"a command's own credential", "plan", "someone", func(e env) { e[kindClientID] = "someone" }},
		{"a command that takes no token", "output", "project", func(env) {}},
		{"a fixed account", "plan", "project", func(e env) { e[kindclients.Fixed] = "1" }},
		{"no credential", "plan", "", func(e env) { delete(e, kindClientID); delete(e, kindMainClientID) }},
	} {
		e := kindClientsFixture()
		tc.change(e)
		if err := useKindClient(nil, e, ledger, kindclients.Tokens([]string{tc.command})); err != nil {
			t.Fatal(err)
		}
		if got := e[kindClientID]; got != tc.want {
			t.Errorf("%s: the command got %q, want %q", tc.name, got, tc.want)
		}
	}
	raw, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{`"p1"`, `"o1"`} {
		if strings.Contains(string(raw), secret) {
			t.Error("the ledger holds a secret")
		}
	}
}

func TestAStoppedKindCommandDoesNotWaitForAnAccount(t *testing.T) {
	t.Parallel()
	e, used := kindClientsFixture(), kindclients.Ledger{}
	clients, err := kindclients.Parse(e[kindProjectClients])
	if err != nil {
		t.Fatal(err)
	}
	for wait := time.Duration(0); wait == 0; {
		if _, wait, err = used.Take(clients, 1, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(used)
	if err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(t.TempDir(), "accounts.json")
	if err = os.WriteFile(ledger, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM
	if err = useKindClient(signals, e, ledger, 1); err == nil || e[kindClientID] != "project" {
		t.Errorf("a stopped command returned %v with account %q, want it to stop with its own", err, e[kindClientID])
	}
}

func TestASignalWhileTheAccountIsChosenStopsTheKindCommand(t *testing.T) {
	t.Parallel()
	ledger := filepath.Join(t.TempDir(), "accounts.json")
	signals := make(chan os.Signal, 1)
	if err := chooseKindClient(signals, func() {}, kindClientsFixture(), ledger, 1); err != nil {
		t.Fatal(err)
	}
	late := func() { signals <- syscall.SIGTERM }
	if err := chooseKindClient(signals, late, kindClientsFixture(), ledger, 1); err == nil {
		t.Error("the command went on after a signal")
	}
}

func TestShareKindClientsReplacesTheFixedPauses(t *testing.T) {
	t.Parallel()
	const cli = "terraform/1.16.7"
	paced := env{kindClientID: "project"}
	d := hardwareReleaseDriver{do: paced, directory: t.TempDir(), cliDir: "/clis"}
	if err := d.shareKindClients([]string{cli}); err != nil || d.cliDir != "/clis" || len(paced) != 1 {
		t.Fatalf("a stack with one account changed the run: %v, %v", paced, err)
	}

	e := kindClientsFixture()
	delete(e, kindMainClientID)
	e["LIVE_MINT_PACE"] = "3"
	d = hardwareReleaseDriver{do: e, directory: t.TempDir(), cliDir: "/clis"}
	if err := d.shareKindClients([]string{cli}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"REAL_API_MINT_PACE": "0", "REAL_API_MINT_PAUSE": "0", "UPGRADE_PACE": "0", "LIVE_MINT_PACE": "3",
		"K0RDENT_POLL_INTERVAL": "1s", kindMainClientID: "project",
	} {
		if e[name] != want {
			t.Errorf("%s = %q, want %q", name, e[name], want)
		}
	}
	script, err := os.ReadFile(d.binary(cli))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "exec ") || !strings.Contains(string(script), " "+kindTerraformCommand+" /clis/terraform_1.16.7/terraform ") {
		t.Errorf("the script doesn't become the pinned CLI:\n%s", script)
	}

	e[kindOrgClients] = "secret-text"
	if err := d.shareKindClients([]string{cli}); err == nil || strings.Contains(err.Error(), "secret-text") {
		t.Errorf("a broken account list returned %v, want an error without its text", err)
	}
}
