package main

import (
	"fmt"
	"net/http"
	"slices"
)

type fakeEvent struct {
	level, component, stage, message string
}

func (c *cluster) record(level, component, stage, message string) {
	if c.op == nil {
		return
	}
	c.events = append(c.events, fakeEvent{level: level, component: component, stage: stage, message: message})
}

func (s *state) listClusterRuntimeEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawLimit := q.Get("limit")
	limit, ok := requestLimit(rawLimit, 100, 500)
	if !ok {
		apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", "limit must be between 1 and 500, got "+rawLimit)
		return
	}
	for _, level := range q["level"] {
		if !slices.Contains([]string{"ok", "info", "warn", "error"}, level) {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "level must be one of ok, info, warn, error, got "+level)
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, ok := clusterKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	start, ok := ownedCursor(q.Get("after"), c.id, len(c.events))
	if !ok {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "after is not a cursor this cluster issued")
		return
	}
	page := []any{}
	next := start
	for ; next < len(c.events) && len(page) < limit; next++ {
		e := c.events[next]
		if levels := q["level"]; len(levels) > 0 && !slices.Contains(levels, e.level) {
			continue
		}
		line := map[string]any{
			"occurredAt": fixedTime, "level": e.level, "component": e.component,
			"message": e.message, "operation": c.op.executionID,
		}
		if e.stage != "" {
			line["stage"] = e.stage
		}
		page = append(page, line)
	}
	body := map[string]any{"events": page}
	if len(page) > 0 {
		body["cursor"] = fmt.Sprintf("%s:%d", c.id, next)
	}
	writeJSON(w, http.StatusOK, body)
}
