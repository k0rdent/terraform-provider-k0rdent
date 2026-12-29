package realapi

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

// HardwareSweepNames points to this release's private, append-only list.
// Each process writes a complete kind and ID before submitting the create.
const HardwareSweepNames = "HARDWARE_SWEEP_NAMES"

func RecordHardwareName(list SweepList, kind, id string) error {
	if list.Path == "" {
		return nil
	}
	if !scopeProjectID.MatchString(id) {
		return errors.New("invalid hardware sweep name")
	}
	return appendSweepLine(list, kind, id)
}

// RecordWalkthroughNames mirrors the IDs of the hardware walkthroughs.
// The previous release gave its store an explicit ID. The current one
// derives it from the token in full/main.tf.
func RecordWalkthroughNames(list SweepList, dir string, f walkthrough.Tfvars) error {
	if list.Path == "" {
		return nil
	}
	prefix, ok := f.Values["prefix"].(string)
	if !ok || prefix == "" {
		return errors.New("missing hardware walkthrough prefix")
	}
	var errs []error
	for _, o := range walkthroughObjects(dir, prefix+"-walkthrough", f) {
		errs = append(errs, RecordHardwareName(list, o.kind, o.id))
	}
	return errors.Join(errs...)
}

// madeObject is one object of a walkthrough, under its parent where the API
// nests it: a subnet in a network, a peering in a VPC.
type madeObject struct{ kind, parent, id string }

const (
	objectCluster       = "cluster"
	objectGroup         = "instance group"
	objectNetwork       = "network"
	objectSubnet        = "subnet"
	objectSecurityGroup = "security group"
	objectPeering       = "VPC peering"
	objectFileStore     = "file store"
	objectVPC           = "VPC"
)

func walkthroughObjects(dir, name string, f walkthrough.Tfvars) []madeObject {
	switch dir {
	case "cluster":
		return []madeObject{{objectCluster, "", name}}
	case "network":
		return []madeObject{{objectNetwork, "", name}, {objectSubnet, name, name}, {objectSecurityGroup, "", name}}
	case "full", fullEverything:
	default:
		return nil
	}
	objects := []madeObject{{objectCluster, "", name}, {objectNetwork, "", name}, {objectSecurityGroup, "", name},
		{objectSubnet, name, name + "-nodes"}, {objectSubnet, name, name + "-storage"}}
	if f.Everything && (!f.OnlyBuild || f.Build["instance_group"]) {
		objects = append(objects, madeObject{objectGroup, "", name + "-hosts"},
			madeObject{objectPeering, "", name + "-to-hosts"}, madeObject{objectPeering, "", name + "-to-cluster"})
	}
	if f.OnlyBuild {
		if f.Build["file_store"] {
			id := recovery.DeriveCreateID(getenv("PROJECT"), getenv("REGION"), recovery.KindFileStore, name+"-file-store")
			objects = append(objects, madeObject{objectFileStore, "", id})
		}
	} else if enabled, ok := f.Build["file_store"]; f.Everything && (!ok || enabled) {
		objects = append(objects, madeObject{objectFileStore, "", name})
	}
	return objects
}

// objectsInState adds what only the platform names: each owned VPC, the
// peerings in it, and a file store under the ID it came back with.
func objectsInState(m jsonModule) []madeObject {
	kinds := map[string]struct{ kind, parent string }{
		resourceName("kubernetes_cluster"): {objectCluster, ""}, resourceName("instance_group"): {objectGroup, ""},
		resourceName("network"): {objectNetwork, ""}, resourceName("subnet"): {objectSubnet, "network"},
		resourceName("security_group"): {objectSecurityGroup, ""}, resourceName("file_store"): {objectFileStore, ""},
		resourceName("vpc_peering"): {objectPeering, "vpc"},
	}
	var objects []madeObject
	for _, r := range m.Resources {
		text := func(name string) string {
			value, ok := r.Values[name].(string)
			if !ok {
				return ""
			}
			return value
		}
		kind, known := kinds[r.Type]
		if r.Mode != "managed" || !known || text("id") == "" {
			continue
		}
		objects = append(objects, madeObject{kind.kind, text(kind.parent), text("id")})
		if vpc := text("vpc"); vpc != "" {
			objects = append(objects, madeObject{objectVPC, "", vpc})
		}
	}
	for _, child := range m.ChildModules {
		objects = append(objects, objectsInState(child)...)
	}
	return objects
}

// remember keeps every object a walkthrough made or meant to make, so the last
// check can ask for each one by its exact ID.
func (w walkthroughRun) remember(name, dir string, f walkthrough.Tfvars) {
	if w.mode != hwReal || !w.hw.claim {
		return
	}
	objects := walkthroughObjects(name, w.prefix+"-walkthrough", f)
	if state, err := showState(w.runner, dir); err == nil {
		objects = append(objects, objectsInState(state.Values.RootModule)...)
	}
	for _, o := range objects {
		if !slices.Contains(w.hw.made, o) {
			w.hw.made = append(w.hw.made, o)
		}
	}
}

// stillThere reads each remembered object by its exact ID.
func (hw *hwRun) stillThere(ctx context.Context) (left, unread []string) {
	api, err := hw.reader()
	if err != nil {
		return nil, []string{"could not read the landscape: no client"}
	}
	for _, o := range hw.made {
		if o.kind == objectPeering && o.parent == "" {
			continue // the state names its VPC, and without one it was never made
		}
		_, err := get(ctx, o.read(api, hw.region, hw.project))
		var answer *k0rdent.APIError
		switch {
		case err == nil:
			left = append(left, o.kind+" "+o.id)
		case !errors.As(err, &answer) || !answer.IsServiceNotFound():
			unread = append(unread, "could not read "+o.kind+" "+o.id)
		}
	}
	return left, unread
}

func (o madeObject) read(api *k0rdent.ClientWithResponses, region, project string) func(context.Context) (*http.Response, error) {
	return func(ctx context.Context) (*http.Response, error) {
		switch o.kind {
		case objectCluster:
			return api.GetCluster(ctx, region, project, o.id, nil)
		case objectGroup:
			return api.GetInstanceGroup(ctx, region, project, o.id, nil)
		case objectNetwork:
			return api.GetNetwork(ctx, region, project, o.id)
		case objectSubnet:
			return api.GetSubnet(ctx, region, project, o.parent, o.id)
		case objectSecurityGroup:
			return api.GetSecurityGroup(ctx, region, project, o.id)
		case objectFileStore:
			return api.GetFileStore(ctx, region, project, o.id)
		case objectVPC:
			return api.GetVPC(ctx, region, project, o.id)
		case objectPeering:
			return api.GetVPCPeering(ctx, region, project, o.parent, o.id)
		default:
			return nil, fail("no read for a %s", o.kind)
		}
	}
}
