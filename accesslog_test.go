package baker_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
	`^(\S+) - (\S+) \[([^\]]+)\] "([^"]*)" (\d{3}) (\d+) "([^"]*)" "([^"]*)" "([^"]*)" "([^"]*)" ` +
		`req_bytes=(\d+) rt=(\d+\.\d{3}) upstream=(\S+) container="([^"]*)" route="([^"]*)" scheme=(\S+) trace_id=(\S+)$`)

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
		1:  "127.0.0.1",
		2:  "-",
		4:  "POST /users/42?x=1 HTTP/1.1",
		5:  "201",
		6:  "10",
		7:  "https://ref.example.com/",
		8:  `evil\x22agent`,
		9:  "198.51.100.9",
		10: "api.example.com",
		11: "17",
		14: "my-api",
		15: "api.example.com/*",
		16: "http",
	}
	for i, want := range expect {
		if m[i] != want {
			t.Errorf("field %d = %q, want %q\nline: %s", i, m[i], want, m[0])
		}
	}
	if _, err := time.Parse("02/Jan/2006:15:04:05 -0700", m[3]); err != nil {
		t.Errorf("bad time_local %q: %v", m[3], err)
	}
	if !strings.HasPrefix(m[13], "127.0.0.1:") {
		t.Errorf("upstream = %q, want the backend address", m[13])
	}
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
	if m[5] != "404" || m[13] != "-" || m[14] != "-" || m[15] != "-" || m[10] != "unknown.example.com" {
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
	if m[5] != "101" {
		t.Fatalf("status = %s, want 101\n%s", m[5], m[0])
	}
	// Both directions carried the 4KiB message (plus framing).
	if n := atoi(m[6]); n < 4096 {
		t.Errorf("body_bytes_sent = %d, want >= 4096", n)
	}
	if n := atoi(m[11]); n < 4096 {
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
