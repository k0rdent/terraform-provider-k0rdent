package k0rdent

import (
	"net/url"
	"strings"
)

// OperationRoute is the path template of a pinned API operation.
type OperationRoute struct{ parts []string }

// Route returns the operation's pinned path template.
func (o OperationInfo) Route() OperationRoute {
	return OperationRoute{parts: strings.Split(strings.Trim(o.Path, "/"), "/")}
}

// Params matches the escaped path suffix, including links with an endpoint prefix.
func (r OperationRoute) Params(ref string) (map[string]string, bool) {
	u, err := url.Parse(ref)
	if err != nil {
		return nil, false
	}
	got := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(got) < len(r.parts) {
		return nil, false
	}
	got = got[len(got)-len(r.parts):]
	out := map[string]string{}
	for i, want := range r.parts {
		name, isParam := strings.CutPrefix(want, "{")
		if !isParam {
			if want != got[i] {
				return nil, false
			}
			continue
		}
		v, err := url.PathUnescape(got[i])
		if err != nil || v == "" || hasControlCharacter(v) {
			return nil, false
		}
		out[strings.TrimSuffix(name, "}")] = v
	}
	return out, true
}

// Path fills the route with escaped path parameter values.
func (r OperationRoute) Path(values map[string]string) string {
	out := make([]string, len(r.parts))
	for i, seg := range r.parts {
		if name, isParam := strings.CutPrefix(seg, "{"); isParam {
			seg = url.PathEscape(values[strings.TrimSuffix(name, "}")])
		}
		out[i] = seg
	}
	return "/" + strings.Join(out, "/")
}
