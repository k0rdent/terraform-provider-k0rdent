package apiaudit

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type Route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

type compiledRoute struct {
	op       string
	segments []string
	literals int
}

var routesByMethod = compileRoutes(APIRoutes)

func compileRoutes(routes map[string]Route) map[string][]compiledRoute {
	out := map[string][]compiledRoute{}
	for op, r := range routes {
		segs := strings.Split(strings.Trim(r.Path, "/"), "/")
		literals := 0
		for _, s := range segs {
			if !isParam(s) {
				literals++
			}
		}
		out[r.Method] = append(out[r.Method], compiledRoute{op: op, segments: segs, literals: literals})
	}
	for _, group := range out {
		sort.Slice(group, func(i, j int) bool { return group[i].op < group[j].op })
	}
	return out
}

func isParam(seg string) bool { return strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") }

func OperationFor(method, path string) (string, bool) {
	return operationFor(routesByMethod, method, path)
}

func operationFor(routes map[string][]compiledRoute, method, path string) (string, bool) {
	path, _, _ = strings.Cut(path, "?")
	segs := strings.Split(strings.Trim(path, "/"), "/")
	best, bestLiterals := "", -1
	for _, r := range routes[method] {
		if r.literals > bestLiterals && segmentsMatch(r.segments, segs) {
			best, bestLiterals = r.op, r.literals
		}
	}
	return best, best != ""
}

func segmentsMatch(template, segs []string) bool {
	if len(template) != len(segs) {
		return false
	}
	for i, t := range template {
		switch {
		case segs[i] == "":
			return false
		case isParam(t):
		case t != segs[i]:
			return false
		}
	}
	return true
}

const HarnessUserAgent = "k0rdent-test-harness"

var fakeLogRequest = regexp.MustCompile(
	`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} ([A-Z]+) (/\S*) ua=("(?:[^"\\]|\\.)*")(?: auth=present)?(?: seq=\d+)?$`)

func isRequestLine(line string) bool { return strings.Contains(line, " ua=") }

type RequestAudit struct {
	Requests      int
	Harness       int
	Public        []string
	Refused       []string
	visibilityErr error
}

func AuditProviderRequests(log string) RequestAudit {
	if visibilityErr != nil {
		return RequestAudit{visibilityErr: visibilityErr}
	}
	var a RequestAudit
	public := map[string]bool{}
	for _, line := range strings.Split(log, "\n") {
		if !isRequestLine(line) {
			continue
		}
		m := fakeLogRequest.FindStringSubmatch(line)
		if m == nil {
			a.Requests++
			a.Refused = append(a.Refused, fmt.Sprintf("can't read this request line, so it can't be shown public: %q", line))
			continue
		}
		if ua, err := strconv.Unquote(m[3]); err == nil && ua == HarnessUserAgent {
			a.Harness++
			continue
		}
		a.Requests++
		method, path := m[1], m[2]
		op, ok := OperationFor(method, path)
		switch {
		case !ok:
			a.Refused = append(a.Refused, fmt.Sprintf("%s %s matches no operation in the contract", method, path))
		case !isPublic(op):
			v, _ := visibilityOf(op)
			a.Refused = append(a.Refused, fmt.Sprintf("%s %s is %s, which the contract marks %s",
				method, path, op, strings.Join(v, ", ")))
		default:
			public[op] = true
		}
	}
	for op := range public {
		a.Public = append(a.Public, op)
	}
	sort.Strings(a.Public)
	return a
}

func (a RequestAudit) Err() error {
	if a.visibilityErr != nil {
		return a.visibilityErr
	}
	if len(a.Refused) > 0 {
		return fmt.Errorf("%d of %d requests were not a public operation:\n  %s",
			len(a.Refused), a.Requests, strings.Join(a.Refused, "\n  "))
	}
	if a.Requests == 0 {
		return fmt.Errorf("the log has no request but the harness's own (%d of those), so this proves nothing", a.Harness)
	}
	return nil
}

func (a RequestAudit) String() string {
	if a.visibilityErr != nil {
		return a.visibilityErr.Error()
	}
	return fmt.Sprintf("%d requests, all public, across %d operations (%d harness requests left out)",
		a.Requests, len(a.Public), a.Harness)
}
