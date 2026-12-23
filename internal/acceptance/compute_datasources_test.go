package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var (
	// Pinned one version behind the head, so there is an upgrade to make.
	clusterTypeV2 = clusterTypeRef + "/versions/" + accClusterTypeV2ID
	clusterTypeV3 = "33333333-3333-3333-3333-333333333333"
)

var (
	clusterDataAddr       = "data." + clusterType + ".read"
	instanceGroupDataAddr = "data." + instanceGroupType + ".read"
	fileStoreDataAddr     = "data." + fileStoreType + ".read"
)

// postFake sends what the provider never does, such as an upgrade, so a data
// source has something to observe.
func postFake(path, body string) error {
	return postFakeWith(currentAcceptanceAPI(), path, body)
}

func postFakeWith(api acceptanceAPI, path, body string) error {
	resp, err := api.post(path, body)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (a acceptanceAPI) post(path, body string) (*http.Response, error) {
	token, err := a.token(context.Background())
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, a.endpoint+path, bytes.NewBufferString(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer func() { _ = resp.Body.Close() }()
		out, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			return nil, fmt.Errorf("POST %s answered %d: %w", path, resp.StatusCode, rerr)
		}
		return nil, fmt.Errorf("POST %s answered %d: %s", path, resp.StatusCode, out)
	}
	return resp, nil
}

func clusterReadConfig(name string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance fake-holds-upgrade"
  node_pool = {
    "`+accWorkerPool+`" = { node_count = 1 }
  }
}

data %q "read" {
  id         = %q
  depends_on = [%s.test]
}
`, clusterType, name, clusterTypeV2, clusterType, name, clusterType)
}

// The second step is the point: an upgrade started outside Terraform has to
// show its target, its phase and when it began.
func TestAccComputeDataSources_ClusterDataSourceSeesAnUpgradeInFlight(t *testing.T) {
	t.Parallel()
	const name = "acc-cluster-read"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: clusterReadConfig(name),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterDataAddr, "state", "active"),
					recordTestCheckResourceAttr(clusterDataAddr, "cluster_type", clusterTypeV2),
					recordTestCheckResourceAttr(clusterDataAddr, "control_plane_state", "ready"),
					recordTestCheckResourceAttr(clusterDataAddr, "control_plane_desired_replicas", "3"),
					recordTestCheckResourceAttr(clusterDataAddr, "control_plane_ready_replicas", "3"),
					recordTestCheckResourceAttr(clusterDataAddr, "control_plane_version", "v1.35.1+k0s.0"),
					resource.TestCheckNoResourceAttr(clusterDataAddr, "cluster_ca_certificate"),
					recordTestCheckResourceAttr(clusterDataAddr, "operation.status", "succeeded"),
					recordTestCheckResourceAttr(clusterDataAddr, "operation.percent_complete", "100"),
					operationFollowsItsStart(clusterDataAddr),
					resource.TestCheckNoResourceAttr(clusterDataAddr, "operation.current_stage"),
					resource.TestCheckNoResourceAttr(clusterDataAddr, "upgrade_target_version_id"),
					resource.TestCheckNoResourceAttr(clusterDataAddr, "state_reason"),
					recordTestCheckResourceAttr(clusterDataAddr, "security_groups.#", "0"),
				),
			},
			{
				PreConfig: func() {
					if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/compute/clusters/"+name+"/upgrade", `{}`); err != nil {
						t.Fatal(err)
					}
				},
				Config: clusterReadConfig(name),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterDataAddr, "state", "updating"),
					recordTestCheckResourceAttr(clusterDataAddr, "upgrade_target_version_id", clusterTypeV3),
					// The bound version moves only when the upgrade succeeds.
					recordTestCheckResourceAttr(clusterDataAddr, "cluster_type", clusterTypeV2),
					recordTestCheckResourceAttr(clusterDataAddr, "control_plane_state", "progressing"),
					recordTestCheckResourceAttr(clusterDataAddr, "operation.status", "running"),
					recordTestCheckResourceAttrWith(clusterDataAddr, "operation.started_at", func(value string) error {
						_, err := time.Parse(time.RFC3339, value)
						return err
					}),
					recordTestCheckResourceAttr(clusterDataAddr, "operation.current_stage", "applying-config"),
					recordTestCheckResourceAttr(clusterDataAddr, "operation.percent_complete", "25"),
					resource.TestCheckNoResourceAttr(clusterDataAddr, "operation.completed_at"),
				),
			},
			{
				// The platform refuses to delete a cluster mid-upgrade, so the
				// held upgrade is cancelled before the destroy, by the
				// execution id the cluster reports, as v1.3.0-dev.4 requires.
				PreConfig: func() {
					clusterPath := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters/" + name
					status, body, err := readFake(clusterPath)
					if err != nil || status != http.StatusOK {
						t.Fatalf("read the cluster to cancel: %d %v", status, err)
					}
					var c struct {
						Operation struct {
							ExecutionID string `json:"executionId"`
						} `json:"operation"`
					}
					if err := json.Unmarshal(body, &c); err != nil {
						t.Fatal(err)
					}
					cancel := fmt.Sprintf(`{"executionId":%q}`, c.Operation.ExecutionID)
					if err := postFake(clusterPath+"/cancel", cancel); err != nil {
						t.Fatal(err)
					}
				},
				Config: clusterReadConfig(name),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterDataAddr, "state", "failed"),
					recordTestCheckResourceAttr(clusterDataAddr, "operation.status", "cancelled"),
				),
			},
		},
	})
}

func TestAccComputeDataSources_InstanceGroupDataSource(t *testing.T) {
	t.Parallel()
	const name = "acc-hosts-read"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{{
			Config: instanceGroupConfig(name, 2) + fmt.Sprintf(`
data %q "read" {
  id         = %q
  depends_on = [%s.test]
}
`, instanceGroupType, name, instanceGroupType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(instanceGroupDataAddr, "state", "active"),
				recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools."+accWorkerPool+".desired_count", "2"),
				recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools."+accWorkerPool+".ready_count", "2"),
				// Cleared when the group settles: the API answers it only
				// while an operation is in flight.
				resource.TestCheckNoResourceAttr(instanceGroupDataAddr, "progress_updated_at"),
				resource.TestCheckNoResourceAttr(instanceGroupDataAddr, "state_reason"),
				recordTestCheckResourceAttr(instanceGroupDataAddr, "security_groups.#", "0"),
			),
		}},
	})
}

func TestAccComputeDataSources_FileStoreDataSource(t *testing.T) {
	t.Parallel()
	const name = "acc-datasets-read"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{{
			Config: fileStoreConfig(name, "acceptance", 1024, oneConsumer) + fmt.Sprintf(`
data %q "read" {
  id         = %q
  depends_on = [%s.test]
}
`, fileStoreType, name, fileStoreType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(fileStoreDataAddr, "state", "active"),
				recordTestCheckResourceAttr(fileStoreDataAddr, "capacity_gib", "1024"),
				recordTestCheckResourceAttr(fileStoreDataAddr, "consumer_status.%", "1"),
				recordTestCheckResourceAttr(fileStoreDataAddr, "consumer_status.10.0.0.31.state", "active"),
				recordTestCheckResourceAttrSet(fileStoreDataAddr, "preferred_export_location.server"),
				resource.TestCheckNoResourceAttr(fileStoreDataAddr, "state_reason"),
			),
		}},
	})
}

// A data source read deferred to apply still knows its scope at plan, so a
// resource that takes the region from it doesn't see null become a value.
func TestAccComputeDataSources_ClusterDataSourceScopeIsKnownWhenTheReadIsDeferred(t *testing.T) {
	t.Parallel()
	const name = "acc-ds-deferred-scope"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
resource "%s" "test" {
  id           = %q
  cluster_type = %q
}

data "%s" "read" {
  id = %s.test.id
}

resource "terraform_data" "scope" {
  input = data.%s.read.region
}
`, clusterType, name, clusterTypeRef, clusterType, clusterType, clusterType),
			Check: recordTestCheckResourceAttr("terraform_data.scope", "output", accRegion),
		}},
	})
}

// The suite asks for two rows a page, so the nine cluster types the fake
// lists by default are five pages. The fake answers a request without `offset` with its first two
// and no token, as the real list answers with its first page, so a provider
// that read that page would report two.
func TestAccComputeDataSources_ClusterTypesDataSourceReadsEveryPage(t *testing.T) {
	fakeOnly(t, "it counts the cluster types the fake seeds")
	t.Parallel()
	clusterTypesType := provider.ResourceName("cluster_types")
	clusterTypesAddr := "data." + clusterTypesType + ".all"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf("data %q \"all\" {}\n", clusterTypesType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.#", "9"),
				recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.0.id", "cpu-general"),
				recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.7.id", accClusterType),
				recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.8.id", "mixed-cpu-gpu"),
			),
		}},
	})
}

// The fake leaves out a type with no `available` version unless asked, so a
// `draft` filter finds gpu-preview only if the read asks for it.
func TestAccComputeDataSources_ClusterTypesDataSourceFindsADraftType(t *testing.T) {
	fakeOnly(t, "it reads the draft cluster type the fake seeds")
	t.Parallel()
	clusterTypesType := provider.ResourceName("cluster_types")
	clusterTypesAddr := "data." + clusterTypesType + ".draft"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf("data %q \"draft\" {\n  status = \"draft\"\n}\n", clusterTypesType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.#", "1"),
				recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.0.id", "gpu-preview"),
				recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.0.status", "draft"),
			),
		}},
	})
}

// From API 1.4 getClusterType answers 404 for a ClusterType with no
// `available` version unless the read asks for it, as the fake does. A data
// source that didn't ask failed every plan on gpu-preview, the destroy step's
// refresh included. A type with an available version reads at the version an
// unversioned create binds, v3 for gpu-training, not its newest row, the v4
// draft.
func TestAccComputeDataSources_ClusterTypeDataSourceReadsATypeWithNoAvailableVersion(t *testing.T) {
	t.Parallel()
	clusterTypeDS := provider.ResourceName("cluster_type")
	previewAddr := "data." + clusterTypeDS + ".preview"
	trainingAddr := "data." + clusterTypeDS + ".training"
	config := fmt.Sprintf(`data %q "preview" {
  id = "gpu-preview"
}

data %q "training" {
  id = "`+accClusterType+`"
}
`, clusterTypeDS, clusterTypeDS)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(previewAddr, "status", "draft"),
					recordTestCheckResourceAttr(previewAddr, "version", "1"),
					recordTestCheckResourceAttr(previewAddr, "kubernetes_version", "v1.36.0+k0s.0"),
					recordTestCheckResourceAttr(previewAddr, "node_pools.#", "1"),
					recordTestCheckResourceAttr(trainingAddr, "status", "available"),
					recordTestCheckResourceAttr(trainingAddr, "version", "3"),
					recordTestCheckResourceAttr(trainingAddr, "kubernetes_version", "v1.35.1+k0s.0"),
					recordTestCheckResourceAttr(trainingAddr, "self_link", clusterTypeRef),
				),
			},
			{Config: config, Destroy: true},
		},
	})
}

// `status = "draft"` beside `include_deprecated = false` planned on v0.1.0-rc.1
// and still finds the draft type: Read asks for the hidden types anyway. A
// refusal at plan would also block `terraform destroy`, whose refresh plan
// reads the data source, so the test applies the pair and destroys it.
func TestAccComputeDataSources_ClusterTypesDataSourceDraftBesideIncludeDeprecatedFalse(t *testing.T) {
	fakeOnly(t, "it reads the draft cluster type the fake seeds")
	t.Parallel()
	clusterTypesType := provider.ResourceName("cluster_types")
	clusterTypesAddr := "data." + clusterTypesType + ".draft"
	config := fmt.Sprintf(`data "%s" "draft" {
  status             = "draft"
  include_deprecated = false
}

resource "terraform_data" "pick" {
  input = length(%s.cluster_types)
}
`, clusterTypesType, clusterTypesAddr)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.#", "1"),
					recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.0.id", "gpu-preview"),
					recordTestCheckResourceAttr(clusterTypesAddr, "cluster_types.0.status", "draft"),
					recordTestCheckResourceAttr("terraform_data.pick", "input", "1"),
				),
			},
			{Config: config, Destroy: true},
		},
	})
}

// operationFollowsItsStart checks that the read's operation completed no
// earlier than the same read's operation started. The data source reports
// whole seconds, so a fast fake operation can start and end in one.
func operationFollowsItsStart(addr string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[addr]
		if !ok {
			return fmt.Errorf("%s isn't in state", addr)
		}
		attrs := rs.Primary.Attributes
		started, err := time.Parse(time.RFC3339, attrs["operation.started_at"])
		if err != nil {
			return fmt.Errorf("operation.started_at %q: %w", attrs["operation.started_at"], err)
		}
		completed, err := time.Parse(time.RFC3339, attrs["operation.completed_at"])
		if err != nil {
			return fmt.Errorf("operation.completed_at %q: %w", attrs["operation.completed_at"], err)
		}
		if completed.Before(started) {
			return fmt.Errorf("operation.completed_at %s precedes operation.started_at %s", completed, started)
		}
		return nil
	}
}
