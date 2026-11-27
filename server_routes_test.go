package baker_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"ella.to/baker"
)

// configBackend serves whatever config is currently stored in cfg; an empty
// value makes the config endpoint fail (simulating a container still booting).
func configBackend(t *testing.T, cfg *atomic.Value) netip.AddrPort {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config" {
			body, _ := cfg.Load().(string)
			if body == "" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(backend.Close)
	return netip.MustParseAddrPort(backendAddr(t, backend))
}

func hasDomain(srv *baker.Server, domain string) bool {
	return srv.HasDomain(context.Background(), domain)
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

// TestSlowBootingContainerIsRoutedEventually covers the redeploy case where the
// new container's app takes longer than maxPingFailures ping intervals to start
// listening. It used to be dropped permanently until baker was restarted.
func TestSlowBootingContainerIsRoutedEventually(t *testing.T) {
	var cfg atomic.Value
	cfg.Store("")
	addr := configBackend(t, &cfg)

	srv := baker.NewServer(baker.WithPingDuration(20 * time.Millisecond))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	driver.Add(&baker.Container{Id: "slow", ConfigPath: "/config", Addr: addr})

	// Let well over maxPingFailures pings fail.
	time.Sleep(300 * time.Millisecond)
	if hasDomain(srv, "slow.example.com") {
		t.Fatal("container routed before it reported a config")
	}

	cfg.Store(`{"endpoints":[{"domain":"slow.example.com","path":"/*","rules":[]}]}`)
	waitFor(t, func() bool { return hasDomain(srv, "slow.example.com") }, "slow booting container was never routed")
}

// TestUnhealthyContainerRecovers checks that a container whose routes were
// dropped after failing pings is routed again once it becomes healthy.
func TestUnhealthyContainerRecovers(t *testing.T) {
	const config = `{"endpoints":[{"domain":"recover.example.com","path":"/*","rules":[]}]}`
	var cfg atomic.Value
	cfg.Store(config)
	addr := configBackend(t, &cfg)

	srv := baker.NewServer(baker.WithPingDuration(20 * time.Millisecond))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	driver.Add(&baker.Container{Id: "flaky", ConfigPath: "/config", Addr: addr})

	waitFor(t, func() bool { return hasDomain(srv, "recover.example.com") }, "never routed")

	cfg.Store("")
	waitFor(t, func() bool { return !hasDomain(srv, "recover.example.com") }, "unhealthy container kept its routes")

	cfg.Store(config)
	waitFor(t, func() bool { return hasDomain(srv, "recover.example.com") }, "recovered container was not routed again")
}

// TestMultipleEndpointsAreTracked ensures every endpoint a container reports
// is cleaned up on removal (previously only the last one was tracked, leaving
// stale routes to a dead container, and the others were duplicated each ping).
func TestMultipleEndpointsAreTracked(t *testing.T) {
	var cfg atomic.Value
	cfg.Store(`{"endpoints":[
		{"domain":"one.example.com","path":"/*","rules":[]},
		{"domain":"two.example.com","path":"/*","rules":[]}
	]}`)
	addr := configBackend(t, &cfg)

	srv := baker.NewServer(baker.WithPingDuration(20 * time.Millisecond))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	c := &baker.Container{Id: "multi", ConfigPath: "/config", Addr: addr}
	driver.Add(c)

	waitFor(t, func() bool {
		return hasDomain(srv, "one.example.com") && hasDomain(srv, "two.example.com")
	}, "both endpoints should be routed")

	time.Sleep(100 * time.Millisecond) // several ping cycles

	driver.Remove(c)
	if hasDomain(srv, "one.example.com") || hasDomain(srv, "two.example.com") {
		t.Fatal("removed container left stale routes behind")
	}
}

// TestEndpointChangeDropsOldRoute ensures a container that changes the domain
// it serves stops being routed on the old domain.
func TestEndpointChangeDropsOldRoute(t *testing.T) {
	var cfg atomic.Value
	cfg.Store(`{"endpoints":[{"domain":"before.example.com","path":"/*","rules":[]}]}`)
	addr := configBackend(t, &cfg)

	srv := baker.NewServer(baker.WithPingDuration(20 * time.Millisecond))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	driver.Add(&baker.Container{Id: "mover", ConfigPath: "/config", Addr: addr})

	waitFor(t, func() bool { return hasDomain(srv, "before.example.com") }, "never routed")

	cfg.Store(`{"endpoints":[{"domain":"after.example.com","path":"/*","rules":[]}]}`)
	waitFor(t, func() bool {
		return hasDomain(srv, "after.example.com") && !hasDomain(srv, "before.example.com")
	}, "old route was not dropped after the endpoint changed")
}

// TestReAddWithNewAddressReplacesContainer covers a container restarted with
// the same id but a new IP: traffic must go to the new address.
func TestReAddWithNewAddressReplacesContainer(t *testing.T) {
	oldBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("old"))
	}))
	t.Cleanup(oldBackend.Close)
	newBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("new"))
	}))
	t.Cleanup(newBackend.Close)

	srv := baker.NewServer(baker.WithPingDuration(time.Hour))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })

	driver.Add(staticContainer(t, "same-id", "readd.example.com", "/*", backendAddr(t, oldBackend)))
	driver.Add(staticContainer(t, "same-id", "readd.example.com", "/*", backendAddr(t, newBackend)))

	for range 20 {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "readd.example.com"
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Body.String() != "new" {
			t.Fatalf("request routed to stale address, got %q", rr.Body.String())
		}
	}
}

// TestWildcardAndExactRouteCoexist verifies that adding an exact route on a
// domain that already has a wildcard route keeps both routes distinct and
// removing the exact route does not remove the wildcard.
func TestWildcardAndExactRouteCoexist(t *testing.T) {
	wildBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("wild"))
	}))
	t.Cleanup(wildBackend.Close)
	exactBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("exact"))
	}))
	t.Cleanup(exactBackend.Close)

	srv := baker.NewServer(baker.WithPingDuration(time.Hour))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })

	wildC := staticContainer(t, "wild-c", "coexist.example.com", "/*", backendAddr(t, wildBackend))
	exactC := staticContainer(t, "exact-c", "coexist.example.com", "/api", backendAddr(t, exactBackend))
	driver.Add(wildC)
	driver.Add(exactC)

	check := func(path, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "coexist.example.com"
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Body.String() != want {
			t.Fatalf("GET %s = %q, want %q", path, rr.Body.String(), want)
		}
	}

	check("/api", "exact")
	check("/other", "wild")

	driver.Remove(exactC)
	check("/api", "wild")
	check("/other", "wild")
}
