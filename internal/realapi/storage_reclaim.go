package realapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type storageClaim struct {
	Namespace, Name, Volume string
	StorageClass            string `json:"storage_class"`
}

type reclaimVolume struct {
	Kind     string
	Metadata struct {
		Name, UID         string
		DeletionTimestamp *time.Time
	}
	Spec struct {
		PersistentVolumeReclaimPolicy string
		ClaimRef                      struct{ Name, Namespace string }
		CSI                           *struct{ VolumeHandle string }
	}
}

const reclaimVolumePath = "/api/v1/persistentvolumes/"

var errReclaimVolumeGone = errors.New("the persistent volume is gone")

func withReclaimConfig(ctx context.Context, dir string, api *k0rdent.ClientWithResponses, region, project, cluster string, use func(string) error) error {
	raw, err := workloadKubeconfig(ctx, api, region, project, cluster)
	if err != nil {
		return err
	}
	config, err := (&walkthroughNodes{dir: dir}).saveKubeconfig(raw)
	if err != nil {
		return err
	}
	defer os.Remove(config)
	return use(config)
}

func readReclaimVolume(ctx context.Context, config, name string) (reclaimVolume, error) {
	path := reclaimVolumePath + url.PathEscape(name)
	raw, err := workloadKubectlWithErrors(ctx, config, "get", path, nil, func(stderr []byte) error {
		return reclaimVolumeReadError(name, stderr)
	})
	if errors.Is(err, errReclaimVolumeGone) {
		return reclaimVolume{}, nil
	}
	if err != nil {
		return reclaimVolume{}, fmt.Errorf("read persistent volume %q: %w", name, err)
	}
	var volume reclaimVolume
	if json.Unmarshal(raw, &volume) != nil || volume.Kind != "PersistentVolume" || volume.Metadata.Name != name || volume.Metadata.UID == "" {
		return reclaimVolume{}, fmt.Errorf("reading persistent volume %q returned an unexpected volume", name)
	}
	return volume, nil
}

func reclaimVolumeReadError(name string, stderr []byte) error {
	if strings.TrimSpace(string(stderr)) == fmt.Sprintf("Error from server (NotFound): persistentvolumes %q not found", name) {
		return errReclaimVolumeGone
	}
	if strings.Contains(strings.ToLower(string(stderr)), "error from server (forbidden)") {
		return fail("kubectl get was forbidden. Check permission to get this persistent volume in the workload cluster")
	}
	return fail("kubectl could not get this persistent volume. Check the workload API and kubeconfig")
}

// With the claim deleted first, Delete reclaim removes the backing volume
// before the PV. The provisioner finalizer protects the reverse order.
func (v reclaimVolume) canProveReclaim(claim storageClaim) error {
	if v.Metadata.UID == "" || v.Spec.ClaimRef.Name != claim.Name || v.Spec.ClaimRef.Namespace != claim.Namespace {
		return fmt.Errorf("persistent volume %q could not be identified as the volume bound to %s/%s", claim.Volume, claim.Namespace, claim.Name)
	}
	if v.Metadata.DeletionTimestamp != nil {
		return fmt.Errorf("persistent volume %q was already being deleted before the claim. Check %s in the storage system", claim.Volume, v.reclaimTarget())
	}
	if v.Spec.CSI != nil && v.Spec.CSI.VolumeHandle == "" {
		return fmt.Errorf("persistent volume %q does not identify its backing CSI volume", claim.Volume)
	}
	if v.Spec.PersistentVolumeReclaimPolicy != "Delete" {
		return fmt.Errorf("persistent volume %q needs the Delete reclaim policy to prove backing volume cleanup", claim.Volume)
	}
	return nil
}

func destroyAndCheckReclaim(ctx context.Context, config string, claim storageClaim, destroy func() error) error {
	if claim.Name == "" || claim.Namespace == "" || claim.Volume == "" {
		return fmt.Errorf("the claim did not name a bound persistent volume")
	}
	volume, err := readReclaimVolume(ctx, config, claim.Volume)
	if err != nil {
		return err
	}
	if err = volume.canProveReclaim(claim); err != nil {
		return err
	}
	wait, err := seconds("REAL_API_STORAGE_RECLAIM_WAIT", 300)
	if err != nil {
		return err
	}
	if err = destroy(); err != nil {
		return err
	}
	deadline, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		current, err := readReclaimVolume(deadline, config, claim.Volume)
		if err != nil {
			return err
		}
		if current.Metadata.UID != volume.Metadata.UID {
			return nil
		}
		if err = sleep(deadline, 2*time.Second); err != nil {
			return fmt.Errorf("persistent volume %q still exists after the claim was deleted. Check %s in the storage system: %w", claim.Volume, volume.reclaimTarget(), err)
		}
	}
}

func (v reclaimVolume) reclaimTarget() string {
	if v.Spec.CSI != nil {
		return fmt.Sprintf("backing volume %q", v.Spec.CSI.VolumeHandle)
	}
	return "its backing volume"
}

func claimDestroyAction() tfAction {
	return tfAction{operation: tfDestroy, addresses: []string{podAddress, claimAddress}}
}

func (c *workerCluster) reclaimClaim(ctx context.Context, step string) error {
	state, err := c.state()
	if err != nil {
		return err
	}
	resource := stateResource(state, claimAddress)
	if resource == nil {
		return fmt.Errorf("the claim is missing from state")
	}
	claim, err := stateReclaimClaim(resource.AttributeValues)
	if err != nil {
		return err
	}
	cluster, err := readWalkthroughCluster(c.runner, c.dir, "")
	if err != nil {
		return err
	}
	return c.nodes.withConfig(ctx, cluster.ID, func(config string) error {
		return destroyAndCheckReclaim(ctx, config, claim, func() error {
			return c.runner.step(ctx, step, c.dir, claimDestroyAction())
		})
	})
}

func stateReclaimClaim(values map[string]any) (storageClaim, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return storageClaim{}, err
	}
	var claim struct {
		Metadata []struct{ Name, Namespace string }
		Spec     []struct {
			Volume string `json:"volume_name"`
		}
	}
	if err = json.Unmarshal(raw, &claim); err != nil {
		return storageClaim{}, err
	}
	if len(claim.Metadata) != 1 || len(claim.Spec) != 1 {
		return storageClaim{}, fmt.Errorf("the claim's metadata or spec is missing from state")
	}
	return storageClaim{Namespace: claim.Metadata[0].Namespace, Name: claim.Metadata[0].Name, Volume: claim.Spec[0].Volume}, nil
}
