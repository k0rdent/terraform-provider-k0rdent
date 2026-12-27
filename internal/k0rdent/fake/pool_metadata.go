package fake

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	labelPrefixPattern  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`)
	labelNamePattern    = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
	labelValuePattern   = regexp.MustCompile(`^([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$`)
	reservedKeyPattern  = regexp.MustCompile(`^([^/]*\.)?(kubernetes\.io|k8s\.io)/`)
	kubeletKeyPattern   = regexp.MustCompile(`^([^/]*\.)?(kubelet|node)\.kubernetes\.io/`)
	wellKnownKeyPattern = regexp.MustCompile(
		`^(kubernetes\.io/(hostname|os|arch)|beta\.kubernetes\.io/(os|arch|instance-type)|` +
			`topology\.kubernetes\.io/(zone|region)|failure-domain\.beta\.kubernetes\.io/(zone|region))$`)
)

const (
	maxNodeLabels = 64
	maxNodeTaints = 32
)

var taintEffects = map[string]bool{"NoSchedule": true, "PreferNoSchedule": true, "NoExecute": true}

func kubeletMaySetLabel(key string) bool {
	return !reservedKeyPattern.MatchString(key) ||
		kubeletKeyPattern.MatchString(key) || wellKnownKeyPattern.MatchString(key)
}

func qualifiedKeyError(field, key string) string {
	prefix, name, hasPrefix := strings.Cut(key, "/")
	if !hasPrefix {
		name = key
	} else if prefix == "" || len(prefix) > 253 || !labelPrefixPattern.MatchString(prefix) {
		return fmt.Sprintf("%s key %q: the prefix before \"/\" must be a lowercase DNS subdomain of at most 253 characters", field, key)
	}
	if !labelNamePattern.MatchString(name) {
		return fmt.Sprintf("%s key %q: the name must be 1-63 characters of letters, digits, '-', '_' or '.', starting and ending with a letter or digit", field, key)
	}
	return ""
}

func machineReservedLabel(key string) bool {
	return strings.HasPrefix(key, "cluster.x-k8s.io/") || strings.HasPrefix(key, "topology.cluster.x-k8s.io/") ||
		key == "machine-template-hash" || key == "ufo.mirantis.com/networkbundle"
}

func machineReservedTaint(key string) bool {
	switch key {
	case "node-role.kubernetes.io/master", "node.cluster.x-k8s.io/uninitialized", "node.cluster.x-k8s.io/outdated-revision":
		return true
	case "node.kubernetes.io/out-of-service":
		return false
	}
	return strings.HasPrefix(key, "node.kubernetes.io/") || strings.HasPrefix(key, "node.cloudprovider.kubernetes.io/")
}

func machineReservedSchedulingKey(metadata fakePoolMetadata) string {
	for _, key := range sortedMapKeys(metadata.labels) {
		if machineReservedLabel(key) {
			return key
		}
	}
	for _, taint := range metadata.taints {
		if machineReservedTaint(taint.Key) {
			return taint.Key
		}
	}
	return ""
}

func validateNodeLabels(field string, labels map[string]string) string {
	if len(labels) > maxNodeLabels {
		return fmt.Sprintf("%s: at most %d labels, got %d", field, maxNodeLabels, len(labels))
	}
	for _, key := range sortedMapKeys(labels) {
		if msg := qualifiedKeyError(field, key); msg != "" {
			return msg
		}
		if machineReservedLabel(key) {
			return fmt.Sprintf("%s key %q: reserved on the pool's machines", field, key)
		}
		if !kubeletMaySetLabel(key) {
			return fmt.Sprintf("%s key %q: in the kubernetes.io and k8s.io namespaces a node may register only with keys in node.kubernetes.io or kubelet.kubernetes.io (or their subdomains) and the well-known hostname, os, arch, instance-type and topology labels; with any other the node never joins", field, key)
		}
		if !labelValuePattern.MatchString(labels[key]) {
			return fmt.Sprintf("%s[%q] value %q: must be at most 63 characters of letters, digits, '-', '_' or '.', starting and ending with a letter or digit, or empty", field, key, labels[key])
		}
	}
	return ""
}

func validateNodeTaints(field string, taints []fakeTaint) string {
	if len(taints) > maxNodeTaints {
		return fmt.Sprintf("%s: at most %d taints, got %d", field, maxNodeTaints, len(taints))
	}
	seen := make(map[string]bool, len(taints))
	for i, taint := range taints {
		at := fmt.Sprintf("%s[%d]", field, i)
		if msg := validateNodeTaint(at, taint); msg != "" {
			return msg
		}
		id := taint.Key + ":" + taint.Effect
		if seen[id] {
			return fmt.Sprintf("%s: another taint has key %q and effect %s; a key and effect pair may appear only once", at, taint.Key, taint.Effect)
		}
		seen[id] = true
	}
	return ""
}

func validateNodeTaint(at string, taint fakeTaint) string {
	if taint.Key == "" {
		return at + ".key is required"
	}
	if msg := qualifiedKeyError(at, taint.Key); msg != "" {
		return msg
	}
	if machineReservedTaint(taint.Key) {
		return fmt.Sprintf("%s.key %q: reserved for Kubernetes and the platform's node management", at, taint.Key)
	}
	value := stringOr(taint.Value)
	if !labelValuePattern.MatchString(value) {
		return fmt.Sprintf("%s.value %q: must be at most 63 characters of letters, digits, '-', '_' or '.', starting and ending with a letter or digit, or empty", at, value)
	}
	if !taintEffects[taint.Effect] {
		return fmt.Sprintf("%s.effect %q: must be NoSchedule, PreferNoSchedule or NoExecute", at, taint.Effect)
	}
	return ""
}

func validatePoolMetadata(field string, pool fakePool, isK8s bool) string {
	if len(pool.labels) == 0 && len(pool.taints) == 0 {
		return ""
	}
	if !isK8s {
		return fmt.Sprintf("%s.labels and %s.taints are only valid on a Kubernetes cluster type (k8s is set)", field, field)
	}
	if pool.role != "worker" {
		return fmt.Sprintf("%s.labels and %s.taints are only valid on a worker pool", field, field)
	}
	if msg := validateNodeLabels(field+".labels", pool.labels); msg != "" {
		return msg
	}
	return validateNodeTaints(field+".taints", pool.taints)
}

// readPoolMetadata emulates v1.3.1 for clusters whose reads follow the bound
// version. Later API versions return the cluster's own stored metadata.
func (c *cluster) readPoolMetadata(id string) fakePoolMetadata {
	if nameCarries(c.displayName, apiV131) {
		for _, definition := range c.ct.pools {
			if definition.id == id {
				return poolMetadataAt(definition, c.version)
			}
		}
	}
	return c.poolMetadata[id]
}
