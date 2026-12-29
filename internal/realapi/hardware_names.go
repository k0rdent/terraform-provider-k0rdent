package realapi

import (
	"errors"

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
