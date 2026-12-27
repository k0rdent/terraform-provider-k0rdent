package provider

import "strings"

func bindingKey(target clusterTarget, vpc string) string {
	return target.region + "/" + target.project + "/" + vpc
}

func groupList(ids []string) string {
	return "[" + strings.Join(ids, ", ") + "]"
}

// vpcBindingsOf is what each VPC binding written in this run of the provider
// holds. One run serves one plan or one apply, so it's how a destroy tells a
// binding a newer instance wrote moments ago from the one it's destroying.
func vpcBindingsOf(m *Meta) *bindingLedger { return &m.caches.vpcBindings }
