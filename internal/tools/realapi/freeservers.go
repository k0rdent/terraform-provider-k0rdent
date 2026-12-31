package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
)

const (
	capacityURL   = "REAL_API_PROMETHEUS_URL"
	capacityPools = "REAL_API_CAPACITY_POOLS"
)

// freeServers returns a reader of the servers that are free for this run's
// cluster type, or nil without the settings it needs.
func freeServers() func(context.Context) (int64, error) {
	if os.Getenv(poolcapacity.SourceSetting) != "" {
		return func(ctx context.Context) (int64, error) {
			pool, _, err := poolcapacity.ReadReservation(ctx, os.Getenv, nil)
			return pool.Free, err
		}
	}
	if os.Getenv(capacityURL) == "" || os.Getenv(capacityPools) == "" {
		return nil
	}
	var machines []string // read once, since every wait asks again
	return func(ctx context.Context) (int64, error) {
		if machines == nil {
			var err error
			if machines, err = clusterMachines(ctx); err != nil {
				return 0, err
			}
		}
		return freeFor(ctx, machines)
	}
}

// clusterMachines are the machine types of the cluster type's node pools.
func clusterMachines(ctx context.Context) ([]string, error) {
	api, err := k0rdent.New(os.Getenv("K0RDENT_ENDPOINT"), k0rdent.WithTimeout(15*time.Second), k0rdent.WithCredential(
		k0rdent.NewServiceAccountCredential(os.Getenv("K0RDENT_CLIENT_ID"), os.Getenv("K0RDENT_CLIENT_SECRET"), nil)))
	if err != nil {
		return nil, errors.New("reading free servers needs a valid K0RDENT_ENDPOINT")
	}
	id := os.Getenv("REAL_API_CLUSTER_TYPE")
	result, err := api.GetClusterTypeWithResponse(ctx, os.Getenv("K0RDENT_REGION"), id, nil)
	if err != nil || result.JSON200 == nil {
		return nil, fmt.Errorf("could not read the machine types of cluster type %q", id)
	}
	var machines []string
	for _, pool := range result.JSON200.NodePools {
		if name := path.Base(pool.MachineType); !slices.Contains(machines, name) {
			machines = append(machines, name)
		}
	}
	if len(machines) == 0 {
		return nil, fmt.Errorf("cluster type %q has no node pool", id)
	}
	return machines, nil
}

// freeFor returns the smallest free count across the required machine types.
// Any type may be needed, so adding counts across types would overstate
// capacity.
func freeFor(ctx context.Context, machines []string) (int64, error) {
	pools, err := poolcapacity.ParsePools(os.Getenv("K0RDENT_REGION"), os.Getenv(capacityPools))
	if err != nil {
		return 0, err
	}
	reader, err := poolcapacity.New(os.Getenv(capacityURL), os.Getenv("REAL_API_PROMETHEUS_TOKEN"))
	if err != nil {
		return 0, err
	}
	least := int64(math.MaxInt64)
	for _, machine := range machines {
		own := slices.DeleteFunc(slices.Clone(pools), func(p poolcapacity.Pool) bool { return p.MachineType != machine })
		if len(own) != 1 {
			return 0, fmt.Errorf("%s names %d pools for machine type %s, want one", capacityPools, len(own), machine)
		}
		n, err := reader.Free(ctx, own[0], time.Now().Unix())
		if err != nil {
			return 0, fmt.Errorf("free servers of %s: %w", machine, err)
		}
		least = min(least, n)
	}
	return least, nil
}
