package otel

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"

	"ella.to/baker"
	"ella.to/otel/propagation"
)

// TestDisabledHandlerMatchesNoop checks that skipping the instrumentation is
// not observable: responses are the same as with NewHandler on top of the no-op
// providers that are installed when telemetry is disabled.
func TestDisabledHandlerMatchesNoop(t *testing.T) {
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.Default())
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("body"))
	})
	noop, disabled := NewHandler(next), NewDisabledHandler(next)

	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	for _, tc := range []struct{ name, traceparent, want string }{
		{"none", "", ""},
		{"sampled", "00-" + id + "-00f067aa0ba902b7-01", id},
		{"unsampled", "00-" + id + "-00f067aa0ba902b7-00", id},
		{"malformed", "00-xyz-00f067aa0ba902b7-01", ""},
		{"zero trace id", "00-00000000000000000000000000000000-00f067aa0ba902b7-01", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, h := range map[string]http.Handler{"noop": noop, "disabled": disabled} {
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				if tc.traceparent != "" {
					req.Header.Set("traceparent", tc.traceparent)
				}
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				if got := rr.Header().Get("X-Trace-Id"); got != tc.want {
					t.Errorf("%s: X-Trace-Id = %q, want %q", name, got, tc.want)
				}
				if rr.Code != http.StatusTeapot || rr.Body.String() != "body" {
					t.Errorf("%s: got %d %q", name, rr.Code, rr.Body)
				}
			}
		})
	}
}

func BenchmarkMetricsMiddleware(b *testing.B) {
	h := newMetricsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, ri := baker.WithRouteInfo(r.Context())
		ri.Pattern = "api.example.com/*"
		w.WriteHeader(http.StatusOK)
	}))

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		req := httptest.NewRequest(http.MethodGet, "/users", nil)
		req.Host = "api.example.com"
		ctx, _ := baker.WithRouteInfo(req.Context())
		req = req.WithContext(ctx)
		rr := httptest.NewRecorder()
		for pb.Next() {
			h.ServeHTTP(rr, req)
		}
	})
}
