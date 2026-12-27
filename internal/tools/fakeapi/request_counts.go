package main

import (
	"net/http"
	"sync"
)

type requestCounts struct {
	mu sync.Mutex
	n  map[string]int
}

func newRequestCounts() *requestCounts { return &requestCounts{n: map[string]int{}} }

func (c *requestCounts) add(method, path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[method+" "+path]++
}

func (c *requestCounts) serve(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c.mu.Lock()
	n := c.n[q.Get("method")+" "+q.Get("path")]
	c.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"count": n})
}
