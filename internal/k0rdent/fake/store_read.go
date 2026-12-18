package fake

import "net/http"

func (s *state) storeRead() http.HandlerFunc {
	store := http.NewServeMux()
	s.routesWith(store, func(next http.HandlerFunc) http.HandlerFunc { return next })
	store.HandleFunc("GET /v1/regions/global/notifications/webhooks/{id}", s.storedWebhook)
	return func(w http.ResponseWriter, r *http.Request) {
		inner := r.Clone(r.Context())
		inner.URL.Path = "/" + r.PathValue("path")
		inner.URL.RawPath = ""
		store.ServeHTTP(w, inner)
	}
}
