package fake

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type fakeWebhook struct {
	id             string
	url            string
	eventTypes     []string
	secret         string
	previousSecret string
	version        int
	createdAt      time.Time
	rotatedAt      *time.Time
	previousUntil  *time.Time
	deliveries     []map[string]any
	disabledAt     *time.Time

	state string
	reads int
}

func (h *fakeWebhook) life() (*string, *int, *string) { return &h.state, &h.reads, nil }

const webhookOverlap = 24 * time.Hour

const webhookSecretMinLength = 32

const (
	webhookDisableAfterFailures = 10
	webhookDisableAfter         = 72 * time.Hour
)

func (s *state) listWebhooks(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hooks := webhookKind.rows(s.global())
	rows := make([]*fakeWebhook, 0, len(hooks))
	for _, h := range hooks {
		rows = append(rows, h)
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].createdAt.Equal(rows[j].createdAt) {
			return rows[i].createdAt.After(rows[j].createdAt)
		}
		return rows[i].id > rows[j].id
	})
	items := make([]any, 0, len(rows))
	for _, h := range rows {
		items = append(items, h.listed(time.Now()))
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": items})
}

func (h *fakeWebhook) listed(now time.Time) map[string]any {
	events := slices.Clone(h.eventTypes)
	slices.Reverse(events)
	if events == nil {
		events = []string{}
	}
	out := map[string]any{
		"id":                         h.id,
		"url":                        h.url,
		"event_types":                events,
		"secret_version":             h.version,
		"is_active":                  true,
		"created_at":                 h.createdAt.Format(time.RFC3339),
		"rotated_at":                 nil,
		"previous_secret_expires_at": nil,
		"last_success_at":            nil,
		"consecutive_failures":       0,
		"failing_since":              nil,
		"disabled_at":                nil,
	}
	if h.disabledAt != nil {
		out["is_active"] = false
		out["disabled_at"] = h.disabledAt.Format(time.RFC3339)
		out["consecutive_failures"] = webhookDisableAfterFailures
		out["failing_since"] = h.disabledAt.Add(-webhookDisableAfter).Format(time.RFC3339)
	}
	if h.rotatedAt != nil {
		out["rotated_at"] = h.rotatedAt.Format(time.RFC3339)
	}
	if h.previousUntil != nil && h.previousUntil.After(now) {
		out["previous_secret_expires_at"] = h.previousUntil.Format(time.RFC3339)
	}
	return out
}

func (h *fakeWebhook) stored() map[string]any {
	out := h.listed(time.Now())
	out["event_types"] = h.eventTypes
	out["signing_secret"] = h.secret
	out["previous_secret"] = ""
	if h.previousUntil != nil && h.previousUntil.After(time.Now()) {
		out["previous_secret"] = h.previousSecret
	}
	return out
}

func (s *state) createWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL        string    `json:"url"`
		EventTypes *[]string `json:"event_types"`
		Secret     *string   `json:"secret"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !webhookURLAccepted(w, body.URL) || !webhookSecretAccepted(w, body.Secret) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	h := &fakeWebhook{
		id:        newUUID(),
		url:       body.URL,
		version:   1,
		createdAt: time.Now().UTC().Truncate(time.Second),
		state:     "active",
	}
	if body.EventTypes != nil {
		h.eventTypes = slices.Clone(*body.EventTypes)
	}
	h.secret = generatedWebhookSecret()
	if body.Secret != nil {
		h.secret = *body.Secret
	}
	if strings.Contains(h.url, webhookDeliveryHistory) {
		h.deliveries = seededDeliveries(h.createdAt)
	}
	webhookKind.put(s.global(), "", h.id, h)
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":             h.id,
		"signing_secret": h.secret,
		"created_at":     h.createdAt.Format(time.RFC3339),
	})
}

func (s *state) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, where, ok := webhookKind.find(w, r, s.global())
	if !ok {
		return
	}
	webhookKind.drop(s.global(), where, h)
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) rotateWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Secret  *string `json:"secret"`
		Overlap *bool   `json:"overlap"`
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot read the request body")
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if !decode(w, r, &body) {
			return
		}
	}
	if !webhookSecretAccepted(w, body.Secret) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	h, _, ok := webhookKind.find(w, r, s.global())
	if !ok {
		return
	}
	now := time.Now().UTC().Truncate(time.Second)
	overlap := body.Overlap == nil || *body.Overlap
	h.previousSecret, h.previousUntil = "", nil
	if overlap {
		until := now.Add(webhookOverlap)
		h.previousSecret, h.previousUntil = h.secret, &until
	}
	h.secret = generatedWebhookSecret()
	if body.Secret != nil {
		h.secret = *body.Secret
	}
	h.version++
	h.rotatedAt = &now

	answer := map[string]any{
		"id":                         h.id,
		"signing_secret":             h.secret,
		"secret_version":             h.version,
		"previous_secret_expires_at": nil,
		"rotated_at":                 now.Format(time.RFC3339),
	}
	if h.previousUntil != nil {
		answer["previous_secret_expires_at"] = h.previousUntil.Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, answer)
}

const webhookDeliveryHistory = "fake-delivery-history"

const webhookDeliveryPage = 2

func seededDeliveries(created time.Time) []map[string]any {
	after := func(minutes int) string {
		return created.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339)
	}
	return []map[string]any{
		{"id": newUUID(), "status": "queued", "attempts": 0, "created_at": after(5),
			"settled_at": nil, "next_attempt_at": after(5), "retry_scheduled": false},
		{"id": newUUID(), "status": "failed", "attempts": 2, "response_code": 503,
			"last_error": "endpoint answered 503 Service Unavailable", "created_at": after(4),
			"settled_at": nil, "next_attempt_at": after(10), "retry_scheduled": true},
		{"id": newUUID(), "status": "failed", "attempts": 8,
			"last_error": "dial tcp: connection refused", "created_at": after(3),
			"settled_at": after(9), "next_attempt_at": after(11), "retry_scheduled": false},
		{"id": newUUID(), "status": "delivered", "attempts": 1, "response_code": 200, "created_at": after(2),
			"settled_at": after(2), "next_attempt_at": after(4), "retry_scheduled": false},
		{"id": newUUID(), "status": "delivered", "attempts": 1, "response_code": 204, "created_at": after(1),
			"settled_at": after(1), "next_attempt_at": after(3), "retry_scheduled": false},
	}
}

func (s *state) listWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid query string")
		return
	}
	for name, values := range q {
		if len(values) > 1 {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", name+" is repeated; send each parameter once")
			return
		}
	}
	id := r.PathValue("id")
	if !looksLikeUUID(id) {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "id is not a UUID")
		return
	}
	rawLimit := q.Get("limit")
	limit, ok := requestLimit(rawLimit, 50, 200)
	if !ok {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "limit must be between 1 and 200, got "+rawLimit)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var history []map[string]any
	if h, found := webhookKind.rows(s.global())[at{id: id}]; found {
		history = h.deliveries
	}
	start, ok := ownedCursor(q.Get("cursor"), id, len(history))
	if !ok {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cursor is not one this server issued")
		return
	}
	end := min(start+min(limit, webhookDeliveryPage), len(history))
	page := make([]any, 0, end-start)
	for _, d := range history[start:end] {
		page = append(page, d)
	}
	body := map[string]any{"deliveries": page}
	if end < len(history) {
		body["next_cursor"] = id + ":" + strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *state) storedWebhook(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := webhookKind.read(w, r, s.global())
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, h.stored())
}

func (s *state) disableWebhook(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, _, ok := webhookKind.find(w, r, s.global())
	if !ok {
		return
	}
	if h.disabledAt == nil {
		now := time.Now().UTC().Truncate(time.Second)
		h.disabledAt = &now
	}
	w.WriteHeader(http.StatusNoContent)
}

func webhookURLAccepted(w http.ResponseWriter, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			fmt.Sprintf("url %q is not an absolute http(s) URL", raw))
		return false
	}
	return true
}

func webhookSecretAccepted(w http.ResponseWriter, secret *string) bool {
	if secret != nil && len(*secret) < webhookSecretMinLength {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			fmt.Sprintf("secret must be at least %d characters", webhookSecretMinLength))
		return false
	}
	return true
}

func generatedWebhookSecret() string {
	return "whsec_fake_" + randomHexString(32)
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // The supported Go versions fill the buffer and never return an error.
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func churnWebhook(obj map[string]any, read int64) {
	switch read % 3 {
	case 0:
		obj["last_success_at"] = churnTime(read)
		obj["consecutive_failures"] = 0
		obj["failing_since"] = nil
	case 1:
		obj["consecutive_failures"] = 2
		obj["failing_since"] = churnTime(read - 60)
	default:
		obj["last_success_at"] = nil
	}
	if events, ok := obj["event_types"].([]any); ok && read%2 == 1 {
		slices.Reverse(events)
	}
}
