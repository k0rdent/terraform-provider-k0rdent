package fake

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const churnsOnEveryRead = "fake-churns"

func churning(next http.Handler) http.Handler {
	var reads atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		rec := &heldResponse{header: w.Header(), status: http.StatusOK}
		next.ServeHTTP(rec, r)

		body := rec.body.Bytes()
		if rec.status == http.StatusOK && bytes.Contains(body, []byte(churnsOnEveryRead)) {
			if varied, ok := churnBody(body, reads.Add(1)); ok {
				body = varied
			}
		}
		w.WriteHeader(rec.status)
		if _, err := w.Write(body); err != nil {
			log.Printf("fakeapi: write response: %v", err)
		}
	})
}

type heldResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

// Header returns the buffered header map so the wrapped handler can set
// response headers.
func (h *heldResponse) Header() http.Header { return h.header }

// WriteHeader records the status code without sending it, so the wrapper can
// rewrite the body before replying.
func (h *heldResponse) WriteHeader(status int) { h.status = status }

// Write appends the handler's output to the buffer and never fails, so the
// wrapped handler sees a successful write.
func (h *heldResponse) Write(b []byte) (int, error) { return h.body.Write(b) }

func churnBody(body []byte, read int64) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // counts stay integers rather than becoming floats
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, false
	}
	if !churnWalk(doc, read) {
		return nil, false
	}
	var out bytes.Buffer
	if err := json.NewEncoder(&out).Encode(doc); err != nil {
		return nil, false
	}
	return out.Bytes(), true
}

func churnWalk(v any, read int64) bool {
	found := false
	switch v := v.(type) {
	case map[string]any:
		if hasChurnMarker(v, "id") {
			churnObject(v, read)
			found = true
		} else if hasChurnMarker(v, "serviceAccountId") {
			churnCredential(v, read)
			found = true
		}
		if hasChurnMarker(v, "url") {
			churnWebhook(v, read)
			found = true
		}
		for _, child := range v {
			found = churnWalk(child, read) || found
		}
	case []any:
		for _, child := range v {
			found = churnWalk(child, read) || found
		}
	}
	return found
}

func hasChurnMarker(obj map[string]any, field string) bool {
	value := churnValue[string](obj[field])
	return strings.Contains(value, churnsOnEveryRead)
}

func churnValue[T any](raw any) T {
	if value, ok := raw.(T); ok {
		return value
	}
	var absent T
	return absent
}

var churnEpoch = time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)

func churnTime(read int64) string {
	return churnEpoch.Add(time.Duration(read) * time.Second).Format(time.RFC3339)
}

func churnObject(obj map[string]any, read int64) {
	odd := read%2 == 1

	obj["updatedAt"] = churnTime(read)
	for key, child := range obj {
		if key != "health" && key != "controlPlane" {
			churnNestedTimestamps(child, read)
		}
	}

	if _, ok := obj["etag"]; ok {
		obj["etag"] = "rev-churn-" + strconv.FormatInt(read, 10)
	}

	if _, ok := obj["progressUpdatedAt"]; ok {
		obj["progressUpdatedAt"] = churnTime(read)
	}

	if _, ok := obj["health"].(map[string]any); ok {
		switch read % 3 {
		case 0:
			obj["health"] = map[string]any{"state": "unknown", "reason": nil, "observedAt": nil, "expiresAt": nil}
		case 1:
			obj["health"] = map[string]any{
				"state": "healthy", "reason": nil, "observedAt": churnTime(read), "expiresAt": churnTime(read + 300),
			}
		default:
			obj["health"] = map[string]any{
				"state": "degraded", "reason": "1 of 3 nodes is not ready",
				"observedAt": churnTime(read), "expiresAt": churnTime(read + 300),
			}
		}
	}

	control := churnValue[map[string]any](obj["controlPlane"])
	if hosted, ok := control["hosted"].(map[string]any); ok {
		hosted["observedAt"] = churnTime(read)
		churnReplicas(hosted, read)
	}

	if !odd {
		delete(obj, "nextAvailableClusterTypeVersion")
	}

	pools := churnValue[[]any](obj["nodePools"])
	if odd {
		slices.Reverse(pools)
	}
	for _, p := range pools {
		if pool, ok := p.(map[string]any); ok {
			churnHostCounts(pool, read)
			churnPoolTarget(pool, read)
		}
	}

	if odd {
		churnStoreOrder(obj)
	}
}

func churnStoreOrder(obj map[string]any) {
	locations := churnValue[[]any](obj["exportLocations"])
	slices.Reverse(locations)
	statuses := churnValue[[]any](obj["consumerStatus"])
	slices.Reverse(statuses)
	for _, raw := range statuses {
		status := churnValue[map[string]any](raw)
		addresses := churnValue[[]any](status["resolvedAddresses"])
		slices.Reverse(addresses)
	}

}

func churnHostCounts(pool map[string]any, read int64) {
	ready, ok := pool["readyCount"].(json.Number)
	switch {
	case !ok:
		return
	case read%3 == 0:
		delete(pool, "readyCount")
		delete(pool, "notReadyCount")
		return
	case read%3 != 2:
		return
	}
	n, err := ready.Int64()
	if err != nil || n == 0 {
		return
	}
	m := int64(0)
	if notReady, ok := pool["notReadyCount"].(json.Number); ok {
		if m, err = notReady.Int64(); err != nil {
			return
		}
	}
	pool["readyCount"], pool["notReadyCount"] = n-1, m+1
}

func churnNestedTimestamps(v any, read int64) {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["updatedAt"]; ok {
			v["updatedAt"] = churnTime(read)
		}
		for _, child := range v {
			churnNestedTimestamps(child, read)
		}
	case []any:
		for _, child := range v {
			churnNestedTimestamps(child, read)
		}
	}
}

func churnReplicas(hosted map[string]any, read int64) {
	desired, ok := hosted["desiredReplicas"].(json.Number)
	if !ok || read%3 != 2 {
		return
	}
	n, err := desired.Int64()
	if err != nil || n == 0 {
		return
	}
	hosted["readyReplicas"], hosted["unavailableReplicas"] = n-1, 1
	hosted["message"] = strconv.FormatInt(n-1, 10) + " of " + strconv.FormatInt(n, 10) +
		" control-plane replicas are ready"
}

func churnPoolTarget(pool map[string]any, read int64) {
	count, ok := pool["nodeCount"]
	if !ok || read%2 == 0 {
		return
	}
	if _, pending := pool["targetNodeCount"]; !pending {
		pool["targetNodeCount"] = count
	}
}

func churnCredential(obj map[string]any, read int64) {
	if read%2 == 0 {
		delete(obj, "lastUsedAt")
		delete(obj, "lastUsedIp")
		return
	}
	obj["lastUsedAt"] = churnTime(read)
	obj["lastUsedIp"] = "203.0.113." + strconv.FormatInt(read%250+1, 10)
}
