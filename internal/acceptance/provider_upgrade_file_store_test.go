package acceptance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func onlyUpgradeFileStoreError(output []byte, err error) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)
	return ok && exit.ExitCode() == 1 && realapi.OnlyFileStoreErrors(string(output))
}

// Give the storage walkthrough its own network and subnets. The previous
// release uses the prefix for the store ID too. A leftover from this directory
// must not collide with the next directory's resources.
func (up upgradeRun) walkthroughWithOwnNetwork(dir string) upgradeRun {
	if up.landscape != landscapeHardware || dir != "full-everything" {
		return up
	}
	vars := up.vars
	up.prefix += "-files"
	up.vars = func(name string) tfvars {
		f := vars(name)
		f.Values = maps.Clone(f.Values)
		f.Values["prefix"] = up.prefix
		return f
	}
	return up
}

func (up upgradeRun) checkWalkthroughFileStore(t *testing.T, dir string) (string, error) {
	t.Helper()
	f := up.vars(dir)
	region, hasRegion := f.Values["region"].(string)
	project, hasProject := f.Values["project"].(string)
	if !hasRegion || !hasProject {
		return "file store " + up.prefix + "-walkthrough", errors.New("the walkthrough has no scoped region and project")
	}
	binding := hardwareSweepList(os.Getenv(provider.EnvVar("ENDPOINT")))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	meta, err := sweepMeta(ctx)
	if err != nil {
		return "file store " + up.prefix + "-walkthrough", err
	}
	return realapi.CheckWalkthroughFileStoreFailure(ctx, meta.Client, binding, region, project, up.prefix, false)
}

func (up upgradeRun) reportWalkthroughFileStores(t *testing.T, stores []string) {
	t.Helper()
	detail := strings.Join(stores, ", ")
	binding := hardwareSweepList(os.Getenv(provider.EnvVar("ENDPOINT")))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	meta, err := sweepMeta(ctx)
	if err == nil {
		err = realapi.ConfirmWalkthroughServersGone(ctx, meta.Client, binding, up.prefix)
	}
	if err != nil {
		t.Errorf("%s after %s failed: %v", realapi.WalkthroughCleanupUnconfirmed, detail, err)
		return
	}
	fmt.Printf("%s%s\n", realapi.WalkthroughFileStoreFailure, detail)
}
