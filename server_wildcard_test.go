package baker_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ella.to/baker"
)

// TestWildcardFallbackOnSharedPrefix checks that a path which is only the
// common prefix of other routes is still served by the enclosing wildcard.
func TestWildcardFallbackOnSharedPrefix(t *testing.T) {
	const domain = "wildcard.example.com"
	quietLogs(t)

	srv := baker.NewServer(baker.WithPingDuration(time.Hour))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })

	for _, path := range []string{"/*", "/api/users", "/api/orders"} {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Route", path)
		}))
		t.Cleanup(backend.Close)
		driver.Add(staticContainer(t, "c"+path, domain, path, backendAddr(t, backend)))
	}

	get := func(path string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = domain
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr.Code, rr.Header().Get("X-Route")
	}

	// Containers are added asynchronously; the last one completes the set.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, route := get("/api/orders"); route == "/api/orders" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("routes were never registered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	for path, want := range map[string]string{
		"/":           "/*",
		"/api/":       "/*",
		"/api/other":  "/*",
		"/api/users":  "/api/users",
		"/api/orders": "/api/orders",
	} {
		if code, route := get(path); code != http.StatusOK || route != want {
			t.Errorf("GET %s = %d via %q, want 200 via %q", path, code, route, want)
		}
	}
}
