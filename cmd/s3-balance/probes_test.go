package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

func TestProbeRoutes(t *testing.T) {
	for _, tc := range []struct {
		name, host, path string
		fail, canceled   bool
		status, pings    int
	}{
		{"liveness independent of database", "s3.test", "/health", true, false, 200, 0},
		{"database ready", "s3.test", "/ready", false, false, 200, 1},
		{"database unavailable", "s3.test", "/ready", true, false, 503, 1},
		{"client canceled", "s3.test", "/ready", false, true, 503, 1},
		{"bucket health object", "bucket.s3.test", "/health", true, false, 204, 0},
		{"bucket ready object", "bucket.s3.test", "/ready", true, false, 204, 0},
		{"path style object", "s3.test", "/bucket/ready", true, false, 204, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := mux.NewRouter()
			serviceRoute := newServiceRoute(router, func(r *http.Request) bool { return r.Host == "bucket.s3.test" })
			pings := 0
			registerProbeRoutes(serviceRoute, func(ctx context.Context) error {
				pings++
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > readinessTimeout {
					t.Error("database ping has no bounded deadline")
				}
				if tc.fail {
					return errors.New("internal database error")
				}
				return ctx.Err()
			})
			router.PathPrefix("/").HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+tc.path, nil)
			if tc.canceled {
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.status || pings != tc.pings || strings.Contains(w.Body.String(), "internal database error") {
				t.Fatalf("HTTP %d, pings %d, body %q; want HTTP %d and %d pings", w.Code, pings, w.Body, tc.status, tc.pings)
			}
		})
	}
}
