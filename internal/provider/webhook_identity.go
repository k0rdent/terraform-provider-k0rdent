package provider

import "regexp"

// canonicalUUID is the form the platform writes ids in. uuid.Parse also takes
// upper case, braces and a urn: prefix, and any of those in state would make a
// plan that reads the platform's spelling back propose a replacement.
var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
