package provider

import "encoding/json"

type legacyAnswerKey struct{}

// legacyAnswer collects the live object's own fields from the read that
// recovers a row, since a resource's state leaves the ownership tags out.
type legacyAnswer struct {
	id   string
	last *wireOwner
}

func (a *legacyAnswer) observe(id string, raw []byte) {
	var w wireOwner
	if a != nil && a.id == id && json.Unmarshal(raw, &w) == nil {
		a.last = &w
	}
}
