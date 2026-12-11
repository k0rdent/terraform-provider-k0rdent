package fake

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type fakeEvent = k0rdent.ClusterRuntimeEvent

const joiningWorkers = "joining-workers"

func (c *cluster) record(level k0rdent.ClusterRuntimeEventLevel, component k0rdent.ClusterRuntimeEventComponent, stage, message string) {
	if c.op == nil {
		return
	}
	event := fakeEvent{
		Level: &level, Component: &component, Message: &message,
		OccurredAt: new(time.Now().UTC()), Operation: new(c.op.executionID),
	}
	if stage := k0rdent.ClusterRuntimeEventStage(stage); stage.Valid() || (c.legacyTimeoutEventStage && string(stage) == joiningWorkers) {
		event.Stage = &stage
	}
	c.events = append(c.events, event)
}

type runtimeEventFilter struct {
	levels    []string
	operation string
	stage     k0rdent.ClusterRuntimeEventStage
	since     time.Time
}

func (f runtimeEventFilter) includes(event fakeEvent) bool {
	return (f.operation == "" || f.operation == "all" || f.operation == *event.Operation) &&
		(len(f.levels) == 0 || slices.Contains(f.levels, string(*event.Level))) &&
		(f.stage == "" || event.Stage != nil && *event.Stage == f.stage) &&
		!event.OccurredAt.Before(f.since)
}

func parseRuntimeEventFilter(w http.ResponseWriter, q url.Values) (runtimeEventFilter, bool) {
	filter := runtimeEventFilter{levels: q["level"], operation: q.Get("operation"), stage: k0rdent.ClusterRuntimeEventStage(q.Get("stage"))}
	for _, level := range filter.levels {
		if !k0rdent.ClusterRuntimeEventLevel(level).Valid() {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "level must be one of ok, info, warn, error, got "+level)
			return runtimeEventFilter{}, false
		}
	}
	if q.Has("stage") && !filter.stage.Valid() {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "stage is not a runtime event stage")
		return runtimeEventFilter{}, false
	}
	if q.Has("since") {
		var err error
		filter.since, err = time.Parse(time.RFC3339Nano, q.Get("since"))
		if err != nil {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "since must be an RFC3339 timestamp")
			return runtimeEventFilter{}, false
		}
	}
	return filter, true
}

func (s *state) listClusterRuntimeEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawLimit := q.Get("limit")
	limit, ok := requestLimit(rawLimit, 100, 500)
	if !ok {
		apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", "limit must be between 1 and 500, got "+rawLimit)
		return
	}
	filter, ok := parseRuntimeEventFilter(w, q)
	if !ok {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, ok := clusterKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	events, cursorOwner := c.events, c.id
	if filter.operation == "" {
		events = events[c.eventStart:]
	} else {
		cursorOwner += "/" + filter.operation
	}
	start, ok := ownedCursor(q.Get("after"), cursorOwner, len(events))
	if !ok {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "after is not a cursor this cluster issued")
		return
	}
	page := k0rdent.ClusterRuntimeEventList{Events: []fakeEvent{}}
	next := start
	for ; next < len(events) && len(page.Events) < limit; next++ {
		if event := events[next]; filter.includes(event) {
			page.Events = append(page.Events, event)
		}
	}
	if len(page.Events) > 0 {
		page.Cursor = new(fmt.Sprintf("%s:%d", cursorOwner, next))
	}
	writeBody(w, http.StatusOK, page)
}
