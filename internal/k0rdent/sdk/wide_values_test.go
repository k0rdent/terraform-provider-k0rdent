package sdk_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestSDKTokenLifetimeStaysWide(t *testing.T) {
	const lifetime int64 = 4294967297
	const bearer = "fixture-bearer"
	var mints int
	client, err := sdk.New("https://example.test",
		k0rdent.WithCredential(k0rdent.NewAPIKeyCredential("fixture-key", nil)),
		k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			operation, _ := k0rdent.OperationIDFromContext(req.Context())
			switch operation {
			case "mintToken":
				req.Body.Close()
				mints++
				return sdkJSONReply(http.StatusOK, fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":%d}`, bearer, lifetime)), nil
			case "getCluster":
				if req.Header.Get("Authorization") != "Bearer "+bearer {
					return nil, fmt.Errorf("getCluster did not use the minted bearer")
				}
				return sdkJSONReply(http.StatusOK, `{"id":"example"}`), nil
			default:
				return nil, fmt.Errorf("unexpected operation: %q", operation)
			}
		})))
	if err != nil {
		t.Fatal(err)
	}
	t.Run("JSON grant", func(t *testing.T) {
		grant, err := sdk.NewAPIKeyGrant("fixture-key", nil)
		if err != nil {
			t.Fatal(err)
		}
		token, err := client.MintToken(t.Context(), grant)
		if err != nil || token.AccessToken != bearer || token.ExpiresIn != lifetime {
			t.Fatalf("mint returned a lifetime of %d, error = %v", token.ExpiresIn, err)
		}
	})
	t.Run("form grant", func(t *testing.T) {
		grant := k0rdent.MintTokenFormdataRequestBody{GrantType: "refresh_token", RefreshToken: new("fixture-refresh")}
		token, err := client.MintTokenWithFormData(t.Context(), grant)
		if err != nil || token.AccessToken != bearer || token.ExpiresIn != lifetime {
			t.Fatalf("form mint returned a lifetime of %d, error = %v", token.ExpiresIn, err)
		}
	})
	t.Run("automatic mint", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			before := mints
			for call := range 2 {
				if call == 1 {
					<-time.After(2 * time.Second)
				}
				if _, err := client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil); err != nil {
					t.Fatal(err)
				}
			}
			if got := mints - before; got != 1 {
				t.Fatalf("automatic mint ran %d times across two seconds, want one", got)
			}
		})
	})
}

func TestSDKWebhookCountersAndVersionsStayWide(t *testing.T) {
	id := uuid.New()
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		operation, _ := k0rdent.OperationIDFromContext(req.Context())
		switch operation {
		case "listWebhookDeliveries":
			return sdkJSONReply(http.StatusOK, `{"deliveries":[{"attempts":4294967297,"status":"failed","response_code":503}]}`), nil
		case "listWebhookSubscriptions":
			return sdkJSONReply(http.StatusOK, `{"subscriptions":[{"secret_version":4294967298,"consecutive_failures":4294967297},{"consecutive_failures":0},{}]}`), nil
		case "rotateWebhookSubscriptionSecret":
			return sdkJSONReply(http.StatusOK, `{"id":"`+id.String()+`","signing_secret":"fixture-secret",`+
				`"secret_version":4294967298,"previous_secret_expires_at":"2026-12-07T10:00:00Z","rotated_at":"2026-12-06T10:00:00Z"}`), nil
		default:
			return nil, fmt.Errorf("unexpected operation: %q", operation)
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	t.Run("deliveries", func(t *testing.T) {
		var count int
		for delivery, err := range client.AllWebhookDeliveries(t.Context(), id, nil) {
			count++
			if err != nil || delivery.Attempts != 4294967297 || delivery.ResponseCode == nil || *delivery.ResponseCode != 503 {
				t.Fatalf("delivery = %+v, error = %v", delivery, err)
			}
		}
		if count != 1 {
			t.Fatalf("got %d deliveries, want one", count)
		}
	})
	t.Run("subscriptions", func(t *testing.T) {
		page, err := client.ListWebhookSubscriptions(t.Context())
		if err != nil || len(page.Subscriptions) != 3 {
			t.Fatalf("subscriptions = %+v, error = %v", page, err)
		}
		first, zero, omitted := page.Subscriptions[0], page.Subscriptions[1], page.Subscriptions[2]
		if first.SecretVersion == nil || *first.SecretVersion != 4294967298 ||
			first.ConsecutiveFailures == nil || *first.ConsecutiveFailures != 4294967297 ||
			zero.ConsecutiveFailures == nil || *zero.ConsecutiveFailures != 0 || omitted.ConsecutiveFailures != nil {
			t.Fatalf("unexpected subscription fields: %+v", page.Subscriptions)
		}
	})
	t.Run("rotation", func(t *testing.T) {
		rotated, err := client.RotateWebhookSubscriptionSecret(t.Context(), id, nil)
		if err != nil || rotated.SecretVersion != 4294967298 {
			t.Fatalf("rotation version = %d, error = %v", rotated.SecretVersion, err)
		}
	})
}

func TestSDKProjectCredentialVersionStaysWide(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusOK, `{"id":"credential","currentVersion":4294967297,"scope":"project","state":"active","type":"ssh_public_key"}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	credential, err := client.GetProjectCredential(t.Context(), "us-texas-1", "demo", "credential")
	if err != nil || credential.Id == nil || *credential.Id != "credential" || credential.CurrentVersion != 4294967297 {
		t.Fatalf("credential = %+v, error = %v", credential, err)
	}
}

func TestSDKServiceAccountCredentialCountKeepsFieldPresence(t *testing.T) {
	const account = `{"id":"sa-demo","displayName":"SDK test","scope":"organization","scopeId":"org","status":"active","activeCredentialCount":0}`
	const omitted = `{"id":"sa-other","displayName":"SDK test","scope":"organization","scopeId":"org","status":"active"}`
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		operation, _ := k0rdent.OperationIDFromContext(req.Context())
		switch operation {
		case "getServiceAccount":
			return sdkJSONReply(http.StatusOK, account), nil
		case "listServiceAccounts":
			return sdkJSONReply(http.StatusOK, `{"serviceAccounts":[`+account+`,`+omitted+`],"offset":0,"limit":2,"totalCount":2}`), nil
		default:
			return nil, fmt.Errorf("unexpected operation: %q", operation)
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	observed, err := client.GetServiceAccount(t.Context(), "org", "sa-demo")
	count := observed.ActiveCredentialCount
	if err != nil || count == nil || *count != 0 {
		t.Fatalf("account = %+v, error = %v", observed, err)
	}
	page, err := client.ListServiceAccounts(t.Context(), "org", nil)
	if err != nil || len(page.ServiceAccounts) != 2 || page.ServiceAccounts[0].ActiveCredentialCount == nil ||
		*page.ServiceAccounts[0].ActiveCredentialCount != 0 || page.ServiceAccounts[1].ActiveCredentialCount != nil {
		t.Fatalf("accounts = %+v, error = %v", page, err)
	}
}

const wideInventoryInstanceID = "inst-0123456789abcdef0123456789abcdef"

func TestSDKInstanceInventoryStaysWide(t *testing.T) {
	const observation = `{"id":"` + wideInventoryInstanceID + `","inventory":{"cpu":{"model":"example","cores":4294967297},` +
		`"gpu":{"vramGiB":4294967298},"internalStorage":{"nvmeDeviceSizeGiB":4294967299},` +
		`"nics":{"ethernet":0},"ram":{"totalGiB":4294967300}}}`
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		operation, _ := k0rdent.OperationIDFromContext(req.Context())
		switch operation {
		case "getInstance":
			return sdkJSONReply(http.StatusOK, observation), nil
		case "executeInstancePowerAction":
			return sdkJSONReply(http.StatusAccepted, observation), nil
		case "listInstances":
			return sdkJSONReply(http.StatusOK, `{"instances":[`+observation+`],"offset":0,"limit":1,"totalCount":1}`), nil
		case "getInstanceGroup":
			return sdkJSONReply(http.StatusOK, `{"id":"wide","nodePools":[{"nodePool":"worker","desiredCount":1,`+
				`"instances":{"instances":[`+observation+`]}}]}`), nil
		case "getCluster":
			if req.URL.Query().Get("includeInstances") != "true" {
				return nil, fmt.Errorf("get cluster did not request instances")
			}
			if strings.HasSuffix(req.URL.Path, "/without-instances") {
				return sdkJSONReply(http.StatusOK, `{"id":"without-instances","nodePools":[{"id":"worker","nodeCount":1}]}`), nil
			}
			return sdkJSONReply(http.StatusOK, `{"id":"wide","nodePools":[{"id":"worker","nodeCount":1,`+
				`"instances":{"instances":[`+observation+`],"nextPageToken":"remaining"}},`+
				`{"id":"empty","nodeCount":0,"instances":{"instances":[]}}]}`), nil
		default:
			return nil, fmt.Errorf("unexpected operation: %q", operation)
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	const region, project = "us-texas-1", "demo"
	t.Run("get", func(t *testing.T) {
		instance, err := client.GetInstance(t.Context(), region, project, wideInventoryInstanceID, nil)
		checkWideInventory(t, instance, err)
	})
	t.Run("power action", func(t *testing.T) {
		instance, err := client.ExecuteInstancePowerAction(t.Context(), region, project, wideInventoryInstanceID, "powerOn")
		checkWideInventory(t, instance, err)
	})
	t.Run("list", func(t *testing.T) {
		page, err := client.ListInstances(t.Context(), region, project, nil)
		if err != nil || len(page.Instances) != 1 {
			t.Fatalf("instance page = %+v, error = %v", page, err)
		}
		checkWideInventory(t, page.Instances[0], nil)
	})
	t.Run("nested in a group", func(t *testing.T) {
		group, err := client.GetInstanceGroup(t.Context(), region, project, "wide", nil)
		if err != nil || len(group.NodePools) != 1 || group.NodePools[0].Instances == nil || len(group.NodePools[0].Instances.Instances) != 1 {
			t.Fatalf("group = %+v, error = %v", group, err)
		}
		checkWideInventory(t, group.NodePools[0].Instances.Instances[0], nil)
	})
	t.Run("nested in a cluster", func(t *testing.T) {
		cluster, err := client.GetCluster(t.Context(), region, project, "wide", &k0rdent.GetClusterParams{IncludeInstances: new(true)})
		if err != nil {
			t.Fatal(err)
		}
		if len(cluster.NodePools) != 2 {
			t.Fatalf("cluster pools = %+v", cluster.NodePools)
		}
		worker, empty := cluster.NodePools[0].Instances, cluster.NodePools[1].Instances
		if worker == nil || worker.Instances == nil || len(*worker.Instances) != 1 ||
			worker.NextPageToken == nil || *worker.NextPageToken != "remaining" {
			t.Fatalf("worker instance page = %+v", worker)
		}
		if empty == nil || empty.Instances == nil || *empty.Instances == nil || len(*empty.Instances) != 0 {
			t.Fatalf("empty instance page = %+v", empty)
		}
		checkWideInventory(t, (*worker.Instances)[0], nil)
	})
	t.Run("omitted cluster inventory", func(t *testing.T) {
		cluster, err := client.GetCluster(t.Context(), region, project, "without-instances", &k0rdent.GetClusterParams{IncludeInstances: new(true)})
		if err != nil || len(cluster.NodePools) != 1 || cluster.NodePools[0].Instances != nil {
			t.Fatalf("cluster = %+v, error = %v", cluster, err)
		}
	})
}

func checkWideInventory(t *testing.T, instance sdk.Instance, err error) {
	t.Helper()
	if err != nil || instance.Id == nil || *instance.Id != wideInventoryInstanceID {
		t.Fatalf("instance = %+v, error = %v", instance, err)
	}
	inventory := instance.Inventory
	if inventory == nil || inventory.CPU == nil || inventory.CPU.Model == nil || *inventory.CPU.Model != "example" ||
		inventory.CPU.Cores == nil || *inventory.CPU.Cores != 4294967297 ||
		inventory.GPU == nil || inventory.GPU.VramGiB == nil || *inventory.GPU.VramGiB != 4294967298 ||
		inventory.InternalStorage == nil || inventory.InternalStorage.NVMeDeviceSizeGiB == nil || *inventory.InternalStorage.NVMeDeviceSizeGiB != 4294967299 ||
		inventory.NICs == nil || inventory.NICs.Ethernet == nil || *inventory.NICs.Ethernet != 0 || inventory.NICs.Infiniband != nil ||
		inventory.RAM == nil || inventory.RAM.TotalGiB == nil || *inventory.RAM.TotalGiB != 4294967300 {
		t.Fatalf("inventory = %+v", inventory)
	}
}
