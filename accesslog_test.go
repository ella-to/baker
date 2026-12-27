package baker_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"ella.to/baker"
	bakerotel "ella.to/baker/internal/otel"
)

// startAccessLoggedProxy routes domain to backend through baker, wrapped the
// same way cmd/baker does it: access log -> otel -> baker.
func startAccessLoggedProxy(t *testing.T, backend http.Handler, domain string) (string, *syncBuffer) {
	t.Helper()
	be := httptest.NewServer(backend)
	t.Cleanup(be.Close)

	srv := baker.NewServer(baker.WithPingDuration(time.Hour))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	c := staticContainer(t, "0123456789abcdef0123", domain, "/*", backendAddr(t, be))
	c.Name = "my-api"
	driver.Add(c)
	waitForDomain(t, srv, domain)

	logs := &syncBuffer{}
	front := httptest.NewServer(baker.AccessLog(logs)(bakerotel.NewHandler(srv)))
	t.Cleanup(front.Close)
	return front.URL, logs
}

var accessLineRe = regexp.MustCompile(
	// The datacat prefix: '$remote_addr - $remote_user [$time_local] "$request" '
	// '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
	// '"$host" $request_time $upstream_response_time'
	`^(\S+) - (\S+) \[([^\]]+)\] "([^"]*)" (\d{3}) (\d+) "([^"]*)" "([^"]*)" "([^"]*)" (\d+\.\d{3}) (\d+\.\d{3}|-) ` +
		`xff="([^"]*)" req_bytes=(\d+) upstream=(\S+) container="([^"]*)" route="([^"]*)" scheme=(\S+)(?: tls=\S+)? trace_id=(\S+)$`)

// Submatch indexes into accessLineRe.
const (
	fRemote = iota + 1
	fUser
	fTime
	fRequest
	fStatus
	fBytesSent
	fReferer
	fUserAgent
	fHost
	fRequestTime
	fUpstreamTime
	fXFF
	fReqBytes
	fUpstream
	fContainer
	fRoute
	fScheme
	fTraceID
)

func parseAccessLine(t *testing.T, line string) []string {
	t.Helper()
	m := accessLineRe.FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("access log line does not match the expected format:\n%s", line)
	}
	return m
}

func TestAccessLogProxiedRequest(t *testing.T) {
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("0123456789"))
	})
	url, logs := startAccessLoggedProxy(t, backend, "api.example.com")

	req, _ := http.NewRequest(http.MethodPost, url+"/users/42?x=1", strings.NewReader(`{"hello":"world"}`))
	req.Host = "api.example.com"
	req.Header.Set("User-Agent", `evil"agent`)
	req.Header.Set("Referer", "https://ref.example.com/")
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	m := parseAccessLine(t, logs.lines()[0])
	expect := map[int]string{
		fRemote:    "127.0.0.1",
		fUser:      "-",
		fRequest:   "POST /users/42?x=1 HTTP/1.1",
		fStatus:    "201",
		fBytesSent: "10",
		fReferer:   "https://ref.example.com/",
		fUserAgent: `evil\x22agent`,
		fHost:      "api.example.com",
		fXFF:       "198.51.100.9",
		fReqBytes:  "17",
		fContainer: "my-api",
		fRoute:     "api.example.com/*",
		fScheme:    "http",
	}
	for i, want := range expect {
		if m[i] != want {
			t.Errorf("field %d = %q, want %q\nline: %s", i, m[i], want, m[0])
		}
	}
	if _, err := time.Parse("02/Jan/2006:15:04:05 -0700", m[fTime]); err != nil {
		t.Errorf("bad time_local %q: %v", m[fTime], err)
	}
	if m[fUpstreamTime] == "-" {
		t.Errorf("upstream_response_time = -, want a duration\nline: %s", m[0])
	}
	if !strings.HasPrefix(m[fUpstream], "127.0.0.1:") {
		t.Errorf("upstream = %q, want the backend address", m[fUpstream])
	}
}

func TestAccessLogTimings(t *testing.T) {
	const delay = 150 * time.Millisecond
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		_, _ = w.Write([]byte("ok"))
	})
	url, logs := startAccessLoggedProxy(t, backend, "slow.example.com")

	req, _ := http.NewRequest(http.MethodGet, url+"/", nil)
	req.Host = "slow.example.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	m := parseAccessLine(t, logs.lines()[0])
	requestTime := parseSeconds(t, m[fRequestTime])
	upstreamTime := parseSeconds(t, m[fUpstreamTime])
	if upstreamTime < delay {
		t.Errorf("upstream_response_time = %v, want >= %v\nline: %s", upstreamTime, delay, m[0])
	}
	if requestTime < upstreamTime {
		t.Errorf("request_time %v < upstream_response_time %v\nline: %s", requestTime, upstreamTime, m[0])
	}
}

func parseSeconds(t *testing.T, s string) time.Duration {
	t.Helper()
	d, err := time.ParseDuration(s + "s")
	if err != nil {
		t.Fatalf("bad seconds value %q: %v", s, err)
	}
	return d
}

func TestAccessLogUnmatchedRoute(t *testing.T) {
	url, logs := startAccessLoggedProxy(t, http.NotFoundHandler(), "known.example.com")

	req, _ := http.NewRequest(http.MethodGet, url+"/nope", nil)
	req.Host = "unknown.example.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	m := parseAccessLine(t, logs.lines()[0])
	if m[fStatus] != "404" || m[fUpstream] != "-" || m[fContainer] != "-" || m[fRoute] != "-" ||
		m[fHost] != "unknown.example.com" || m[fUpstreamTime] != "-" {
		t.Fatalf("unexpected unmatched line: %s", m[0])
	}
}

func TestAccessLogWebSocket(t *testing.T) {
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		typ, msg, err := c.Read(r.Context())
		if err != nil {
			return
		}
		_ = c.Write(r.Context(), typ, msg)
		_ = c.Close(websocket.StatusNormalClosure, "")
	})
	url, logs := startAccessLoggedProxy(t, backend, "ws.example.com")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/socket", &websocket.DialOptions{Host: "ws.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 4096)
	if err := conn.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, _ = conn.Read(ctx) // receive the close frame
	conn.CloseNow()

	deadline := time.Now().Add(5 * time.Second)
	for logs.String() == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	m := parseAccessLine(t, logs.lines()[0])
	if m[fStatus] != "101" {
		t.Fatalf("status = %s, want 101\n%s", m[fStatus], m[0])
	}
	if m[fUpstreamTime] == "-" {
		t.Errorf("upstream_response_time = -, want the connection duration\n%s", m[0])
	}
	// Both directions carried the 4KiB message (plus framing).
	if n := atoi(m[fBytesSent]); n < 4096 {
		t.Errorf("body_bytes_sent = %d, want >= 4096", n)
	}
	if n := atoi(m[fReqBytes]); n < 4096 {
		t.Errorf("req_bytes = %d, want >= 4096", n)
	}
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

func BenchmarkAccessLog(b *testing.B) {
	mw := baker.AccessLog(io.Discard)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	}))

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users?active=true", nil)
		req.Host = "api.example.com"
		req.RemoteAddr = "203.0.113.7:54321"
		req.Header.Set("User-Agent", "Mozilla/5.0")
		req.Header.Set("Referer", "https://example.com/")
		rr := httptest.NewRecorder()
		for pb.Next() {
			rr.Body.Reset()
			rr.Code = 0
			mw.ServeHTTP(rr, req)
		}
	})
}

// BenchmarkAccessLogFile is BenchmarkAccessLog with a real file and many more
// concurrent requests than CPUs, so it includes the cost of the write syscall
// and of requests contending for the log.
func BenchmarkAccessLogFile(b *testing.B) {
	f, err := os.OpenFile(filepath.Join(b.TempDir(), "access.log"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	mw := baker.AccessLog(f)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	b.SetParallelism(64)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users?active=true", nil)
		req.Host = "api.example.com"
		rr := httptest.NewRecorder()
		for pb.Next() {
			mw.ServeHTTP(rr, req)
		}
	})
}
