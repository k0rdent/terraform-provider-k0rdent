package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// usage lists project clusters before and after reading quota usage. It counts
// only clusters present in both lists so a cluster deleted between reads can't
// mask another cluster's usage. The sweep list identifies clusters created by
// the run. With reserved capacity the project list supplies the usage count.
func (d *hardwareReleaseDriver) usage(ctx context.Context) (projectUsage, error) {
	u := projectUsage{at: time.Now()}
	_, project, err := hardwareQuotaScope(d.do)
	if err != nil {
		return u, settingsError{err}
	}
	api, err := d.client()
	if err != nil {
		return u, settingsError{errors.New("the project's usage needs a valid API endpoint")}
	}
	before, err := d.projectClusters(ctx, api, project)
	if err != nil {
		return u, err
	}
	after := before
	if d.do[poolcapacity.SourceSetting] == "" {
		quota, quotaErr := d.readQuota(ctx)
		if quotaErr != nil {
			return u, quotaErr
		}
		u.used, u.shared = quota.Used, quota.Shared()
		after, err = d.projectClusters(ctx, api, project)
		if err != nil {
			return u, err
		}
	} else {
		var used int64
		for _, nodes := range before {
			used += nodes
		}
		u.used = &used
	}
	made, err := d.madeClusters()
	if err != nil {
		return u, err
	}
	for uid, nodes := range after {
		if was, ok := before[uid]; ok {
			u.clusters = append(u.clusters, projectCluster{uid: uid, nodes: min(was, nodes), foreign: made != nil && !made[uid]})
		}
	}
	return u, nil
}

// madeClusters are the UIDs in the answers to this run's creates, or nil if it
// keeps no list.
func (d *hardwareReleaseDriver) madeClusters() (map[string]bool, error) {
	path := d.do[realapi.HardwareSweepNames]
	if path == "" {
		return nil, nil
	}
	list, err := realapi.ReadHardwareSweep(path, d.do[realapi.HardwareSweepRun], d.do["K0RDENT_ENDPOINT"])
	if err != nil {
		return nil, fmt.Errorf("read which clusters the run made: %w", err)
	}
	made := map[string]bool{}
	for o := range list.Made {
		if o.Kind == "cluster" {
			made[o.UID] = true
		}
	}
	return made, nil
}

// projectClusters lists the nodes of every cluster in the project by its UID.
func (d *hardwareReleaseDriver) projectClusters(ctx context.Context, api *k0rdent.ClientWithResponses, project string) (map[string]int64, error) {
	params := k0rdent.ListClustersParams{Offset: new(k0rdent.Offset), Limit: new(k0rdent.Limit(100)), IncludeTotal: new(true)}
	clusters := map[string]int64{}
	for {
		result, err := api.ListClustersWithResponse(ctx, d.do["K0RDENT_REGION"], project, &params)
		if err != nil {
			return nil, fmt.Errorf("list the project's clusters: %w", err)
		}
		page := result.JSON200
		if page == nil {
			return nil, fmt.Errorf("list the project's clusters: HTTP %d", result.StatusCode())
		}
		if page.TotalCount == nil || page.Offset != nil && *page.Offset != *params.Offset {
			return nil, errors.New("unexpected page of the project's clusters")
		}
		if err := countClusters(clusters, page.Clusters); err != nil {
			return nil, err
		}
		next := int64(*params.Offset) + int64(len(page.Clusters))
		if next >= *page.TotalCount {
			return clusters, nil
		}
		if len(page.Clusters) == 0 || !setPageOffset(params.Offset, next) {
			return nil, errors.New("incomplete list of the project's clusters")
		}
	}
}

// countClusters adds the nodes that the quota counts for each cluster. It gives
// a failed create's nodes back although the cluster stays.
func countClusters(clusters map[string]int64, page []k0rdent.Cluster) error {
	for _, cluster := range page {
		if cluster.Uid == nil || cluster.State == nil {
			return fmt.Errorf("the project's cluster %s has no UID or no state", cluster.Id)
		}
		uid := cluster.Uid.String()
		if _, ok := clusters[uid]; ok {
			return fmt.Errorf("the project's cluster %s is listed twice", cluster.Id)
		}
		var nodes int64
		for _, pool := range cluster.NodePools {
			nodes += int64(pool.NodeCount)
		}
		switch *cluster.State {
		case k0rdent.ClusterStateDeleted:
			continue
		case k0rdent.ClusterStateFailed:
			nodes = 0
		case k0rdent.ClusterStateDeleting:
			nodes = max(nodes, 1) // it's still there, whatever its pools say
		}
		clusters[uid] = nodes
	}
	return nil
}
