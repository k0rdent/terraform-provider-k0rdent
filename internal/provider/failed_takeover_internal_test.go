package provider

import (
	"net/http"
)

func (w *ownedWorld) securityGroup(id string) {
	w.t.Helper()
	path := w.scope() + "/networking/security-groups"
	w.p.must(http.MethodPost, path, map[string]any{"id": id, "rules": map[string]any{"ingress": []any{}, "egress": []any{}}})
	w.p.await(path+"/"+id, settledState)
}

// The platform accepts a group change on a cluster whose create failed, and the
// cluster then reads `active` although it was never built.
