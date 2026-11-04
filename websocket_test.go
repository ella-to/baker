package baker_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"ella.to/baker"
)

// startWSProxy registers backend behind baker and returns the ws:// base URL.
func startWSProxy(t *testing.T, backend http.Handler, domain string) string {
	t.Helper()
	be := httptest.NewServer(backend)
	t.Cleanup(be.Close)

	srv := baker.NewServer(baker.WithPingDuration(time.Hour))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	driver.Add(staticContainer(t, "ws-"+domain, domain, "/*", backendAddr(t, be)))
	waitForDomain(t, srv, domain)

	front := httptest.NewServer(srv)
	t.Cleanup(front.Close)
	return "ws://" + strings.TrimPrefix(front.URL, "http://")
}

// TestWebSocketLargeMessage: the old frame relay used the library default read
// limit and closed the connection on any message over 32KiB.
func TestWebSocketLargeMessage(t *testing.T) {
	base := startWSProxy(t, wsEchoHandler(), "wsbig.example.com")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, _, err := websocket.Dial(ctx, base+"/echo", &websocket.DialOptions{Host: "wsbig.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.SetReadLimit(-1)

	want := bytes.Repeat([]byte("z"), 1<<20)
	if err := c.Write(ctx, websocket.MessageBinary, want); err != nil {
		t.Fatal(err)
	}
	_, got, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("echo mismatch: got %d bytes", len(got))
	}
}

// TestWebSocketSubprotocolAndOrigin: subprotocol negotiation must reach the
// backend, and a backend enforcing the Origin check (the coder/websocket
// default) must see the public Host rather than the container address.
func TestWebSocketSubprotocolAndOrigin(t *testing.T) {
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"chat.v2"}})
		if err != nil {
			return
		}
		defer c.CloseNow()
		_ = c.Write(r.Context(), websocket.MessageText, []byte(c.Subprotocol()))
	})
	base := startWSProxy(t, backend, "wsproto.example.com")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, _, err := websocket.Dial(ctx, base+"/", &websocket.DialOptions{
		Host:         "wsproto.example.com",
		Subprotocols: []string{"chat.v2"},
		HTTPHeader:   http.Header{"Origin": []string{"https://wsproto.example.com"}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()

	if c.Subprotocol() != "chat.v2" {
		t.Fatalf("client negotiated subprotocol %q, want chat.v2", c.Subprotocol())
	}
	_, got, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "chat.v2" {
		t.Fatalf("backend negotiated subprotocol %q, want chat.v2", got)
	}
}

// TestWebSocketConnectionHeaderTokenList: browsers like Firefox send
// "Connection: keep-alive, Upgrade".
func TestWebSocketConnectionHeaderTokenList(t *testing.T) {
	base := startWSProxy(t, wsEchoHandler(), "wsff.example.com")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http"+strings.TrimPrefix(base, "ws")+"/echo", nil)
	req.Host = "wsff.example.com"
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")

	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d, want 101", resp.StatusCode)
	}
}
