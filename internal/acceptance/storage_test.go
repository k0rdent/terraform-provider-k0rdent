package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var (
	fileStoreType  = provider.ResourceName("file_store")
	shareTypesType = provider.ResourceName("share_types")
	shareTypeType  = provider.ResourceName("share_type")
	fileStoreAddr  = fileStoreType + ".test"
	shareTypesAddr = "data." + shareTypesType + ".all"
	shareTypeAddr  = "data." + shareTypeType + ".one"
)

func fileStoreConfig(name, displayName string, capacity int, consumers string) string {
	return fileStoreConfigWithConsumerArgs(name, displayName, capacity, "  consumers = "+consumers)
}

func fileStoreConfigWithConsumerArgs(name, displayName string, capacity int, consumerArgs string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  display_name = %q
  share_type   = "general"
  capacity_gib = %d

%s
}
`, fileStoreType, name, displayName, capacity, consumerArgs)
}

const oneConsumer = `{
    "10.0.0.31" = { mount_path = "/mnt/datasets" }
  }`

const twoConsumers = `{
    "10.0.0.31" = { mount_path = "/mnt/datasets" }
    "10.0.0.32" = { mount_path = "/mnt/datasets" }
  }`

// The destroy is the point of this test, and it is the step that would fail
// without the detach: the platform refuses to delete a store that still lists
// consumers, so the resource has to empty them first. Validated by removing the
// detach and watching the destroy answer 409.
//
// The rest is the ordinary lifecycle, plus an expand, because capacity is the
// one mutable field with a rule attached.
func TestAccStorage_FileStore(t *testing.T) {
	t.Parallel()
	const name = "acc-datasets"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{
				Config: fileStoreConfig(name, "acceptance", 1024, twoConsumers),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(fileStoreAddr, "id", name),
					recordTestCheckResourceAttr(fileStoreAddr, "state", "active"),
					recordTestCheckResourceAttr(fileStoreAddr, "share_type", "general"),
					recordTestCheckResourceAttr(fileStoreAddr, "capacity_gib", "1024"),
					recordTestCheckResourceAttr(fileStoreAddr, "region", accRegion),
					recordTestCheckResourceAttr(fileStoreAddr, "project", accProject),
					recordTestCheckResourceAttr(fileStoreAddr, "consumers.%", "2"),
					// The defaults have to land in state, or the next plan
					// proposes setting them.
					recordTestCheckResourceAttr(fileStoreAddr, "consumers.10.0.0.31.type", "ipAddress"),
					recordTestCheckResourceAttr(fileStoreAddr, "consumers.10.0.0.31.access_level", "rw"),
					recordTestCheckResourceAttr(fileStoreAddr, "consumers.10.0.0.31.mount_path", "/mnt/datasets"),
					recordTestCheckResourceAttr(fileStoreAddr, "consumers.10.0.0.32.type", "ipAddress"),
					// `active` means the grant is enforced on the backing
					// storage, not merely recorded. That is the difference
					// between a host that can mount and one that cannot.
					recordTestCheckResourceAttr(fileStoreAddr, "consumer_status.%", "2"),
					recordTestCheckResourceAttr(fileStoreAddr, "consumer_status.10.0.0.31.state", "active"),
					recordTestCheckResourceAttr(fileStoreAddr, "consumer_status.10.0.0.31.resolved_addresses.#", "1"),
					recordTestCheckResourceAttrSet(fileStoreAddr, "etag"),
					// A tenant-facing location and an operator-only one, in no
					// declared order, so the assertion picks by the flag.
					recordTestCheckResourceAttr(fileStoreAddr, "export_locations.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs(fileStoreAddr, "export_locations.*", map[string]string{
						"preferred": "true",
						"protocol":  "nfs",
						"server":    "10.96.0.20",
					}),
					resource.TestCheckTypeSetElemNestedAttrs(fileStoreAddr, "export_locations.*", map[string]string{
						"admin_only": "true",
					}),
				),
			},
			{
				Config:   fileStoreConfig(name, "acceptance", 1024, twoConsumers),
				PlanOnly: true,
			},
			{
				// An expand and a rename in one apply, and a detach: dropping
				// an entry from the list is how a grant is revoked, because the
				// list is desired state rather than a patch.
				Config: fileStoreConfig(name, "renamed", 2048, oneConsumer),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(fileStoreAddr, "display_name", "renamed"),
					recordTestCheckResourceAttr(fileStoreAddr, "capacity_gib", "2048"),
					recordTestCheckResourceAttr(fileStoreAddr, "consumers.%", "1"),
					recordTestCheckResourceAttrSet(fileStoreAddr, "consumers.10.0.0.31.type"),
				),
			},
			{
				Config:   fileStoreConfig(name, "renamed", 2048, oneConsumer),
				PlanOnly: true,
			},
			{
				Config:            fileStoreConfig(name, "renamed", 2048, oneConsumer),
				ResourceName:      fileStoreAddr,
				ImportState:       true,
				ImportStateId:     name,
				ImportStateVerify: true,
				// `timeouts` is Terraform's own and `region`/`project` are
				// resolved from the provider block on a bare import id.
				ImportStateVerifyIgnore: []string{"timeouts", "region", "project"},
			},
			{
				Config:                  fileStoreConfig(name, "renamed", 2048, oneConsumer),
				ResourceName:            fileStoreAddr,
				ImportState:             true,
				ImportStateId:           accRegion + "/" + accProject + "/" + name,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
		},
	})
}

// A smaller size goes to the platform in place. Replacing the store for it
// would destroy the data it holds.
func TestAccStorage_FileStoreShrinksInPlace(t *testing.T) {
	t.Parallel()
	const name = "acc-shrink"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{
				Config: fileStoreConfig(name, "acceptance", 2048, oneConsumer),
			},
			{
				Config:           fileStoreConfig(name, "acceptance", 1024, oneConsumer),
				ConfigPlanChecks: expect(fileStoreAddr, plancheck.ResourceActionUpdate),
				Check:            recordTestCheckResourceAttr(fileStoreAddr, "capacity_gib", "1024"),
			},
		},
	})
}

// The class is fixed for the life of the store, so a change is a replacement
// rather than an update. Unlike a shrink, asking for a different class is
// asking for a different store.
func TestAccStorage_FileStoreShareTypeReplaces(t *testing.T) {
	t.Parallel()
	const name = "acc-class"

	config := func(class string, capacity int) string {
		return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  share_type   = %q
  capacity_gib = %d
}
`, fileStoreType, name, class, capacity)
	}

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{
				Config: config("general", 512),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(fileStoreAddr, "share_type", "general"),
					// A store nobody can mount is the intended default, and it
					// is also the shape whose destroy needs no detach.
					recordTestCheckResourceAttr(fileStoreAddr, "consumer_status.%", "0"),
				),
			},
			{
				// Refused without the permission: the store holds data.
				Config:      config("high-speed", 256),
				PlanOnly:    true,
				ExpectError: refusal("share_type", "file store"),
			},
			{
				// A new store, so a smaller capacity is not a shrink.
				Config:           permitReplace(t, config("high-speed", 256), fileStoreType),
				ConfigPlanChecks: expect(fileStoreAddr, plancheck.ResourceActionReplace),
				Check:            recordTestCheckResourceAttr(fileStoreAddr, "share_type", "high-speed"),
			},
		},
	})
}

// Every one of these is a 422 if it reaches the platform, which means a
// rejection partway through an approved apply. None of them makes a request.
func TestAccStorage_FileStoreConfigIsValidatedBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	store := func(consumers string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id           = "acc-validate"
  share_type   = "general"
  capacity_gib = 512
  consumers = %s
}
`, fileStoreType, consumers)
	}

	for _, tc := range []struct {
		name      string
		consumers string
		wantErr   *regexp.Regexp
	}{
		{
			name: "read-only is refused with the reason, not a bare rejection",
			consumers: `{
    "10.0.0.31" = {
      access_level = "ro"
    }
  }`,
			wantErr: regexp.MustCompile(`Only read-write access can be granted`),
		},
		{
			name: "an address entry has no interface to select",
			consumers: `{
    "10.0.0.31" = {
      network = { type = "ethernet" }
    }
  }`,
			wantErr: regexp.MustCompile(`no interface to select`),
		},
		{
			name: "a group entry has to name a fabric",
			consumers: `{
    "trainers" = {
      type = "instanceGroup"
    }
  }`,
			wantErr: regexp.MustCompile(`has to name a fabric`),
		},
		{
			name: "an InfiniBand interface has no MAC address",
			consumers: `{
    "trainers" = {
      type    = "instanceGroup"
      network = { type = "infiniband", mac_address = "aa:bb:cc:dd:ee:ff" }
    }
  }`,
			wantErr: regexp.MustCompile(`no MAC address`),
		},
		{
			name: "an Ethernet interface is not identified by a GUID",
			consumers: `{
    "trainers" = {
      type    = "instanceGroup"
      network = { type = "ethernet", guid = "0x0002c90300a1b2c3" }
    }
  }`,
			wantErr: regexp.MustCompile(`does not identify an Ethernet interface`),
		},
		{
			name: "one hardware identifier, not two",
			consumers: `{
    "trainers" = {
      type    = "instanceGroup"
      network = { type = "ethernet", mac_address = "aa:bb:cc:dd:ee:ff", guid = "0x0002c90300a1b2c3" }
    }
  }`,
			wantErr: regexp.MustCompile(`one hardware identifier, not two`),
		},
		{
			name: "an address key has to be a literal IPv4 address",
			consumers: `{
    "::ffff:10.0.0.31" = {}
  }`,
			wantErr: regexp.MustCompile(`not an IPv4 host address`),
		},
		{
			name: "an address key has to name one host",
			consumers: `{
    "0.0.0.0" = {}
  }`,
			wantErr: regexp.MustCompile(`not an IPv4 host address`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				Steps: []resource.TestStep{{
					Config:      store(tc.consumers),
					PlanOnly:    true,
					ExpectError: tc.wantErr,
				}},
			})
		})
	}
}

// The catalog is what makes a class id discoverable. Without it a configuration
// either hard-codes one, which is a 422 in the region that does not have it, or
// is handed one out of band.
func TestAccStorage_ShareTypeShareTypes(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
data %q "all" {}

data %q "one" {
  id = "general"
}
`, shareTypesType, shareTypeType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: config,
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(shareTypesAddr, "region", accRegion),
				recordTestCheckResourceAttrSet(shareTypesAddr, "share_types.0.id"),
				resource.TestCheckTypeSetElemAttr(shareTypesAddr, "ids.*", "general"),
				resource.TestCheckTypeSetElemAttr(shareTypesAddr, "ids.*", "high-speed"),
				recordTestCheckResourceAttr(shareTypeAddr, "id", "general"),
				// The capability map is the reason to read the catalog rather
				// than hard-code an id, so an empty one would make the data
				// source pointless even while it passed.
				recordTestCheckResourceAttrSet(shareTypeAddr, "capabilities.protocol"),
			),
		}},
	})
}

// A class that does not exist is an error, not an empty result: the store about
// to be planned against it has nowhere to provision from.
func TestAccStorage_ShareTypeNotFound(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
data %q "one" {
  id = "no-such-class"
}
`, shareTypeType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config:      config,
			ExpectError: regexp.MustCompile(`No such storage share type`),
		}},
	})
}

// checkStoreHasNoConsumers reads the store straight from the fake and asserts
// the grant list is empty, so the check is against the platform rather than
// Terraform's own state.
func checkStoreHasNoConsumers(name string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		status, body, err := readFake(fmt.Sprintf(
			"/v1/regions/"+accRegion+"/projects/"+accProject+"/storage/file-stores/%s", name))
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("reading %s answered %d, so the detach cannot be checked", name, status)
		}

		var read struct {
			Consumers []struct {
				Ref string `json:"ref"`
			} `json:"consumers"`
		}
		if err := json.Unmarshal(body, &read); err != nil {
			return err
		}
		if len(read.Consumers) != 0 {
			return fmt.Errorf("%s still lists %d consumer(s); the platform refuses to delete a "+
				"store anyone can mount, so the destroy would 409", name, len(read.Consumers))
		}
		return nil
	}
}

// Detaching every consumer through configuration empties the list upstream.
func TestAccStorage_FileStoreConsumersDetach(t *testing.T) {
	t.Parallel()
	const name = "acc-detach"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{
				Config: fileStoreConfig(name, "acceptance", 512, twoConsumers),
				Check:  recordTestCheckResourceAttr(fileStoreAddr, "consumers.%", "2"),
			},
			{
				Config: fileStoreConfig(name, "acceptance", 512, "{}"),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(fileStoreAddr, "consumers.%", "0"),
					checkStoreHasNoConsumers(name),
				),
			},
		},
	})
}

// The platform refuses the detach before a delete, like any update, while a
// capacity change is still settling its quota accounting, and says to retry
// shortly. The destroy sends it again rather than failing.
func TestAccStorage_FileStoreDestroyRetriesASettlingDetach(t *testing.T) {
	t.Parallel()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{Config: fileStoreConfig("acc-detach-settling", "acceptance fake-update-settling", 512, oneConsumer)},
		},
	})
}

// The three tests below drive the waiter's `failed` and unrecognised arms. An
// arm nothing exercises is a three-state waiter with extra lines.

// A store that settles `failed` fails the apply and names the reason, rather
// than polling until the timeout and reporting a wait that expired.
func TestAccStorage_FileStoreFailedIsReportedNotWaitedOut(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
resource %q "test" {
  id           = "acc-store-fails"
  display_name = "acceptance fake-settles-failed"
  share_type   = "general"
  capacity_gib = 512
}
`, fileStoreType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config:      config,
			ExpectError: regexp.MustCompile(`(?s)did not become active.*failed`),
		}},
	})
}

// A state the contract does not name stops the wait immediately and says which
// value it was. Waiting it out against a draft API turns a clear answer into a
// slow one, and guessing which known state it resembles puts an invented value
// in state.
func TestAccStorage_FileStoreUnrecognisedStateNamesTheValue(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
resource %q "test" {
  id           = "acc-store-unknown"
  display_name = "acceptance fake-settles-unknown"
  share_type   = "general"
  capacity_gib = 512
}
`, fileStoreType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: config,
			// Matched on the value rather than on the sentence around it.
			// Naming the value is the whole claim, and Terraform hard-wraps
			// diagnostic detail at the terminal width, so any phrase long
			// enough to be distinctive is also long enough to be split across
			// lines by the time it reaches here.
			ExpectError: regexp.MustCompile(`"quiescing"`),
		}},
	})
}

// groupStoreConfig is a store with one instance-group consumer and the group,
// at the given size.
func groupStoreConfig(store, group string, size int) string {
	return instanceGroupConfig(group, size) + fmt.Sprintf(`
resource %q "test" {
  id           = %q
  share_type   = "general"
  capacity_gib = 512

  consumers = {
    (%s.test.id) = {
      type    = "instanceGroup"
      network = { type = "ethernet" }
    }
  }
}
`, fileStoreType, store, instanceGroupType)
}

// A group that grows is repaired by the platform on its own, so the plan stays
// clean while the grant catches up to the new members.
func TestAccStorage_FileStoreRepairedGroupPlansNothing(t *testing.T) {
	t.Parallel()
	const group = "acc-trainers-repaired"
	status := "consumer_status." + group + "."

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{Config: groupStoreConfig("acc-repaired", group, 2)},
			{Config: groupStoreConfig("acc-repaired", group, 3)},
			{
				Config: groupStoreConfig("acc-repaired", group, 3),
				// Three workers and the control-plane host the platform adds.
				Check: recordTestCheckResourceAttr(fileStoreAddr, status+"resolved_addresses.#", "4"),
			},
		},
	})
}

// With repair off, a group that grew reports its grant `failed` with
// GROUP_MEMBERSHIP_DRIFTED while the old members can still mount. The apply
// that scaled it succeeds, the next plan proposes sending the entry again,
// which is the only way to reach the new members, and the plan after that is
// clean. A green plan here would leave them unable to mount.
func TestAccStorage_FileStoreDriftedGroupIsResolvedAgain(t *testing.T) {
	t.Parallel()
	const group = "acc-trainers-fake-drifts"
	status := "consumer_status." + group + "."
	grown := groupStoreConfig("acc-drifted", group, 3)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{
				Config: groupStoreConfig("acc-drifted", group, 2),
				Check:  recordTestCheckResourceAttr(fileStoreAddr, status+"state", "active"),
			},
			{
				// The store reads drift only after the group has grown, so
				// the plan after this apply is the one that reports it.
				Config:             grown,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: grown,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(fileStoreAddr, status+"state", "active"),
					// Three workers and the control-plane host the platform adds.
					recordTestCheckResourceAttr(fileStoreAddr, status+"resolved_addresses.#", "4"),
				),
			},
			{Config: grown, PlanOnly: true},
		},
	})
}

// A member the infrastructure service does not know cannot be vouched for, so
// the drift never clears and sending the entry again is refused. The apply has
// to land the rest of the change and stop proposing the re-send, or every
// later apply to the store fails.
func TestAccStorage_FileStoreUnresolvableDriftDoesNotBlockTheStore(t *testing.T) {
	t.Parallel()
	const group = "acc-trainers-fake-unknown-host"
	grown := groupStoreConfig("acc-unknown-host", group, 3)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{Config: groupStoreConfig("acc-unknown-host", group, 2)},
			{Config: grown, ExpectNonEmptyPlan: true},
			{Config: grown},
			{Config: grown, PlanOnly: true},
			{
				Config: strings.Replace(grown, "capacity_gib = 512", "capacity_gib = 1024", 1),
				Check:  recordTestCheckResourceAttr(fileStoreAddr, "capacity_gib", "1024"),
			},
		},
	})
}

// A group that is gone, or whose id now names a different group, is the one
// comparison verdict the contract calls pager-worthy. Sending the entry again
// would grant whatever the id names now, so the apply fails before it sends
// anything instead. The plan only warns, since the platform's report causes
// it, not the configuration. A replacement the configuration causes is still
// refused at plan, since its delete would come first.
func TestAccStorage_FileStoreUngrantableGroupFailsTheApply(t *testing.T) {
	t.Parallel()
	const group = "acc-trainers-fake-ungrantable"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{
				// The plan after this apply is the first to read the verdict,
				// and it plans the update the next apply refuses.
				Config:             groupStoreConfig("acc-ungrantable", group, 2),
				ExpectNonEmptyPlan: true,
			},
			{
				Config:      groupStoreConfig("acc-ungrantable", group, 2),
				ExpectError: regexp.MustCompile(`(?s)can no longer be granted.*nothing is sent`),
			},
			{
				// A replacement the configuration causes is refused at plan.
				Config: permitReplace(t, strings.Replace(groupStoreConfig("acc-ungrantable", group, 2), `share_type   = "general"`,
					`share_type   = "high-speed"`, 1), fileStoreType),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`can no longer be granted`),
			},
			{
				// Removing the entry is the fix, so it must plan.
				Config: instanceGroupConfig(group, 2) + fileStoreConfig("acc-ungrantable", "acceptance", 512, "{}"),
			},
		},
	})
}

// An ungrantable group doesn't stop `terraform destroy`, which runs a normal
// plan first.
func TestAccStorage_FileStoreUngrantableGroupDoesNotStopADestroy(t *testing.T) {
	t.Parallel()
	config := groupStoreConfig("acc-ungrantable-destroy", "acc-destroy-fake-ungrantable", 2)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{Config: config, ExpectNonEmptyPlan: true},
			{Config: config, Destroy: true},
		},
	})
}

// A day-2 change can fail while the store stays `active`, and the contract
// says to treat a reason on the store as terminal. The apply has to fail.
func TestAccStorage_FileStoreFailedExpansionFailsTheApply(t *testing.T) {
	t.Parallel()
	const name = "acc-expansion-fails"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{Config: fileStoreConfig(name, "acceptance fake-expansion-fails", 512, oneConsumer)},
			{
				// The destroy after this has to detach from a store whose
				// failed expansion keeps `reconciling` true for good.
				Config:      fileStoreConfig(name, "acceptance fake-expansion-fails", 1024, oneConsumer),
				ExpectError: regexp.MustCompile(`(?s)did not settle.*STORAGE_ERROR`),
			},
		},
	})
}

// A 422 on an update that also re-sends a drifted group is not necessarily
// about the group. Reading every 422 as the re-send's refusal reported a false
// warning and stopped proposing a re-send the platform never refused.
func TestAccStorage_FileStoreAnUnrelatedRefusalDoesNotSuppressDrift(t *testing.T) {
	t.Parallel()
	const group = "acc-ceiling-fake-drifts"
	config := func(size, capacity int) string {
		return strings.Replace(strings.Replace(groupStoreConfig("acc-ceiling", group, size),
			`share_type   = "general"`, `share_type   = "high-speed"`, 1),
			"capacity_gib = 512", fmt.Sprintf("capacity_gib = %d", capacity), 1)
	}

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{
			{Config: config(2, 512)},
			{Config: config(3, 512), ExpectNonEmptyPlan: true},
			{Config: config(3, 9000), ExpectError: regexp.MustCompile(`exceeds`)},
			{Config: config(3, 512), PlanOnly: true, ExpectNonEmptyPlan: true},
			{Config: config(3, 512)},
			{Config: config(3, 512), PlanOnly: true},
		},
	})
}

func TestAccStorage_FileStoreImportedWhileCreatingPlansCleanAfterApply(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-store-import-exports"
	c := newCLIRun(t)
	root := "/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores"
	if err := postFake(root, fmt.Sprintf(`{"id":%q,"displayName":%q,"shareType":"general","capacityGiB":10}`, name, createsSlowly)); err != nil {
		t.Fatal(err)
	}
	config := fileStoreConfigWithConsumerArgs(name, createsSlowly, 10, "")
	c.write(adopt(config, fileStoreType, name))
	c.destroyOnCleanup()
	c.must("plan", "-out=resume.tfplan")
	raw, err := c.command("show", "-json", "resume.tfplan").Output()
	if err != nil {
		t.Fatal(err)
	}
	changes := parsePlan(t, string(raw)).ResourceChanges
	if len(changes) != 1 || changes[0].Address != fileStoreAddr || !changes[0].Change.Actions.Update() ||
		resumePlanObject(t, changes[0].Change.Before)["state"] != "creating" {
		t.Fatalf("expected an update to an imported creating store, got %+v", changes)
	}
	c.must("apply", "resume.tfplan")
	// Inspect the saved state before a refresh can supply missing exports.
	var state tfjson.State
	if err := json.Unmarshal([]byte(c.must("show", "-json")), &state); err != nil {
		t.Fatal(err)
	}
	if state.Values == nil || state.Values.RootModule == nil || len(state.Values.RootModule.Resources) != 1 {
		t.Fatal("expected one imported store")
	}
	got := state.Values.RootModule.Resources[0].AttributeValues
	exports, exportsOK := got["export_locations"].([]any)
	preferred, preferredOK := got["preferred_export_location"].(map[string]any)
	if !exportsOK || !preferredOK || got["state"] != "active" || len(exports) != 2 || preferred["server"] != "10.96.0.20" || preferred["path"] != "/exports/"+name {
		t.Errorf("first apply: state=%v, export_locations=%v, preferred=%v", got["state"], exports, preferred)
	}
	if sent, err := fakeServed("PATCH", root+"/"+name); err != nil || sent != 0 {
		t.Errorf("pure resume sent %d PATCH requests: %v", sent, err)
	}
	c.write(config)
	c.must("plan", "-detailed-exitcode")
}
