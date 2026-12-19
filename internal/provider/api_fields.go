package provider

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// ErrorDetail metadata is free-form in the contract. Read explicit field
// members only, including those on a rejection that uses a bare envelope.
type apiFieldReport struct {
	Field   string `json:"field"`
	Details []struct {
		Field    string `json:"field"`
		Metadata struct {
			Field string `json:"field"`
		} `json:"metadata"`
	} `json:"details"`
}

func rejectedAPIFields(apiErr *k0rdent.APIError) []string {
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
	default:
		return nil
	}
	var body struct {
		apiFieldReport
		Error apiFieldReport `json:"error"`
	}
	if json.Unmarshal(apiErr.Body, &body) != nil {
		return nil
	}
	var fields []string
	for _, report := range []apiFieldReport{body.Error, body.apiFieldReport} {
		fields = appendAPIField(fields, report.Field)
		for _, detail := range report.Details {
			fields = appendAPIField(fields, detail.Field)
			fields = appendAPIField(fields, detail.Metadata.Field)
		}
	}
	return fields
}

func appendAPIField(fields []string, field string) []string {
	if field == "" || slices.Contains(fields, field) {
		return fields
	}
	return append(fields, field)
}

// Each listed operation submits settings for one resource. Match only exact
// wire field names that correspond to a single configurable attribute.
func submitAttribute(operation, field string) (path.Path, bool) {
	attribute, ok := submitFields[operation][field]
	if !ok {
		return path.Empty(), false
	}
	result := path.Empty()
	for name := range strings.SplitSeq(attribute, ".") {
		result = result.AtName(name)
	}
	return result, true
}

var submitFields = map[string]map[string]string{
	operationCreateCluster: {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "tags": "tags",
		"clusterType": nameClusterType, fieldNodePools: nameNodePool, "storage": nameStorageCeiling, "storage.ceilingGiB": nameStorageCeiling,
		fieldSecurityGroups: nameSecurityGroups, "kubernetesVersion": "kubernetes_version",
		"sshAccess": nameSSHAccess,
	},
	"updateCluster": {
		fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "tags": "tags",
		"storage": nameStorageCeiling, "storage.ceilingGiB": nameStorageCeiling, fieldSecurityGroups: nameSecurityGroups,
		"kubernetesVersion": "kubernetes_version",
	},
	"scaleCluster":   {fieldNodePools: nameNodePool},
	"upgradeCluster": {"clusterTypeVersionId": nameClusterType},
	operationCreateInstanceGroup: {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription,
		"clusterType": nameClusterType, fieldNodePools: nameNodePool, "sshAccess": nameSSHAccess,
	},
	"updateInstanceGroup": {fieldDisplayName: nameDisplayName, nameDescription: nameDescription},
	"scaleInstanceGroup":  {fieldNodePools: nameNodePool},
	operationCreateNetwork: {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "tags": "tags",
		"evpn": nameEVPNFabric, "infiniband": nameInfiniBandFabric, "nvlink": nameNVLinkFabric,
		"evpn.type": "evpn.service_type", "vlan.id": "evpn.vlan_id", "mtu": "evpn.mtu",
		"dhcpEnabled": "evpn.dhcp_enabled", "dnsServers": "evpn.dns_servers",
		"infiniband.partition": "infiniband.partition", "infiniband.pkey": "infiniband.pkey",
		"nvlink.partition": "nvlink.partition",
	},
	"updateNetwork": {fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "tags": "tags"},
	operationCreateSubnet: {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription,
		"addressPool": nameAddressPool, "prefixLength": namePrefixLength, "allocateGateway": "allocate_gateway",
		"excludeRanges": "exclude_ranges",
	},
	operationCreateProjectInOrg: {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "region": nameRegion,
	},
	"updateProjectInOrg": {fieldDisplayName: nameDisplayName, nameDescription: nameDescription},
	"createSecurityGroup": {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "tags": "tags",
	},
	"updateSecurityGroup": {fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "tags": "tags"},
	operationCreateVPCPeering: {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "tags": "tags",
		"remoteVpc": "remote_vpc",
	},
	"setVPCSecurityGroups": {fieldSecurityGroups: nameSecurityGroups},
	"createFileStore": {
		"id": "id", fieldDisplayName: nameDisplayName, nameDescription: nameDescription,
		"shareType": nameShareType, "capacityGiB": "capacity_gib", nameConsumers: nameConsumers,
	},
	operationUpdateFileStore: {
		fieldDisplayName: nameDisplayName, nameDescription: nameDescription, "shareType": nameShareType,
		"capacityGiB": "capacity_gib", nameConsumers: nameConsumers,
	},
	"createWebhookSubscription":       {"url": "url", nameEventTypes: nameEventTypes, fieldSecret: nameSecretWO},
	"rotateWebhookSubscriptionSecret": {fieldSecret: nameSecretWO, "overlap": "rotation_overlap"},
}
