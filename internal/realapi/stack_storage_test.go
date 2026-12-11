package realapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const kindStorageID = "kind-nfs"

// seedStorage publishes the catalog that full-everything uses for file stores.
// The kind compute service supplies the mock backend.
func (s *kindStack) seedStorage(ctx context.Context) error {
	storage := "/v1/regions/" + s.region + "/storage"
	compute := "compute." + s.srcVar("KIND_NAMESPACE") + ".svc.cluster.local:80"
	backends := storage + "/backends"
	if err := s.publish("mock storage backend "+kindStorageID, backends, map[string]any{
		"id": kindStorageID, "managementEndpoint": "https://" + compute, "dataPlaneAddress": compute,
		"credentials": map[string]string{"username": "kind-fixture", "password": rand.Text()},
		"capacityGiB": 1024, "overcommitRatio": 1.0,
	}); err != nil {
		return err
	}
	if err := s.storageActive(ctx, backends+"/"+kindStorageID); err != nil {
		return err
	}

	shares := storage + "/share-types"
	if err := s.publish("NFS share type "+kindStorageID, shares, map[string]any{
		"id": kindStorageID, "displayName": "Kind Terraform lifecycle",
		"capabilities":   map[string]string{"protocol": "nfs", "tier": "standard", "redundancy": "replicated"},
		"maxCapacityGiB": 512, "backendRef": kindStorageID,
		"placement": map[string]any{
			"rootExport": "/k0rdent-e2e", "protocols": []string{"nfs"}, "mountOptions": "vers=4.1,hard",
			"dataPlanePools": []map[string]any{{"id": 4, "permission": "rw"}},
		},
	}); err != nil {
		return err
	}
	return s.storageActive(ctx, shares+"/"+kindStorageID)
}

func (s *kindStack) storageActive(ctx context.Context, resource string) error {
	var state struct {
		State, StatusReason string
	}
	var code int
	var err error
	_ = testwait.Retry(ctx, 45, 0, func(_ int) (bool, time.Duration) {
		var response []byte
		code, response, err = call(s.admin, http.MethodGet, s.gw+resource, nil)
		if err == nil && code == http.StatusOK {
			state.State, state.StatusReason = "", ""
			err = json.Unmarshal(response, &state)
		}
		return state.State == "active" || state.State == "failed" || err != nil ||
			(code != http.StatusOK && code != http.StatusNotFound), 2 * time.Second
	})
	if state.State == "active" {
		return nil
	}
	return fail("%s did not become active: HTTP %d, state %q, reason %q (%v)", resource, code, state.State, state.StatusReason, err)
}
