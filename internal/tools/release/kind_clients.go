package main

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindclients"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	kindTerraformCommand = "kind-terraform"
	kindProjectClients   = "REAL_API_PROJECT_CLIENTS"
	kindOrgClients       = "REAL_API_ORG_CLIENTS"
	kindClientID         = "K0RDENT_CLIENT_ID"
	// kindMainClientID keeps the project account's name after a command's own
	// settings replace K0RDENT_CLIENT_ID.
	kindMainClientID = "KIND_TERRAFORM_PROJECT_CLIENT_ID"
	// kindPipelineTests is how many pipeline tests run at once. A test that
	// pauses the API's shared worker still runs alone.
	kindPipelineTests = "8"
)

var kindShellSafePath = regexp.MustCompile(`^/[A-Za-z0-9_@+./-]+$`)

// shareKindClients puts a small script in front of each CLI. It gives every
// Terraform command the service account with the most tokens left, so the
// harness needs no fixed pause between commands. A stack without the extra
// accounts keeps its one account and the pauses.
func (d *hardwareReleaseDriver) shareKindClients(clis []string) error {
	if d.do[kindProjectClients] == "" || d.do[kindOrgClients] == "" {
		return nil
	}
	for _, name := range []string{kindProjectClients, kindOrgClients} {
		if _, err := kindclients.Parse(d.do[name]); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	shims := filepath.Join(d.directory, "cli")
	ledger := filepath.Join(shims, "accounts.json")
	if err = os.MkdirAll(shims, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(shims)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, cli := range clis {
		binary := d.binary(cli)
		for _, path := range []string{self, binary, ledger} {
			if !kindShellSafePath.MatchString(path) {
				return fmt.Errorf("%q isn't a path a shell script can hold as it is", path)
			}
		}
		engine, version, _ := strings.Cut(cli, "/")
		folder := engine + "_" + version
		if err := root.MkdirAll(folder, 0o700); err != nil {
			return err
		}
		script := fmt.Sprintf("#!/bin/sh\nexec %s %s %s %s \"$@\"\n", self, kindTerraformCommand, binary, ledger)
		if err := root.WriteFile(filepath.Join(folder, engine), []byte(script), 0o700); err != nil {
			return err
		}
	}
	d.cliDir = shims
	d.do[kindMainClientID] = d.do[kindClientID]
	for name, value := range map[string]string{
		"REAL_API_MINT_PACE": "0", "REAL_API_MINT_PAUSE": "0", "LIVE_MINT_PACE": "0", "UPGRADE_PACE": "0",
		"TESTACC_REAL_PARALLEL": kindPipelineTests,
		// The mock API settles in seconds. No check here measures the interval.
		provider.EnvVar("POLL_INTERVAL"): "1s",
	} {
		if d.do[name] == "" {
			d.do[name] = value
		}
	}
	return nil
}

// kindTerraform becomes the CLI at args[0], with the service account its
// command gets. args[1] is the ledger the run's commands share.
func kindTerraform(args []string, e env, stderr *cliout.Writer) int {
	if len(args) < 2 {
		stderr.Printf("usage: release %s CLI LEDGER [ARGUMENT...]\n", kindTerraformCommand)
		return 2
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	// The CLI gets the signals once its account is chosen.
	release := func() { signal.Stop(signals) }
	if err := chooseKindClient(signals, release, e, args[1], kindclients.Tokens(args[2:])); err != nil {
		stderr.Printf("choose a service account: %v\n", err)
		return 1
	}
	// The CLI needs its own account only.
	delete(e, kindProjectClients)
	delete(e, kindOrgClients)
	if err := becomeCommand(args[0], args[2:], e.List()); err != nil {
		stderr.Printf("run %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

// chooseKindClient also fails if a signal came before release stopped them.
func chooseKindClient(signals <-chan os.Signal, release func(), e env, ledger string, tokens int) error {
	err := useKindClient(signals, e, ledger, tokens)
	release()
	if err != nil {
		return err
	}
	select {
	case got := <-signals:
		return fmt.Errorf("stopped by signal: %v", got)
	default:
		return nil
	}
}

// useKindClient replaces the credential in e with one that has the same
// access, and waits for one until a signal comes. A command that brought its own
// credential keeps it.
func useKindClient(signals <-chan os.Signal, e env, ledger string, tokens int) error {
	pools := map[string]string{e[kindMainClientID]: kindProjectClients, e["REAL_API_ORG_CLIENT_ID"]: kindOrgClients}
	pool := pools[e[kindClientID]]
	if tokens == 0 || pool == "" || e[kindClientID] == "" || e[kindclients.Fixed] == "1" {
		return nil
	}
	clients, err := kindclients.Parse(e[pool])
	if err != nil {
		return err
	}
	for {
		client, wait, err := takeKindClient(ledger, clients, tokens)
		if err != nil {
			return err
		}
		if wait == 0 {
			e[kindClientID], e["K0RDENT_CLIENT_SECRET"] = client.ID, client.Secret
			return nil
		}
		select {
		case got := <-signals:
			return fmt.Errorf("stopped by signal: %v", got)
		case <-time.After(wait):
		}
	}
}
