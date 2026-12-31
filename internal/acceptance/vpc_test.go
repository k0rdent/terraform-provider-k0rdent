package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

var (
	peeringType    = provider.ResourceName("vpc_peering")
	vpcBindingType = provider.ResourceName("vpc_security_groups")
	peeringAddr    = peeringType + ".test"
	vpcBindingAddr = vpcBindingType + ".test"
)

// Both resources hang off a VPC, and a VPC only exists because a cluster made
// one, so every case here builds the cluster first.
func vpcOwnerConfig(cluster string) string {
	return clusterConfig(cluster, 1)
}

func peeringConfig(cluster, name, remote string) string {
	return vpcOwnerConfig(cluster) + fmt.Sprintf(`
resource %q "test" {
  id         = %q
  vpc        = "vpc-%s"
  remote_vpc = %q

  display_name = "acceptance"
  depends_on   = [%s.test]
}
`, peeringType, name, cluster, remote, clusterType)
}

// `state = active` on one side says nothing about the other side existing. The
// fake settles this peering with no counterpart anywhere, which is the point:
// a provider that waited for reachability would hang here and on a real
// landscape.
func TestAccVPC_PeeringIsOneSided(t *testing.T) {
	t.Parallel()
	const cluster, name = "acc-peer-owner", "acc-to-inference"
	var remote = "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(peeringType, peeringPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: []resource.TestStep{
			{
				Config: peeringConfig(cluster, name, remote),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(peeringAddr, "id", name),
					recordTestCheckResourceAttr(peeringAddr, "vpc", "vpc-"+cluster),
					recordTestCheckResourceAttr(peeringAddr, "remote_vpc", remote),
					// Active with no counterpart declared anywhere.
					recordTestCheckResourceAttr(peeringAddr, "state", "active"),
					// Read back as "" and {}, and still null to a configuration
					// that set neither.
					resource.TestCheckNoResourceAttr(peeringAddr, "description"),
					resource.TestCheckNoResourceAttr(peeringAddr, "tags.%"),
				),
			},
			{
				Config:   peeringConfig(cluster, name, remote),
				PlanOnly: true,
			},
			{
				Config:            peeringConfig(cluster, name, remote),
				ResourceName:      peeringAddr,
				ImportState:       true,
				ImportStateId:     accRegion + "/" + accProject + "/vpc-" + cluster + "/" + name,
				ImportStateVerify: true,
			},
		},
	})
}

// createVPCPeering waits on a row lock for its VPC, and when that wait runs
// out it answers 503 and the contract says the create wrote nothing and is
// safe to send again. The marker in this id makes the fake answer exactly
// that to the first create, so the apply passes only if the provider waits
// it out and sends the create again, and it must end with one peering, not
// two.
func TestAccVPC_PeeringWaitsOutALostVPCLock(t *testing.T) {
	t.Parallel()
	const cluster, name = "acc-peer-lock", "acc-to-inference-fake-vpc-lock-lost"
	var remote = "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(peeringType, peeringPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: []resource.TestStep{
			{
				Config: peeringConfig(cluster, name, remote),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(peeringAddr, "id", name),
					recordTestCheckResourceAttr(peeringAddr, "state", "active"),
					checkPeeringCount("vpc-"+cluster, 1),
				),
			},
			{
				Config:   peeringConfig(cluster, name, remote),
				PlanOnly: true,
			},
		},
	})
}

// checkPeeringCount asks the fake, not Terraform, how many peerings the VPC
// has, so a create that landed twice would show.
func checkPeeringCount(vpc string, want int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		token, err := mintFakeToken()
		if err != nil {
			return err
		}
		req, err := http.NewRequest(http.MethodGet,
			fmt.Sprintf("%s/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/vpcs/%s/peerings", endpoint, vpc), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := harnessHTTP.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		var page struct {
			Peerings []json.RawMessage `json:"peerings"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			return fmt.Errorf("decoding the fake's %s: %w", resp.Status, err)
		}
		if len(page.Peerings) != want {
			return fmt.Errorf("the fake holds %d peerings on %s, want %d", len(page.Peerings), vpc, want)
		}
		return nil
	}
}

func vpcBindingConfig(cluster, group string, attach bool) string {
	groups := "[]"
	if attach {
		groups = fmt.Sprintf("[%s.test.id]", securityGroupType)
	}
	return vpcOwnerConfig(cluster) + securityGroupConfig(group, false) + fmt.Sprintf(`
resource %q "test" {
  vpc             = %s.test.vpc
  security_groups = %s

  depends_on = [%s.test]
}
`, vpcBindingType, clusterType, groups, clusterType)
}

// The empty list is the case worth testing. It does not clear the binding, it
// reinstates the platform's default group, and `attached` has to report that
// while `security_groups` keeps what was configured or every plan proposes
// changing it back.
func TestAccVPC_SecurityGroupsEmptyMeansDefault(t *testing.T) {
	t.Parallel()
	const cluster, group = "acc-bind-owner", "acc-bind-filter"
	project := ownProject(t, "acc-bind-default")

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		// Only the cluster is left for the final destroy. The last step drops
		// the binding and the group, and checks the VPC's filter instead.
		CheckDestroy: checkGone(clusterType, clusterPath),
		Steps: stepsInProject(project, []resource.TestStep{
			{
				Config: vpcBindingConfig(cluster, group, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrPair(vpcBindingAddr, "vpc", clusterAddr, "vpc"),
					recordTestCheckResourceAttr(vpcBindingAddr, "security_groups.0", group),
					recordTestCheckResourceAttr(vpcBindingAddr, "attached.0", group),
					recordTestCheckResourceAttr(vpcBindingAddr, "state", "active"),
				),
			},
			{
				Config:   vpcBindingConfig(cluster, group, true),
				PlanOnly: true,
			},
			{
				Config: vpcBindingConfig(cluster, group, false),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(vpcBindingAddr, "security_groups.#", "0"),
					// Not empty. The default came back, explicitly.
					recordTestCheckResourceAttrWith(vpcBindingAddr, "attached.0", isDefaultGroupOfCluster(project, cluster)),
				),
			},
			{
				Config:   vpcBindingConfig(cluster, group, false),
				PlanOnly: true,
			},
			{
				Config:       vpcBindingConfig(cluster, group, false),
				ResourceName: vpcBindingAddr,
				ImportState:  true,
				ImportStateIdFunc: func(*terraform.State) (string, error) {
					vpc, err := clusterVPC(project, cluster)
					return accRegion + "/" + project + "/" + vpc, err
				},
				ImportStateVerify: true,
				// The binding has no id attribute. It is named by its VPC.
				// Nothing is ignored: a binding holding only the VPC's default
				// group imports as the empty list that put it there.
				ImportStateVerifyIdentifierAttribute: "vpc",
			},
			{
				// The binding out of the configuration, the cluster still in
				// it. This is the destroy the resource documents as widening
				// the filter, and the only place it can be observed: a
				// CheckDestroy runs after the cluster has gone too, and the VPC
				// goes with it.
				Config: clusterConfig(cluster, 1),
				Check: func(s *terraform.State) error {
					vpc, err := clusterVPC(project, cluster)
					if err != nil {
						return err
					}
					return checkVPCCarriesOnlyDefault(project, vpc)(s)
				},
			},
		}),
	})
}

func TestAccVPC_BindingDestroyAfterItsOwnerIsGone(t *testing.T) {
	fakeOnly(t, "it checks writes to a VPC whose owner was destroyed in another workspace")
	t.Parallel()
	const cluster, group = "acc-binding-gone-vpc", "acc-binding-gone-group"
	project := ownProject(t, "acc-binding-gone-project")
	owner := newCLIRun(t)
	owner.write(inProject(project, vpcOwnerConfig(cluster)))
	owner.destroyOnCleanup()
	owner.must("apply", "-auto-approve")
	vpc, err := clusterVPC(project, cluster)
	if err != nil {
		t.Fatal(err)
	}

	binding := newCLIRun(t)
	binding.write(inProject(project, securityGroupConfig(group, false)+fmt.Sprintf(`
resource %q "test" {
  vpc             = %q
  security_groups = [%s.test.id]
}
`, vpcBindingType, vpc, securityGroupType)))
	binding.destroyOnCleanup()
	binding.must("apply", "-auto-approve")
	mustSay(t, "binding state before owner destroy", binding.must("state", "show", vpcBindingAddr), vpc, group)

	owner.must("destroy", "-auto-approve")
	path := "/v1/regions/" + accRegion + "/projects/" + project + "/networking/vpcs/" + vpc
	if status, _, readErr := readFake(path); readErr != nil || status != http.StatusNotFound {
		t.Fatalf("VPC read after owner destroy answered %d: %v", status, readErr)
	}
	before, err := fakeServed(http.MethodPost, path)
	if err != nil || before != 1 {
		t.Fatalf("binding apply sent %d writes to the VPC, want 1: %v", before, err)
	}
	binding.must("destroy", "-auto-approve", "-refresh=false")
	requireNoManagedState(t, binding)
	if after, err := fakeServed(http.MethodPost, path); err != nil || after != before {
		t.Fatalf("binding destroy sent %d writes to the missing VPC: %v", after-before, err)
	}
}

// A binding changed outside Terraform has to produce a plan.
//
// Someone swaps a VPC's security groups in the console and the plan has to
// show it, on a security boundary. `ExpectNonEmptyPlan` is what proves it:
// with the read keeping prior state, that step fails.
func TestAccVPC_SecurityGroupsDetectsOutOfBandChange(t *testing.T) {
	t.Parallel()
	const cluster, group = "acc-drift-owner", "acc-drift-filter"
	project := ownProject(t, "acc-bind-drift")
	config := vpcBindingConfig(cluster, group, true)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(securityGroupType, securityGroupPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: stepsInProject(project, []resource.TestStep{
			{
				Config: config,
				Check:  recordTestCheckResourceAttr(vpcBindingAddr, "attached.0", group),
			},
			{
				PreConfig: func() {
					if err := setClusterVPCGroupsOutOfBand(t, project, cluster, []string{}); err != nil {
						t.Fatalf("could not change the binding out of band: %v", err)
					}
				},
				Config:             config,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// And reconciling puts it back.
				Config: config,
				Check:  recordTestCheckResourceAttr(vpcBindingAddr, "attached.0", group),
			},
		}),
	})
}

// setVPCGroupsOutOfBand goes straight at the fake: through the API, not
// through Terraform, because that is the whole point.
func setVPCGroupsOutOfBand(t *testing.T, project, vpc string, groups []string) error {
	t.Helper()

	token, err := mintFakeToken()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"securityGroups": groups})
	if err != nil {
		return err
	}

	url := endpoint + vpcAPIPath(project, vpc)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := harnessHTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusAccepted {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return fmt.Errorf("the fake answered %s and its body could not be read: %w",
				resp.Status, readErr)
		}
		return fmt.Errorf("the fake answered %s: %s", resp.Status, body)
	}
	return awaitVPCSettled(project, vpc)
}

func TestAwaitVPCSettledChecksResponses(t *testing.T) {
	t.Parallel()
	type answer struct {
		status int
		body   string
	}
	for _, tc := range []struct {
		name      string
		answers   []answer
		wantErr   string
		wantReads int
	}{
		{"persistent HTTP 503", []answer{{http.StatusServiceUnavailable, `{"error":{"message":"unavailable"}}`}}, "503", 20},
		{"HTTP 503 then active", []answer{{http.StatusServiceUnavailable, `{"error":{"message":"unavailable"}}`}, {http.StatusOK, `{"state":"active"}`}}, "", 2},
		{"unrecognized state", []answer{{http.StatusOK, `{"state":"mystery"}`}}, `unrecognized state "mystery"`, 1},
		{"updating then active", []answer{{http.StatusOK, `{"state":"updating"}`}, {http.StatusOK, `{"state":"active"}`}}, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					if _, writeErr := w.Write([]byte(`{"access_token":"token"}`)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
					return
				}
				a := tc.answers[min(reads, len(tc.answers)-1)]
				reads++
				w.WriteHeader(a.status)
				if _, writeErr := w.Write([]byte(a.body)); writeErr != nil {
					t.Errorf("writing test response: %v", writeErr)
				}
			}))
			defer server.Close()
			err := awaitVPCSettledWith(isolatedAcceptanceAPI(server.URL, server.Client()), "project", "vpc")
			if tc.wantErr == "" && err != nil {
				t.Errorf("settlement returned %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("settlement error = %v, want one containing %q", err, tc.wantErr)
			}
			if reads != tc.wantReads {
				t.Errorf("VPC reads = %d, want %d", reads, tc.wantReads)
			}
		})
	}
}

func TestAwaitVPCSettledPropagatesBodyReadErrors(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if _, writeErr := w.Write([]byte(`{"access_token":"token"}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("the test server can't hijack a connection")
			return
		}
		conn, response, err := hijacker.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprint(response, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"state\":\"active\"}")
		_ = response.Flush()
	}))
	defer server.Close()
	if err := awaitVPCSettledWith(isolatedAcceptanceAPI(server.URL, server.Client()), "project", "vpc"); err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("settlement error = %v, want body read error", err)
	}
}

// awaitVPCSettled reads the VPC until its binding change has rendered, the
// way a change made in the console has long since rendered by the time
// anyone runs Terraform. The fake refuses a second change while one renders,
// as the contract does, and it settles a VPC by being read, so a test that
// went straight on would race its own out-of-band write.
func awaitVPCSettled(project, vpc string) error {
	return awaitVPCSettledWith(currentAcceptanceAPI(), project, vpc)
}

func awaitVPCSettledWith(api acceptanceAPI, project, vpc string) error {
	// A real VPC renders in its own time, so a real-API run waits for it,
	// five minutes at most.
	tries, delay := 20, time.Duration(0)
	if api.real {
		tries, delay = 100, 3*time.Second
	}
	var readErr error
	settled := testwait.Retry(context.Background(), tries, delay, func(_ int) (bool, time.Duration) {
		readErr = nil
		status, body, err := api.read(vpcAPIPath(project, vpc))
		if err != nil {
			readErr = err
			return true, 0
		}
		if status != http.StatusOK {
			readErr = fmt.Errorf("reading %s answered %d: %s", vpc, status, body)
			if status == http.StatusTooManyRequests || status >= http.StatusInternalServerError {
				return false, delay
			}
			return true, 0
		}
		var read struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(body, &read); err != nil {
			readErr = fmt.Errorf("reading %s answered %d: %w", vpc, status, err)
			return true, 0
		}
		switch k0rdent.VPCState(read.State) {
		case k0rdent.VPCStateActive:
			return true, 0
		case k0rdent.VPCStateCreating, k0rdent.VPCStateUpdating, k0rdent.VPCStateDeleting:
			return false, delay
		case k0rdent.VPCStateFailed:
			readErr = fmt.Errorf("%s is failed after the out-of-band write", vpc)
			return true, 0
		default:
			readErr = fmt.Errorf("reading %s returned unrecognized state %q", vpc, read.State)
			return true, 0
		}
	})
	if readErr != nil {
		return readErr
	}
	if settled {
		return nil
	}
	return fmt.Errorf("%s never settled after the out-of-band write", vpc)
}

// mintFakeToken mints a bearer with the provider's credential. In a real-API
// run it's the harness's kept token, see mintRealToken.
func mintFakeToken() (string, error) { return mintFakeTokenContext(context.Background()) }

func mintFakeTokenContext(ctx context.Context) (string, error) {
	return mintFakeTokenWith(ctx, currentAcceptanceAPI(), os.Getenv(provider.EnvVar("CLIENT_ID")), os.Getenv(provider.EnvVar("CLIENT_SECRET")))
}

func mintFakeTokenWith(ctx context.Context, api acceptanceAPI, clientID, clientSecret string) (string, error) {
	if api.real {
		return mintRealTokenContext(ctx)
	}
	payload := []byte(fmt.Sprintf(
		`{"grant_type":"client_credentials","client_id":%q,"client_secret":%q}`, clientID, clientSecret))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api.endpoint+"/v1/regions/global/auth/token", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := api.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	var minted struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&minted); err != nil {
		return "", err
	}
	if minted.AccessToken == "" {
		return "", fmt.Errorf("the fake minted no token")
	}
	return minted.AccessToken, nil
}

// With an empty list, a group attached in the console has to plan, and keep
// planning until it is applied away. Not a warning that fires once.
func TestAccVPC_SecurityGroupsEmptyStillReportsDrift(t *testing.T) {
	t.Parallel()
	const cluster, group = "acc-bind-quiet", "acc-bind-quiet-filter"
	project := ownProject(t, "acc-bind-quiet-drift")
	attach := func() {
		if err := setClusterVPCGroupsOutOfBand(t, project, cluster, []string{group}); err != nil {
			t.Fatal(err)
		}
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(securityGroupType, securityGroupPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: stepsInProject(project, []resource.TestStep{
			{Config: vpcBindingConfig(cluster, group, false)},
			{Config: vpcBindingConfig(cluster, group, false), PlanOnly: true},
			{PreConfig: attach, RefreshState: true, ExpectNonEmptyPlan: true},
			{Config: vpcBindingConfig(cluster, group, false), PlanOnly: true, ExpectNonEmptyPlan: true},
			{
				Config: vpcBindingConfig(cluster, group, false),
				Check:  recordTestCheckResourceAttrWith(vpcBindingAddr, "attached.0", isDefaultGroupOfCluster(project, cluster)),
			},
			{Config: vpcBindingConfig(cluster, group, false), PlanOnly: true},
		}),
	})
}

// A `timeouts` block is the one change a peering takes without an operation.
// A VPC peering imported while it's still `creating` plans an update that
// waits for it. Once that apply has seen it settle, the next plan is empty.
func TestAccVPC_PeeringImportedWhileCreatingPlansCleanAfterApply(t *testing.T) {
	t.Parallel()
	const cluster, name = "acc-import-creating-peer-owner", "acc-import-creating-peer"
	remotePath := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	config := strings.Replace(peeringConfig(cluster, name, "https://api.example.invalid"+remotePath),
		"display_name = \"acceptance\"\n  depends_on", "display_name = \""+createsSlowly+"\"\n  depends_on", 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(peeringType, peeringPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: []resource.TestStep{
			{Config: vpcOwnerConfig(cluster)},
			{
				PreConfig: func() {
					if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/vpcs/vpc-"+cluster+"/peerings",
						fmt.Sprintf(`{"id":%q,"remoteVpc":%q,"displayName":%q}`, name, remotePath, createsSlowly)); err != nil {
						t.Fatal(err)
					}
				},
				Config: config + fmt.Sprintf(`
import {
  to = %s
  id = "`+accRegion+`/`+accProject+`/vpc-%s/%s"
}
`, peeringAddr, cluster, name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(peeringAddr, plancheck.ResourceActionUpdate),
				}},
				Check: recordTestCheckResourceAttr(peeringAddr, "state", "active"),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

func TestAccVPC_PeeringTimeoutsChangeInPlace(t *testing.T) {
	t.Parallel()
	const cluster, name = "acc-peer-timeouts-owner", "acc-peer-timeouts"
	remote := "/v1/regions/" + accRegion + "/projects/inference/networking/vpcs/vpc-far"
	base := peeringConfig(cluster, name, remote)
	withTimeouts := strings.Replace(base, "remote_vpc", "timeouts {\n    create = \"30m\"\n  }\n  remote_vpc", 1)
	withTimeouts = string(hclwrite.Format([]byte(withTimeouts)))
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(peeringType, peeringPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: []resource.TestStep{
			{Config: base},
			{
				Config: withTimeouts,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(peeringAddr, plancheck.ResourceActionUpdate),
				}},
			},
			{Config: withTimeouts, PlanOnly: true},
		},
	})
}

func TestAccVPC_PeeringCreateWarnsAfterUpdatedObjectDisappears(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it deletes and creates peerings directly against the fake")
	const owner, id, otherID = "acc-peer-refresh-owner", "acc-peer-refresh", "acc-peer-refresh-existing"
	const vpc = "vpc-" + owner
	remote := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	collection := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/vpcs/" + vpc + "/peerings"
	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	base := peeringConfig(owner, id, remote)
	c.write(base)
	c.must("init", "-input=false")
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()

	withTimeout := strings.Replace(base, "remote_vpc", "timeouts {\n    create = \"30m\"\n  }\n  remote_vpc", 1)
	c.write(string(hclwrite.Format([]byte(withTimeout))))
	mustSay(t, "timeout update", c.must("apply", "-auto-approve"), "0 added, 1 changed, 0 destroyed")
	deletePeeringOutOfBand(t, collection+"/"+id)
	otherPath := collection + "/" + otherID
	t.Cleanup(func() { deletePeeringOutOfBand(t, otherPath) })
	makeOther := func(fields string) string {
		t.Helper()
		if err := postFake(collection, fmt.Sprintf(`{"id":%q,"remoteVpc":%q%s}`, otherID, remote, fields)); err != nil {
			t.Fatal(err)
		}
		waitForPeeringOutOfBand(t, otherPath, http.StatusOK, `"state":"active"`)
		return fakeUID(t, otherPath)
	}
	takeOver := func(uid string) {
		t.Helper()
		config := strings.Replace(peeringConfig(owner, otherID, remote), "remote_vpc", adoptLine(uid)+"\n  remote_vpc", 1)
		c.write(string(hclwrite.Format([]byte(config))))
	}

	uid := makeOther("")
	mustSay(t, "create plan after refresh", c.must("plan"),
		"1 to add, 0 to change, 0 to destroy",
		fmt.Sprintf(`The VPC peering %q already declares`, otherID),
		"first put its `id` in the resource", fmt.Sprintf("id = %q", otherID), "take it over with this line too", adoptLine(uid))

	// The text puts the ID first and the takeover second.
	c.write(peeringConfig(owner, otherID, remote))
	c.leaves(otherPath, 0, adoptLine(uid), "plan")

	// It has no display name, and a peering can't get one later.
	takeOver(uid)
	c.leaves(otherPath, 1, "`display_name`", "apply", "-auto-approve")
	if rows := c.rowsAt(peeringAddr); len(rows) != 0 {
		t.Errorf("the refused takeover left %+v in state", rows)
	}
	deletePeeringOutOfBand(t, otherPath)
	uid = makeOther(`,"displayName":"acceptance"`)
	takeOver(uid)
	mustSay(t, "the takeover", c.must("apply", "-auto-approve"), "1 added, 0 changed, 0 destroyed")
	c.step("plan after the takeover", 0, "No changes", "plan", "-detailed-exitcode")
	if got := c.heldUID(peeringAddr); got != uid || fakeUID(t, otherPath) != uid {
		t.Errorf("state holds uid %q after the takeover, want %q", got, uid)
	}
}

func deletePeeringOutOfBand(t *testing.T, path string) {
	t.Helper()
	if status, _, err := callFake(http.MethodDelete, path); err != nil || status != http.StatusNoContent {
		t.Fatalf("deleting %s out of band: HTTP %d, %v", path, status, err)
	}
	waitForPeeringOutOfBand(t, path, http.StatusNotFound, "")
}

func waitForPeeringOutOfBand(t *testing.T, path string, wantStatus int, bodyContains string) {
	t.Helper()
	if !testwait.Within(context.Background(), 10*time.Second, 10*time.Millisecond, func(context.Context) bool {
		status, body, err := callFake(http.MethodGet, path)
		if err != nil || (status != http.StatusNotFound && status != http.StatusOK) {
			t.Fatalf("reading %s out of band: HTTP %d, %v", path, status, err)
		}
		return status == wantStatus && strings.Contains(string(body), bodyContains)
	}) {
		t.Fatalf("GET %s never returned HTTP %d with %q", path, wantStatus, bodyContains)
	}
}

// The API has no update for a peering, so a description added to one is
// another peering under the same id: the first deleted, a second created.
// The step applies it, because the plan reads the same whether or not the
// delete and the create behind it work.
func TestAccVPC_PeeringDescriptionChangeReplaces(t *testing.T) {
	t.Parallel()
	const cluster, name = "acc-peer-replace-owner", "acc-peer-replace"
	remote := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	base := peeringConfig(cluster, name, remote)
	withDescription := strings.Replace(base, "remote_vpc", "description = \"replaced\"\n  remote_vpc", 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(peeringType, peeringPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: []resource.TestStep{
			{Config: base},
			{
				Config:           string(hclwrite.Format([]byte(withDescription))),
				ConfigPlanChecks: expect(peeringAddr, plancheck.ResourceActionReplace),
			},
		},
	})
}

// A binding on the wrong fabric backend fails the apply.
//
// This pins the 409 end to end: the fake refuses a binding on a `ufo` VPC, and
// the apply has to stop with the provider's error. Removing the backend check
// in the fake makes this pass an apply it should have refused.
//
// It doesn't prove the warning that names the backend. A test step can't see
// warnings, and this passes with the warning removed.
// TestBindingConflictNamesTheBackendOnlyWhenItIsTheCause is what covers it.
func TestAccVPC_SecurityGroupsRefusedOnTheWrongBackend(t *testing.T) {
	t.Parallel()
	const cluster, group = "acc-on-ufo-owner", "acc-ufo-filter"
	project := ownProject(t, "acc-bind-ufo")

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(securityGroupType, securityGroupPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: stepsInProject(project, []resource.TestStep{{
			Config:      vpcBindingConfig(cluster, group, true),
			ExpectError: regexp.MustCompile(`(?s)attach the security groups to the VPC`),
		}}),
	})
}

// vpcBindingReplacedConfig binds one of two groups to the cluster's VPC, with
// create_before_destroy and a replacement forced by bumping rev. A change to
// `security_groups` alone is an update, so replace_triggered_by is how a
// configuration reaches a replacement on the same VPC, and -replace is the
// other way, which a test step can't pass.
func vpcBindingReplacedConfig(cluster, first, second, attach, rev string) string {
	other := strings.Replace(securityGroupConfig(second, false), `"test" {`, `"second" {`, 1)
	return vpcOwnerConfig(cluster) + securityGroupConfig(first, false) + other + fmt.Sprintf(`
resource "terraform_data" "rev" {
  input = %q
}

resource %q "test" {
  vpc             = %s.test.vpc
  security_groups = [%q]

  depends_on = [%s.test, %s.test, %s.second]

  lifecycle {
    create_before_destroy = true
    replace_triggered_by  = [terraform_data.rev]
  }
}
`, rev, vpcBindingType, clusterType, attach, clusterType, securityGroupType, securityGroupType)
}

// A replacement with create_before_destroy on the same VPC writes the new
// binding first and destroys the old one after. The destroy used to send the
// empty list whatever it found, which put the VPC back on DEFAULT and took
// off the binding the same apply had just written. The VPC has to end the
// apply holding the new binding, both when the replacement changes the groups
// and when it writes the same ones again, which is what -replace does.
func TestAccVPC_SecurityGroupsReplacedBeforeDestroyKeepsTheNewBinding(t *testing.T) {
	t.Parallel()
	const cluster, first, second = "acc-cbd-owner", "acc-cbd-first", "acc-cbd-second"
	project := ownProject(t, "acc-bind-cbd")
	replaced := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(vpcBindingAddr, plancheck.ResourceActionCreateBeforeDestroy),
	}}

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: stepsInProject(project, []resource.TestStep{
			{
				Config: vpcBindingReplacedConfig(cluster, first, second, first, "1"),
				Check:  checkClusterVPCHolds(project, cluster, first),
			},
			{
				// Other groups.
				Config:           vpcBindingReplacedConfig(cluster, first, second, second, "2"),
				ConfigPlanChecks: replaced,
				Check: resource.ComposeAggregateTestCheckFunc(
					checkClusterVPCHolds(project, cluster, second),
					recordTestCheckResourceAttr(vpcBindingAddr, "attached.0", second),
				),
			},
			{Config: vpcBindingReplacedConfig(cluster, first, second, second, "2"), PlanOnly: true},
			{
				// The same groups, written again by the new instance.
				Config:           vpcBindingReplacedConfig(cluster, first, second, second, "3"),
				ConfigPlanChecks: replaced,
				Check:            checkClusterVPCHolds(project, cluster, second),
			},
			{Config: vpcBindingReplacedConfig(cluster, first, second, second, "3"), PlanOnly: true},
			{
				// And a plain destroy still hands the VPC back to DEFAULT.
				Config: clusterConfig(cluster, 1),
				Check: func(s *terraform.State) error {
					vpc, err := clusterVPC(project, cluster)
					if err != nil {
						return err
					}
					return checkVPCCarriesOnlyDefault(project, vpc)(s)
				},
			},
		}),
	})
}

// vpcBindingMovedConfig is two clusters, each with a VPC of its own, one
// security group, and a binding of that group on the VPC of the cluster
// labelled on, `test` or `other`.
func vpcBindingMovedConfig(first, second, group, on string) string {
	other := strings.Replace(vpcOwnerConfig(second), `"test" {`, `"other" {`, 1)
	return vpcOwnerConfig(first) + other + securityGroupConfig(group, false) + fmt.Sprintf(`
resource %q "test" {
  vpc             = %s.%s.vpc
  security_groups = [%s.test.id]
}
`, vpcBindingType, clusterType, on, securityGroupType)
}

// A VPC has exactly one binding and the binding is named by its VPC, so
// pointing `vpc` at another VPC is another binding, never a change to the
// first. Destroying the first is a write, not a delete, so the replacement has
// to leave the VPC it moved off back on its default group alone.
func TestAccVPC_SecurityGroupsMovedToAnotherVPCReplacesTheBinding(t *testing.T) {
	t.Parallel()
	const first, second, group = "acc-move-first", "acc-move-second", "acc-move-filter"
	project := ownProject(t, "acc-bind-move")

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: stepsInProject(project, []resource.TestStep{
			{Config: vpcBindingMovedConfig(first, second, group, "test")},
			{
				Config:           vpcBindingMovedConfig(first, second, group, "other"),
				ConfigPlanChecks: expect(vpcBindingAddr, plancheck.ResourceActionReplace),
				Check: func(s *terraform.State) error {
					vpc, err := clusterVPC(project, first)
					if err != nil {
						return err
					}
					return checkVPCCarriesOnlyDefault(project, vpc)(s)
				},
			},
		}),
	})
}

// clusterVPC is the id of the VPC a cluster in project owns, found as the
// provider finds it, by the cluster's uid. The fake names it vpc-<cluster>,
// and a real API generates one.
func clusterVPC(project, cluster string) (string, error) {
	status, body, err := readFake("/v1/regions/" + accRegion + "/projects/" + project + "/compute/clusters/" + cluster)
	var c struct{ UID string }
	if err == nil && (status != http.StatusOK || json.Unmarshal(body, &c) != nil || c.UID == "") {
		err = fmt.Errorf("reading cluster %s answered %d: %s", cluster, status, body)
	}
	if err != nil {
		return "", err
	}
	status, body, err = readFake("/v1/regions/" + accRegion + "/projects/" + project + "/networking/vpcs?clusterId=" + c.UID)
	var page struct{ VPCs []struct{ ID string } }
	if err == nil && (status != http.StatusOK || json.Unmarshal(body, &page) != nil || len(page.VPCs) == 0) {
		err = fmt.Errorf("listing cluster %s's VPC answered %d: %s", cluster, status, body)
	}
	if err != nil {
		return "", err
	}
	return page.VPCs[0].ID, nil
}

// isDefaultGroupOfCluster checks an attribute names the default group of the
// VPC a cluster owns.
func isDefaultGroupOfCluster(project, cluster string) func(string) error {
	return func(value string) error {
		vpc, err := clusterVPC(project, cluster)
		if err != nil {
			return err
		}
		return isDefaultGroupOf(project, vpc)(value)
	}
}

// isUIDOfCluster checks an attribute holds the uid of the VPC a cluster owns.
func isUIDOfCluster(project, cluster string) func(string) error {
	return func(value string) error {
		vpc, err := clusterVPC(project, cluster)
		if err != nil {
			return err
		}
		return isUIDOf(project, vpc)(value)
	}
}

// setClusterVPCGroupsOutOfBand sets the groups of the VPC a cluster owns,
// through the API.
func setClusterVPCGroupsOutOfBand(t *testing.T, project, cluster string, groups []string) error {
	t.Helper()
	vpc, err := clusterVPC(project, cluster)
	if err != nil {
		return err
	}
	return setVPCGroupsOutOfBand(t, project, vpc, groups)
}

// checkClusterVPCHolds is checkVPCHolds on the VPC a cluster owns.
func checkClusterVPCHolds(project, cluster string, want ...string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		vpc, err := clusterVPC(project, cluster)
		if err != nil {
			return err
		}
		return checkVPCHolds(project, vpc, want...)(s)
	}
}

// checkVPCHolds asks the fake, not Terraform, what the VPC's binding is, in
// order, so a destroy that cleared it after the state was written shows.
func checkVPCHolds(project, vpc string, want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		status, body, err := readFake(vpcAPIPath(project, vpc))
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("reading %s answered %d", vpc, status)
		}
		var read struct {
			SecurityGroups []string `json:"securityGroups"`
		}
		if err := json.Unmarshal(body, &read); err != nil {
			return err
		}
		if strings.Join(read.SecurityGroups, ",") != strings.Join(want, ",") {
			return fmt.Errorf("%s holds %v, wanted %v", vpc, read.SecurityGroups, want)
		}
		return nil
	}
}

func TestAccVPC_PeeringMissingRemote(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const cluster, group = "acc-plan-near", "acc-plan-far"
	c := newCLIRun(t)
	local := vpcOwnerConfig(cluster)
	c.write(local)
	c.destroyOnCleanup()
	t.Cleanup(func() { c.write(local) })
	c.must("apply", "-auto-approve")

	t.Run("missing", func(t *testing.T) {
		const missing = "vpc-acc-never-created"
		c.write(peeringConfig(cluster, "acc-plan-peer", missing))
		out, code := c.runCode("plan", "-detailed-exitcode")
		if code != 2 || !strings.Contains(out, "Warning: Remote VPC not found") || !strings.Contains(out, missing) {
			t.Errorf("expected a plan warning naming the missing remote, got exit %d:\n%s", code, out)
		}
		if out, ok := c.run("apply", "-auto-approve"); ok || !strings.Contains(out, "Error: Remote VPC not found") || !strings.Contains(out, missing) {
			t.Errorf("expected the apply to refuse the missing remote, got %t:\n%s", ok, out)
		}
	})
	// The owner is being created in this plan. Both its computed VPC and
	// the literal id with an explicit dependency must be allowed.
	for _, remote := range []string{instanceGroupType + ".test.vpc", fmt.Sprintf("%q", "vpc-"+group)} {
		t.Run(remote, func(_ *testing.T) {
			c.write(local + instanceGroupConfig(group, 1) + fmt.Sprintf(`
resource %q "test" {
  id         = "acc-plan-peer"
  vpc        = "vpc-%s"
  remote_vpc = %s
  depends_on = [%s.test]
}
`, peeringType, cluster, remote, instanceGroupType))
			mustNotSay(t, "plan with a pending owner", c.must("plan"), "Remote VPC not found")
			c.must("apply", "-auto-approve")
			c.write(local)
			c.must("apply", "-auto-approve")
		})
	}
}

// Reuse even the protocol server across CLI commands. Only the first plan
// has an owner that could create the literal remote VPC.
func TestAccVPC_PendingOwnerIsScopedToOnePlan(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the remote VPC must be absent")
	server, err := protoV6[provider.ProviderTypeName]()
	if err != nil {
		t.Fatal(err)
	}
	const group = "acc-pending-remote"
	const peer = `
resource %q "test" {
  id         = "acc-pending-peer"
  vpc        = "vpc-acc-pending-local"
  remote_vpc = "vpc-%s"%s
}
`
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			provider.ProviderTypeName: func() (tfprotov6.ProviderServer, error) { return server, nil },
		},
		Steps: []resource.TestStep{
			{
				Config:             instanceGroupConfig(group, 1) + fmt.Sprintf(peer, peeringType, group, "\n  depends_on = ["+instanceGroupType+".test]"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// The VPC can disappear without a configuration change. The plan only warns so
				// destroy can proceed. Apply rejects the create.
				Config:             fmt.Sprintf(peer, peeringType, group, ""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config:      fmt.Sprintf(peer, peeringType, group, ""),
				ExpectError: regexp.MustCompile("(?s)Remote VPC not found.*vpc-" + group),
			},
		},
	})
}
