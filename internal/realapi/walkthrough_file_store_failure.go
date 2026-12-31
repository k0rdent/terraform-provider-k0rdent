package realapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

const (
	// WalkthroughServerReceipts enables the case's scoped server receipts.
	WalkthroughServerReceipts = "HARDWARE_WALKTHROUGH_SERVER_RECEIPTS"

	WalkthroughFileStoreFailure   = "Walkthrough file store failure after confirmed server holder removal: "
	WalkthroughCleanupUnconfirmed = "walkthrough cleanup may still leave server holders"
)

var (
	fileStoreAddress   = regexp.MustCompile(`^k0rdent_file_store\.this(?:\[0\])?$`)
	diagnosticAddress  = regexp.MustCompile(`(?m)^ +with ([^,]+),\r?$`)
	fileStoreOperation = regexp.MustCompile(`creat|delet|provision|detach|destroy|\bready\b`)
)

// OnlyFileStoreErrors accepts only file store lifecycle diagnostics. Terraform
// can omit the resource address from destroy errors, so match those summaries
// exactly. Callers use this only for apply and destroy exits.
func OnlyFileStoreErrors(log string) bool {
	_, diagnostics, ok := strings.Cut("\n"+log, "\nError: ")
	if !ok {
		return false
	}
	for _, diagnostic := range strings.Split(diagnostics, "\nError: ") {
		diagnostic, _, _ = strings.Cut(diagnostic, "\nWarning: ")
		title, _, _ := strings.Cut(diagnostic, "\n")
		title = strings.ToLower(strings.TrimSpace(title))
		if address := diagnosticAddress.FindStringSubmatch(diagnostic); address != nil {
			if fileStoreAddress.MatchString(address[1]) && strings.Contains(title, "file store") && fileStoreOperation.MatchString(title) {
				continue
			}
			return false
		}
		switch title {
		case "could not create the file store", "could not delete the file store", "the file store could not be deleted",
			"the file store did not finish deleting", "the file store's consumers did not finish detaching before the delete":
		default:
			return false
		}
	}
	return true
}

// ConfirmWalkthroughServersGone reads the recorded server holders of this
// walkthrough by scope and ID. An unanswered create or damaged list prevents
// continuation even when the known objects have gone.
func ConfirmWalkthroughServersGone(ctx context.Context, api *k0rdent.ClientWithResponses, binding SweepList, prefix string, expected ...SweepObject) error {
	list, err := ReadHardwareSweep(binding.Path, binding.Run, binding.Endpoint)
	if err != nil {
		return err
	}
	if len(list.Damaged) != 0 {
		return fmt.Errorf("incomplete hardware sweep records: %s", strings.Join(list.Damaged, "; "))
	}
	targets, err := walkthroughServerAddresses(list.Made)
	if err != nil {
		return err
	}
	for o := range list.Made {
		if (o.Kind == objectCluster || o.Kind == objectGroup) && strings.HasPrefix(o.ID, prefix+"-") {
			o.UID = ""
			targets[o] = true
		}
	}
	for _, o := range expected {
		targets[o] = true
	}
	for o := range targets {
		if err := ConfirmServerHolderGone(ctx, api, o); err != nil {
			return err
		}
	}
	return nil
}

func walkthroughServerAddresses(made map[SweepObject]bool) (map[SweepObject]bool, error) {
	targets := map[SweepObject]bool{}
	dir := os.Getenv(hardwareturn.DirEnv)
	if dir == "" {
		return targets, nil
	}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return targets, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := root.ReadFile(walkthroughServerReceipts)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for line := range strings.Lines(string(raw)) {
		record, whole := strings.CutSuffix(line, "\n")
		o, err := ParseSweepObject(record)
		if err != nil || !whole || !made[o] {
			return nil, errors.New("an incomplete walkthrough server receipt")
		}
		o.UID = ""
		targets[o] = true
	}
	return targets, nil
}

// ConfirmServerHolderGone requires an API 404 at the recorded address. A
// different UID, a failed object, and a gateway 404 all leave usage uncertain.
func ConfirmServerHolderGone(ctx context.Context, api *k0rdent.ClientWithResponses, o SweepObject) error {
	op := "getCluster"
	if o.Kind == objectGroup {
		op = "getInstanceGroup"
	}
	_, err := behavior.Call[json.RawMessage](ctx, behavior.DefaultRetryPolicy(), http.MethodGet, op,
		(madeObject{o.Kind, o.Parent, o.ID}).read(api, o.Region, o.Project), http.StatusOK)
	if errors.Is(err, k0rdent.ErrNotFound) {
		return nil
	}
	if err == nil {
		err = errors.New("still exists")
	}
	return fmt.Errorf("%s %q in region %q, project %q: %w", o.Kind, o.ID, o.Region, o.Project, err)
}

// CheckWalkthroughFileStoreFailure names the configured store even when a
// refused create produced no UID. It also checks the two configured server
// holder addresses in case Terraform never saved their responses.
func CheckWalkthroughFileStoreFailure(ctx context.Context, api *k0rdent.ClientWithResponses, binding SweepList, region, project, prefix string, derived bool) (string, error) {
	name := prefix + "-walkthrough"
	id := name
	if derived {
		id = recovery.DeriveCreateID(project, region, recovery.KindFileStore, name+"-file-store")
	}
	err := ConfirmWalkthroughServersGone(ctx, api, binding, prefix,
		SweepObject{Kind: objectCluster, Region: region, Project: project, ID: name},
		SweepObject{Kind: objectGroup, Region: region, Project: project, ID: name + "-hosts"})
	if err == nil {
		_, err = get(ctx, func(ctx context.Context) (*http.Response, error) { return api.GetFileStore(ctx, region, project, id) })
		var answer *k0rdent.APIError
		if errors.As(err, &answer) && answer.IsServiceNotFound() {
			err = nil
		}
	}
	return fmt.Sprintf("file store %q in region %q, project %q", id, region, project), err
}

const walkthroughServerReceipts = "walkthrough-servers"

func recordWalkthroughServer(o SweepObject) error {
	dir := os.Getenv(hardwareturn.DirEnv)
	if os.Getenv(WalkthroughServerReceipts) != "1" || dir == "" || o.Kind != objectCluster && o.Kind != objectGroup {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(walkthroughServerReceipts, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strings.Join(sweepObjectFields(SweepUID, o), "\t") + "\n")
	return errors.Join(err, f.Sync(), f.Close())
}
