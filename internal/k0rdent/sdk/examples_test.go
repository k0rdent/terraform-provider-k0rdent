package sdk_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

const (
	region      = "us-texas-1"
	project     = "demo"
	clusterID   = "example"
	clusterType = "/v1/regions/us-texas-1/compute/cluster-types/cpu-general"
)

func Example_quickStart() {
	server, err := fake.New(fake.Options{})
	if err != nil {
		log.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)),
		k0rdent.WithTransport(server),
	)
	if err != nil {
		log.Fatal(err)
	}
	page, err := client.ListRegions(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	for _, region := range page.Regions {
		fmt.Println(region.Id)
	}

	// Output:
	// global
	// us-texas-1
}

func Example_createCluster() {
	client, err := exampleClient(0)
	if err != nil {
		fmt.Println(err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cluster, err := client.CreateCluster(ctx, region, project, sdk.NewNamedClusterCreateRequest(clusterID, clusterType))
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(cluster.Id)

	// Output: example
}

func Example_waitForCluster() {
	client, err := exampleClient(0)
	if err != nil {
		fmt.Println(err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := seedExampleClusters(ctx, client, clusterID); err != nil {
		fmt.Println(err)
		return
	}

	cluster, err := client.WaitForCluster(ctx, region, project, clusterID, 10*time.Millisecond)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(cluster.Id, *cluster.State)

	// Output: example active
}

func Example_listClusters() {
	client, err := exampleClient(0)
	if err != nil {
		fmt.Println(err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := seedExampleClusters(ctx, client, "first", "second", "third"); err != nil {
		fmt.Println(err)
		return
	}

	params := &k0rdent.ListClustersParams{Limit: new(k0rdent.PageLimit(2))}
	for cluster, err := range client.AllClusters(ctx, region, project, params) {
		if err != nil {
			fmt.Println(err)
			return
		}
		fmt.Println(cluster.Id)
	}

	// Output:
	// first
	// second
	// third
}

func Example_handleAPIError() {
	client, err := exampleClient(0)
	if err != nil {
		fmt.Println(err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err = client.GetCluster(ctx, region, project, "missing", nil)
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		fmt.Printf("HTTP %d (request %s)\n", apiErr.StatusCode, apiErr.RequestID)
	}

	// Output: HTTP 404 (request fake-request-id)
}

func Example_renewTokenDuringWait() {
	client, err := exampleClient(time.Second)
	if err != nil {
		fmt.Println(err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := seedExampleClusters(ctx, client, clusterID); err != nil {
		fmt.Println(err)
		return
	}

	cluster, err := client.WaitForCluster(ctx, region, project, clusterID, time.Second)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(cluster.Id, *cluster.State)

	// Output: example active
}

func ExampleClient_AllAddressPools() {
	server, err := fake.New(fake.Options{})
	if err != nil {
		log.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)),
		k0rdent.WithTransport(server),
	)
	if err != nil {
		log.Fatal(err)
	}
	params := &k0rdent.ListAddressPoolsParams{Offset: new(k0rdent.Offset(0)), Limit: new(k0rdent.Limit(1))}
	for pool, err := range client.AllAddressPools(context.Background(), "us-texas-1", params) {
		if err != nil {
			log.Fatal(err)
		}
		if pool.Id == nil {
			log.Fatal("address pool has no ID")
		}
		fmt.Println(*pool.Id)
		break
	}

	// Output: tenant
}

func exampleClient(tokenLifetime time.Duration) (*sdk.Client, error) {
	server, err := fake.New(fake.Options{TokenLifetime: tokenLifetime})
	if err != nil {
		return nil, err
	}
	id, secret := server.ServiceAccount()
	return sdk.New(server.Endpoint(),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)),
		k0rdent.WithTransport(server),
	)
}

func seedExampleClusters(ctx context.Context, client *sdk.Client, ids ...string) error {
	for _, id := range ids {
		request := sdk.NewClusterCreateRequest(clusterType)
		request.Id = &id
		_, err := client.CreateCluster(ctx, region, project, request)
		if err != nil {
			return err
		}
	}
	return nil
}
