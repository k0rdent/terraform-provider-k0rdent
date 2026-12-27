package provider

import "strings"

func bindingKey(target clusterTarget, vpc string) string {
	return target.region + "/" + target.project + "/" + vpc
}

func groupList(ids []string) string {
	return "[" + strings.Join(ids, ", ") + "]"
}

// See ADR 0013.
func vpcBindingsOf(m *Meta) *bindingLedger { return &m.caches.vpcBindings }
