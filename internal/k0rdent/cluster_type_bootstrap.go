package k0rdent

import (
	"bytes"
	"encoding/json"
)

// UnmarshalJSON keeps a ClusterType readable when its stored k0sConfig predates
// validation and contains a value the current contract can't decode.
func (c *ControlPlaneK0sConfig) UnmarshalJSON(data []byte) error {
	type fields ControlPlaneK0sConfig
	if err := json.Unmarshal(data, (*fields)(c)); err != nil {
		if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || !json.Valid(data) {
			return err
		}
		// Drop the partial decode. ClusterType reads don't use these settings.
		*c = ControlPlaneK0sConfig{}
	}
	return nil
}
