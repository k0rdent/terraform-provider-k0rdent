package addresspool

import "regexp"

var subnetCreateURI = regexp.MustCompile(`^/v1/regions/([^/?#[:cntrl:]]+)/(?:networking|compute)/address-pools/([^/?#[:cntrl:]]+)$`)

// ParseSubnetCreateReference reads only the two path forms accepted for a
// subnet's addressPool on create.
func ParseSubnetCreateReference(ref string) (Reference, bool) {
	parts := subnetCreateURI.FindStringSubmatch(ref)
	if parts == nil {
		return Reference{}, false
	}
	return Reference{Region: parts[1], ID: parts[2]}, true
}
