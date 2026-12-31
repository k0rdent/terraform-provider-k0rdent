package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestHardwareCatalogRetriesRateLimits(t *testing.T) {
	t.Parallel()
	for name, read := range map[string]func(*hardwareReleaseDriver, context.Context) error{
		"cluster type": func(d *hardwareReleaseDriver, ctx context.Context) error {
			_, err := d.clusterPools(ctx, "standard")
			return err
		},
		"versions": (*hardwareReleaseDriver).requireOlderVersion,
		"storage":  (*hardwareReleaseDriver).checkStorage,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, permanent := range []bool{false, true} {
				var calls atomic.Int32
				token := hardwareQuotaHTTP(t, "3")
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						token.ServeHTTP(w, r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if calls.Add(1) == 1 || permanent {
						w.Header().Set("Retry-After", "0")
						w.WriteHeader(http.StatusTooManyRequests)
					}
					_, _ = fmt.Fprint(w, `{"status":"available","nodePools":[],"versions":[{"status":"available"},{"status":"available"}],"shareTypes":[{"state":"active"}],"totalCount":2}`)
				}))
				d := hardwareReleaseDriver{do: hardwarePreflightEnv(api.URL, api.URL)}
				d.do["ACC_REAL_CLUSTER_TYPE"] = "standard"
				err := read(&d, t.Context())
				api.Close()
				var answer *k0rdent.APIError
				if permanent {
					if !errors.As(err, &answer) || answer.StatusCode != http.StatusTooManyRequests || calls.Load() < 2 {
						t.Errorf("persistent throttling: %d reads, error %v", calls.Load(), err)
					}
				} else if err != nil || calls.Load() != 2 {
					t.Errorf("temporary throttling: %d reads, error %v", calls.Load(), err)
				}
			}
		})
	}
}

func TestHardwareCatalogRetriesRateLimitedSignIn(t *testing.T) {
	t.Parallel()
	var mints atomic.Int32
	token := hardwareQuotaHTTP(t, "3")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && mints.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"error":{"code":429,"message":"sign-ins are rate limited"}}`)
			return
		}
		if r.Method == http.MethodPost {
			token.ServeHTTP(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"available","nodePools":[]}`)
	}))
	t.Cleanup(api.Close)
	d := hardwareReleaseDriver{do: hardwarePreflightEnv(api.URL, api.URL)}
	start := time.Now()
	_, err := d.clusterPools(t.Context(), "standard")
	if elapsed := time.Since(start); err != nil || mints.Load() != 2 || elapsed < time.Second {
		t.Errorf("catalog read returned %v after %s and %d sign-ins", err, elapsed, mints.Load())
	}
}
