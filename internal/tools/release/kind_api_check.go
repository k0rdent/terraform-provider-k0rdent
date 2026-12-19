package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const kindFixtureWalkthrough = "walkthrough"

func runKindAPICheck(ctx context.Context, e env, out io.Writer) error {
	version, err := realapi.WantAPIVersion(".")
	if err != nil {
		return err
	}
	e["K0RDENT_API_VERSION"] = version
	if !provider.EmptyPoolScaleAffected(version) || e["REAL_API_FAKE_RESERVED_CLUSTER_TYPES"] != "" {
		cmd := exec.Command("go", "run", "./internal/tools/realapi", "run")
		if pinErr := execpath.Pin(cmd); pinErr != nil {
			return pinErr
		}
		cmd.Env = e.List()
		cmd.Stdout, cmd.Stderr = out, out
		return runHardwareProcess(ctx, cmd, hardwareInterruptGrace)
	}

	// The live check must grow a nonempty worker pool on these versions.
	// Both its initial worker and the added worker need reservation capacity.
	cli := e["TF_BIN"]
	if cli == "" {
		cli = "terraform"
		if _, lookupErr := exec.LookPath(cli); lookupErr != nil {
			cli = "tofu"
		}
	}
	dir, err := os.MkdirTemp("", "kind-api-check-")
	if err != nil {
		return err
	}
	manifest := filepath.Join(dir, "manifest.json")
	err = runKindPipelineFixtureCommand(ctx, []string{kindFixtureWalkthrough, manifest, cli}, e, out)
	if err != nil {
		if _, statErr := os.Stat(manifest); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("kind walkthrough failed. Fixture manifest for cleanup is at %s: %w", manifest, err)
		}
	}
	return errors.Join(err, os.RemoveAll(dir))
}
