package acceptance

import "fmt"

// besideNetwork is a network in the same configuration that no step changes.
func besideNetwork(name string) string {
	return fmt.Sprintf(`
resource %q "beside" {
  id   = %q
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
`, networkType, name+"-net")
}

func besideNetworkPath(name string) string {
	return projectAPIPath("/networking/networks/" + name + "-net")
}
