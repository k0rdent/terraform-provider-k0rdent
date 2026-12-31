package realapi

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

// ProtectSweepRecorder gives the child a private path to the recorder.
// The recorder strips the private path prefix before forwarding requests to the platform.
func ProtectSweepRecorder(handler http.Handler) (string, http.Handler) {
	var secret [16]byte
	rand.Read(secret[:])
	prefix := "/" + hex.EncodeToString(secret[:])
	strip := http.StripPrefix(prefix, handler)
	return prefix, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.EscapedPath(), prefix+"/") {
			http.Error(w, "request refused by the sweep recorder", http.StatusForbidden)
			return
		}
		strip.ServeHTTP(w, req)
	})
}
