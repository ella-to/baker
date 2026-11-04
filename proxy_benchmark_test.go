package baker_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"ella.to/baker"
	"ella.to/baker/rule"
)

// These benchmarks drive baker end to end over real TCP sockets:
//
//	client --TCP--> baker (httptest.Server) --TCP--> backend (httptest.Server)
//
// Unlike the httptest.Recorder based benchmarks in server_benchmark_test.go,
// they include connection reuse, header rewriting and body copying, which is
// what dominates real proxy throughput.
//
// Benchmarks that open many TCP connections (HighConcurrency, WebSocketConnect)
// can exhaust ephemeral ports on loopback, so run them with a fixed iteration
// count and in a separate process from the rest:
//
//	go test -run '^$' -bench 'BenchmarkProxy(HTTP(Small|Large|WithRules)|WebSocketEcho)' -benchmem -count 6 .
//	go test -run '^$' -bench 'BenchmarkProxyHTTPHighConcurrency' -benchtime 20000x -benchmem -count 6 .
//	go test -run '^$' -bench 'BenchmarkProxyWebSocketConnect' -benchtime 2000x -benchmem -count 6 .

// benchClient returns an HTTP client whose idle pool is large enough that
// parallel benchmarks reuse connections instead of measuring TCP handshakes.
func benchClient(tb testing.TB) *http.Client {
	tr := &http.Transport{
		MaxIdleConns:        1024,
		MaxIdleConnsPerHost: 1024,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	tb.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// quietLogs silences logging for the duration of a benchmark so log lines do
// not interleave with (and corrupt) benchmark output.
func quietLogs(tb testing.TB) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	tb.Cleanup(func() { slog.SetDefault(prev) })
}

// startProxy starts a baker server behind a real TCP listener with a single
// backend registered statically for domain.
func startProxy(tb testing.TB, backend http.Handler, domain string) string {
	url, _ := startProxyCounting(tb, backend, domain)
	return url
}

// startProxyCounting is startProxy that also counts the TCP connections baker
// opens to the backend, which exposes connection pool churn.
func startProxyCounting(tb testing.TB, backend http.Handler, domain string) (string, *atomic.Int64) {
	tb.Helper()
	quietLogs(tb)

	var conns atomic.Int64
	be := httptest.NewUnstartedServer(backend)
	be.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	be.Start()
	tb.Cleanup(be.Close)

	srv := baker.NewServer(baker.WithPingDuration(time.Hour))
	tb.Cleanup(srv.Close)

	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	driver.Add(staticContainer(tb, "bench-"+domain, domain, "/*", backendAddr(tb, be)))
	waitForDomain(tb, srv, domain)

	front := httptest.NewServer(srv)
	tb.Cleanup(front.Close)
	return front.URL, &conns
}

func doGet(b *testing.B, client *http.Client, url, host string) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		b.Fatal(err)
	}
	req.Host = host
	resp, err := client.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b.Fatalf("unexpected status %d", resp.StatusCode)
	}
}

// BenchmarkProxyHTTPSmall measures per-request proxy overhead with a tiny
// response body, which is dominated by routing, header rewriting and allocation.
func BenchmarkProxyHTTPSmall(b *testing.B) {
	url := startProxy(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("OK"))
	}), "small.example.com")
	client := benchClient(b)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doGet(b, client, url+"/hello", "small.example.com")
		}
	})
}

// BenchmarkProxyHTTPHighConcurrency runs many more concurrent clients than
// CPUs, which stresses the backend connection pool.
//
// Reported metric backend-conns/op is the number of new TCP connections baker
// opened to the backend per request; with a healthy pool it is close to zero.
func BenchmarkProxyHTTPHighConcurrency(b *testing.B) {
	url, conns := startProxyCounting(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("OK"))
	}), "busy.example.com")
	client := benchClient(b)

	b.SetParallelism(16) // 16 * GOMAXPROCS goroutines
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doGet(b, client, url+"/hello", "busy.example.com")
		}
	})
	b.ReportMetric(float64(conns.Load())/float64(b.N), "backend-conns/op")
}

// BenchmarkProxyHTTPLarge measures streaming throughput for a 1MiB response.
func BenchmarkProxyHTTPLarge(b *testing.B) {
	payload := bytes.Repeat([]byte("x"), 1<<20)
	url := startProxy(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}), "large.example.com")
	client := benchClient(b)

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doGet(b, client, url+"/blob", "large.example.com")
		}
	})
}

// BenchmarkProxyHTTPWithRules measures a route that carries middleware rules
// delivered through the dynamic config endpoint.
func BenchmarkProxyHTTPWithRules(b *testing.B) {
	quietLogs(b)
	const domain = "rules.example.com"
	config := fmt.Sprintf(`{"endpoints":[{"domain":%q,"path":"/*","rules":[
		{"type":"ReplacePath","args":{"search":"/api","replace":"","times":1}},
		{"type":"AppendPath","args":{"begin":"/v1","end":""}}
	]}]}`, domain)

	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config" {
			_, _ = w.Write([]byte(config))
			return
		}
		_, _ = w.Write([]byte("OK"))
	}))
	b.Cleanup(be.Close)

	srv := baker.NewServer(
		baker.WithPingDuration(50*time.Millisecond),
		baker.WithRules(rule.RegisterAppendPath(), rule.RegisterReplacePath()),
	)
	b.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	c := staticContainer(b, "rules-1", "", "", backendAddr(b, be))
	c.ConfigPath = "/config"
	driver.Add(c)
	waitForDomain(b, srv, domain)

	front := httptest.NewServer(srv)
	b.Cleanup(front.Close)
	client := benchClient(b)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doGet(b, client, front.URL+"/api/hello", domain)
		}
	})
}

// wsEchoHandler is a WebSocket backend that echoes every message back.
func wsEchoHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(-1)
		ctx := r.Context()
		for {
			typ, rd, err := c.Reader(ctx)
			if err != nil {
				return
			}
			wr, err := c.Writer(ctx, typ)
			if err != nil {
				return
			}
			if _, err := io.Copy(wr, rd); err != nil {
				return
			}
			if err := wr.Close(); err != nil {
				return
			}
		}
	})
}

func dialWS(tb testing.TB, ctx context.Context, frontURL, host string) *websocket.Conn {
	tb.Helper()
	wsURL := "ws://" + strings.TrimPrefix(frontURL, "http://") + "/echo"
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{Host: host})
	if err != nil {
		tb.Fatalf("dial through baker: %v", err)
	}
	c.SetReadLimit(-1)
	return c
}

func benchmarkWSEcho(b *testing.B, size int) {
	const domain = "ws.example.com"
	url := startProxy(b, wsEchoHandler(), domain)
	msg := bytes.Repeat([]byte("a"), size)

	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ctx := context.Background()
		c := dialWS(b, ctx, url, domain)
		defer c.Close(websocket.StatusNormalClosure, "")
		for pb.Next() {
			if err := c.Write(ctx, websocket.MessageBinary, msg); err != nil {
				b.Error(err)
				return
			}
			_, got, err := c.Read(ctx)
			if err != nil {
				b.Error(err)
				return
			}
			if len(got) != size {
				b.Errorf("echo size %d, want %d", len(got), size)
				return
			}
		}
	})
}

// BenchmarkProxyWebSocketEcho measures message round trips over long-lived
// WebSocket connections (one per parallel worker) for several payload sizes.
func BenchmarkProxyWebSocketEcho(b *testing.B) {
	for _, size := range []int{64, 4 << 10, 64 << 10} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			benchmarkWSEcho(b, size)
		})
	}
}

// BenchmarkProxyWebSocketConnect measures the cost of establishing (and
// tearing down) a proxied WebSocket connection.
func BenchmarkProxyWebSocketConnect(b *testing.B) {
	const domain = "wsconn.example.com"
	url := startProxy(b, wsEchoHandler(), domain)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c := dialWS(b, ctx, url, domain)
		_ = c.Close(websocket.StatusNormalClosure, "")
		cancel()
	}
}
