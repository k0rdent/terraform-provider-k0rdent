package fake

import (
	"cmp"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const unknownPageToken = "pageToken is not one this server issued"

var (
	// Routes page differently on purpose: see docs/design/fake-api-behavior.md.
	networkList       = pager{key: "networks", offset: offsetRule{offsetContract, refuseBare}, cursor: &networkingCursor}
	subnetList        = pager{key: "subnets", offset: offsetRule{offsetContract, refuseBare}, cursor: &networkingCursor}
	securityGroupList = pager{key: "securityGroups", offset: offsetRule{offsetContract, refuseWithReason}, cursor: &networkingCursor}
	peeringList       = pager{key: "peerings", cursor: &networkingCursor}

	vpcList = pager{key: "vpcs", offset: offsetRule{offsetContract, refuseBare},
		cursor: &cursorRule{page: 50, size: sizeLenient}}

	addressPoolList = pager{key: "addressPools", offset: offsetRule{offsetContract, refuseWithReason},
		cursor: &cursorRule{page: 2, cap: 2, badToken: tokenRefused400}}

	clusterTypeList = pager{key: "clusterTypes", offset: offsetRule{offsetContract, refuseBare},
		cursor: &cursorRule{page: 2, cap: 2, size: sizeLenient, firstPageOnly: true, badToken: tokenNeverIssued}}

	shareTypeList = pager{key: "shareTypes", offset: offsetRule{offsetContract, refuseBare}, cursor: &storageCursor}
	fileStoreList = pager{key: "fileStores", offset: offsetRule{offsetContract, refuseWithReason}, cursor: &storageCursor}

	instanceList = pager{key: "instances",
		offset: offsetRule{offsetContract, func(w http.ResponseWriter) {
			invalidInstanceQuery(w, "invalid offset paging parameters")
		}},
		maxLimit: 200,
		cursor: &cursorRule{page: 1, cap: 1, size: sizeChecked, maxSize: 200, blankSizeRefused: true,
			badSize: func(w http.ResponseWriter, _ string) {
				invalidInstanceQuery(w, "pageSize must be between 0 and 200 (0 applies the default of 50)")
			},
			badToken: func(w http.ResponseWriter) {
				invalidInstanceQuery(w, unknownPageToken)
			}}}

	projectList        = pager{key: "projects", offset: offsetRule{style: offsetOneRow}, count: "totalCount"}
	projectInOrgList   = pager{key: "projects", offset: offsetRule{offsetContract, refuseBare}, cursor: &networkingCursor}
	serviceAccountList = pager{key: "serviceAccounts", offset: offsetRule{offsetContract, refuseBare}, cursor: &networkingCursor}
	credentialList     = pager{key: "credentials", offset: offsetRule{offsetContract, refuseBare}, cursor: &networkingCursor}
	roleList           = pager{key: "roles", offset: offsetRule{offsetContract, refuseBare}, cursor: &networkingCursor}
	organizationList   = pager{key: "organizations", count: "totalCount",
		offset: offsetRule{offsetOneRow, func(w http.ResponseWriter) {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "offset and cursor paging are mutually exclusive")
		}}}

	clusterList = pager{key: "clusters", offset: offsetRule{offsetContract, refuseWithReason}, omitEmpty: true,
		cursor: &cursorRule{page: 2, cap: 2, size: sizeChecked, maxSize: 500, badSize: sizeRefused422, badToken: tokenRefused400}}
	instanceGroupList = pager{key: "instanceGroups", offset: offsetRule{offsetContract, refuseWithReason}, omitEmpty: true,
		cursor: &cursorRule{page: 2, cap: 2, size: sizeChecked, maxSize: 500, blankSizeRefused: true,
			badSize: sizeRefused422, badToken: tokenRefused422}}
	kubeconfigList = pager{key: "kubeconfigs", count: "total",
		cursor: &cursorRule{page: 2, cap: 2, size: sizeChecked, maxSize: 500,
			badSize: func(w http.ResponseWriter, raw string) {
				apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "pageSize must be between 0 and 500, got "+raw)
			},
			badToken: tokenRefused400}}

	clusterTypeVersionList = pager{key: "versions", offset: offsetRule{offsetContract, refuseBare}}
	regionList             = pager{key: "regions"}
	attachmentList         = pager{key: "attachments"}
)

var networkingCursor = cursorRule{page: 2, cap: 2, size: sizeChecked, badSize: sizeRefused422,
	badToken: tokenRefused422}

var storageCursor = cursorRule{page: 2, size: sizeChecked, badSize: sizeRefused422, badToken: tokenRefused400}

type pager struct {
	key       string
	offset    offsetRule
	cursor    *cursorRule
	omitEmpty bool
	count     string
	maxLimit  int
}

type offsetStyle int

const (
	offsetIgnored offsetStyle = iota
	offsetContract
	offsetOneRow
)

type offsetRule struct {
	style  offsetStyle
	refuse func(http.ResponseWriter)
}

type sizeRule int

const (
	sizeIgnored sizeRule = iota
	sizeLenient
	sizeChecked
)

type cursorRule struct {
	page             int
	cap              int
	size             sizeRule
	maxSize          int
	blankSizeRefused bool
	badSize          func(w http.ResponseWriter, raw string)
	badToken         func(w http.ResponseWriter)
	firstPageOnly    bool
}

func (p pager) serve(w http.ResponseWriter, r *http.Request, rows []any) {
	if rows == nil {
		rows = []any{}
	}
	q := r.URL.Query()
	switch p.offset.style {
	case offsetIgnored:
	case offsetContract:
		if asksForOffset(q) {
			p.offsetPage(w, q, rows)
			return
		}
	case offsetOneRow:
		if !p.refusesMixed(w, q) {
			p.oneRowPage(w, q, rows)
		}
		return
	}
	if p.cursor == nil {
		p.whole(w, rows)
		return
	}
	p.cursorPage(w, q, rows)
}

func (p pager) refusesMixed(w http.ResponseWriter, q url.Values) bool {
	if p.offset.style != offsetOneRow || p.offset.refuse == nil {
		return false
	}
	if (q.Has("pageToken") || q.Has("pageSize")) && asksForOffset(q) {
		p.offset.refuse(w)
		return true
	}
	return false
}

func (p pager) whole(w http.ResponseWriter, rows []any) {
	p.writeRows(w, rows, len(rows), "")
}

func (p pager) writeRows(w http.ResponseWriter, rows []any, total int, next string) {
	if total == 0 && p.omitEmpty {
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	body := map[string]any{p.key: rows}
	if next != "" {
		body["nextPageToken"] = next
	}
	if p.count != "" {
		body[p.count] = total
	}
	writeJSON(w, http.StatusOK, body)
}

func (p pager) oneRowPage(w http.ResponseWriter, q url.Values, rows []any) {
	offset := 0
	if raw := q.Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "offset is not a non-negative integer")
			return
		}
		offset = n
	}
	start := min(offset, len(rows))
	end := min(start+1, len(rows))
	// Echoes the requested limit although the page holds one row, as the real offset path does.
	limit := offsetDefaultLimit
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = n
	}
	writeJSON(w, http.StatusOK, map[string]any{p.key: rows[start:end], p.count: len(rows), "offset": offset, "limit": limit})
}

func (p pager) cursorPage(w http.ResponseWriter, q url.Values, rows []any) {
	c := p.cursor
	size, ok := c.readSize(q)
	if !ok {
		c.badSize(w, q.Get("pageSize"))
		return
	}
	start, ok := c.readStart(q.Get("pageToken"), len(rows))
	if !ok {
		c.badToken(w)
		return
	}

	end := start + min(size, len(rows)-start)
	next := ""
	if end < len(rows) && !c.firstPageOnly {
		next = strconv.Itoa(end)
	}
	p.writeRows(w, rows[start:end], len(rows), next)
}

func (c cursorRule) readSize(q url.Values) (int, bool) {
	size := c.page
	raw := q.Get("pageSize")
	switch c.size {
	case sizeIgnored:
	case sizeLenient:
		if n, ok := pageNumber(raw, 1, math.MaxInt); ok {
			size = n
		}
	case sizeChecked:
		if raw != "" || (c.blankSizeRefused && q.Has("pageSize")) {
			n, ok := pageNumber(raw, 0, cmp.Or(c.maxSize, math.MaxInt))
			if !ok {
				return 0, false
			}
			size = cmp.Or(n, size)
		}
	}
	return min(size, cmp.Or(c.cap, size)), true
}

func (c cursorRule) readStart(raw string, rows int) (int, bool) {
	if raw == "" {
		return 0, true
	}
	if c.badToken == nil {
		n, _ := pageNumber(raw, 0, math.MaxInt)
		return min(n, rows), true
	}
	n, ok := pageNumber(raw, 0, rows)
	return n, ok && !c.firstPageOnly
}

func pageNumber(raw string, minValue, maxValue int) (int, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < minValue || n > maxValue {
		return 0, false
	}
	return n, true
}

func requestLimit(raw string, fallback, maxValue int) (int, bool) {
	if raw == "" {
		return fallback, true
	}
	return pageNumber(raw, 1, maxValue)
}

func ownedCursor(raw, owner string, rows int) (int, bool) {
	if raw == "" {
		return 0, true
	}
	id, offset, found := strings.Cut(raw, ":")
	n, ok := pageNumber(offset, 0, rows)
	return n, found && id == owner && ok
}

const (
	offsetDefaultLimit = 50
	offsetMaxLimit     = 500
)

func (p pager) offsetPage(w http.ResponseWriter, q url.Values, rows []any) {
	if q.Has("pageToken") || q.Has("pageSize") {
		p.offset.refuse(w)
		return
	}
	offset, limit, includeTotal, ok := offsetParams(q, cmp.Or(p.maxLimit, offsetMaxLimit))
	if !ok {
		p.offset.refuse(w)
		return
	}
	start := min(offset, len(rows))
	end := min(start+limit, len(rows))
	body := map[string]any{p.key: rows[start:end], "offset": offset, "limit": limit}
	if includeTotal {
		body["totalCount"] = len(rows)
	}
	writeJSON(w, http.StatusOK, body)
}

func asksForOffset(q url.Values) bool {
	return q.Has("offset") || q.Has("limit") || q.Has("includeTotal")
}

func offsetParams(q url.Values, maxLimit int) (offset, limit int, includeTotal, ok bool) {
	if raw := q.Get("offset"); raw != "" {
		n, valid := pageNumber(raw, 0, math.MaxInt32)
		if !valid {
			return 0, 0, false, false
		}
		offset = n
	}
	limit, ok = requestLimit(q.Get("limit"), offsetDefaultLimit, maxLimit)
	if !ok {
		return 0, 0, false, false
	}
	switch q.Get("includeTotal") {
	case "", "true":
		includeTotal = true
	case "false":
	default:
		return 0, 0, false, false
	}
	return offset, limit, includeTotal, true
}

func refuseBare(w http.ResponseWriter) {
	errorEnvelope(w, http.StatusUnprocessableEntity, "", "validation", nil)
}

func refuseWithReason(w http.ResponseWriter) {
	errorEnvelope(w, http.StatusUnprocessableEntity, "", "validation",
		[]any{map[string]any{"reason": "INVALID_ARGUMENT", "message": "validation"}})
}

func tokenRefused400(w http.ResponseWriter) {
	apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", unknownPageToken)
}

func tokenNeverIssued(w http.ResponseWriter) {
	errorEnvelope(w, http.StatusBadRequest, "", "pagination not yet implemented", nil)
}

func tokenRefused422(w http.ResponseWriter) {
	storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", unknownPageToken)
}

func sizeRefused422(w http.ResponseWriter, raw string) {
	storageError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
		"pageSize must be a non-negative integer, got "+raw)
}
