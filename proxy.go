package baker

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

// bufferPool is a sync.Pool-backed httputil.BufferPool so the ReverseProxy
// reuses 32KiB copy buffers across requests instead of allocating one per
// proxied response.
type bufferPool struct {
	pool sync.Pool
}

func newBufferPool() *bufferPool {
	return &bufferPool{
		pool: sync.Pool{
			New: func() any {
				b := make([]byte, 32*1024)
				return &b
			},
		},
	}
}

func (b *bufferPool) Get() []byte  { return *(b.pool.Get().(*[]byte)) }
func (b *bufferPool) Put(p []byte) { b.pool.Put(&p) }

// proxyFactory holds what every per-container reverse proxy shares: the
// connection pool (transport), the copy buffer pool and the error handler.
type proxyFactory struct {
	transport  *http.Transport
	bufferPool httputil.BufferPool
}

func newProxyFactory() *proxyFactory {
	transport := &http.Transport{
		// Backends are containers reached directly on the docker network;
		// routing them through HTTP_PROXY from the environment is never
		// intended (and costs a NO_PROXY match on every request).
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		// Keep enough idle connections per backend that bursts of concurrent
		// requests reuse connections instead of opening (and leaving in
		// TIME_WAIT) a new one per request. MaxIdleConns 0 means no global cap;
		// IdleConnTimeout still reaps unused connections.
		MaxIdleConns:          0,
		MaxIdleConnsPerHost:   1024,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		// A proxy must pass the body through as the backend encoded it. With
		// compression enabled the transport would add "Accept-Encoding: gzip"
		// for clients that did not ask for it and then spend CPU decompressing
		// the response.
		DisableCompression: true,
	}

	return &proxyFactory{
		transport:  transport,
		bufferPool: newBufferPool(),
	}
}

// statusClientClosedRequest is nginx's non-standard "client closed request".
const statusClientClosedRequest = 499

func proxyErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		// The client went away; there is nobody to answer and nothing wrong
		// with the backend.
		// Nobody reads the response; 499 is what nginx records for this so
		// it is distinguishable from a backend failure in the access log.
		slog.Debug("proxy request canceled", "host", r.Host, "path", r.URL.Path)
		w.WriteHeader(statusClientClosedRequest)
		return
	}
	slog.Error("proxy backend error", "error", err, "host", r.Host, "path", r.URL.Path)
	w.WriteHeader(http.StatusBadGateway)
}

// forContainer builds the reverse proxy for one container. It is created once
// when the container is routed, so the per-request path does no allocation for
// target selection or header preparation.
//
// The same proxy also serves WebSocket (and any other protocol) upgrades:
// httputil.ReverseProxy forwards the upgrade request and, once the backend
// answers 101 Switching Protocols, splices the two connections together as a
// raw byte stream. That avoids decoding and re-encoding every frame, and keeps
// subprotocols, extensions, close codes and message sizes intact.
//
// The returned handler also measures the upstream response time for the access
// log (see upstreamTimer).
func (f *proxyFactory) forContainer(c *Container) http.Handler {
	target := &url.URL{Scheme: "http", Host: c.Addr.String()}

	var hostOverride string
	headers := make([][2]string, 0, len(c.Meta.Static.Headers))
	for k, v := range c.Meta.Static.Headers {
		if strings.EqualFold(k, "host") {
			hostOverride = v
			continue
		}
		headers = append(headers, [2]string{http.CanonicalHeaderKey(k), v})
	}

	return upstreamTimer{&httputil.ReverseProxy{
		Transport:    timedTransport{f.transport},
		BufferPool:   f.bufferPool,
		ErrorHandler: proxyErrorHandler,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()

			switch {
			case hostOverride != "":
				pr.Out.Host = hostOverride
			case isUpgradeRequest(pr.In):
				// Keep the public host for upgrades: WebSocket servers commonly
				// verify the Origin header against Host, which would fail
				// against the container's IP address.
				pr.Out.Host = pr.In.Host
			}

			for _, h := range headers {
				pr.Out.Header[h[0]] = []string{h[1]}
			}

			if slog.Default().Enabled(pr.In.Context(), slog.LevelDebug) {
				slog.Debug("rewriting url", "from", pr.In.URL.String(), "to", pr.Out.URL.String())
			}
		},
	}}
}

// The upstream response time ($upstream_response_time in nginx) runs from the
// moment the request is sent to the backend until the backend's response has
// been fully relayed, i.e. it excludes time spent in rules (rate limiting, ...)
// before proxying. For a WebSocket it covers the whole connection, as in nginx.
//
// timedTransport marks the start when the request is handed to the transport
// and upstreamTimer the end when the reverse proxy returns. Both run on the
// request's goroutine (ReverseProxy calls RoundTrip synchronously), so the
// RouteInfo fields need no synchronization.
type timedTransport struct {
	http.RoundTripper
}

func (t timedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if ri := routeInfoFromContext(r.Context()); ri != nil && ri.upstreamStart.IsZero() {
		ri.upstreamStart = time.Now()
	}
	return t.RoundTripper.RoundTrip(r)
}

type upstreamTimer struct {
	proxy *httputil.ReverseProxy
}

func (u upstreamTimer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.proxy.ServeHTTP(w, r)
	if ri := routeInfoFromContext(r.Context()); ri != nil && !ri.upstreamStart.IsZero() {
		ri.upstreamTime = time.Since(ri.upstreamStart)
	}
}

// isUpgradeRequest reports whether r asks to switch protocols, e.g. WebSocket.
// Connection is a comma separated token list ("keep-alive, Upgrade" is what
// Firefox sends), so a plain equality check is not enough.
func isUpgradeRequest(r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	for _, v := range r.Header["Connection"] {
		for token := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// Upgraded (WebSocket) connections are long-lived and mostly idle. The stock
// ReverseProxy tunnels them with io.Copy, which pins a fresh 32KiB buffer per
// direction for the whole life of the connection (64KiB per socket, idle or
// not). upgradeResponseWriter hands ReverseProxy a hijacked connection that
// implements io.ReaderFrom / io.WriterTo, so both io.Copy calls run
// tunnelCopy instead: a small (8KiB) per-direction buffer while traffic is light, and
// a pooled 32KiB buffer only while a burst is in flight.

const tunnelSmallBufferSize = 8 << 10

var tunnelBufferPool = newBufferPool()

type upgradeResponseWriter struct {
	http.ResponseWriter
}

func (u upgradeResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(u.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return &tunnelConn{Conn: conn}, brw, nil
}

func (u upgradeResponseWriter) Unwrap() http.ResponseWriter {
	return u.ResponseWriter
}

type tunnelConn struct {
	net.Conn
}

var errNoCloseWrite = errors.New("connection does not support half-close")

// ReadFrom is used by io.Copy(client, backend).
func (c *tunnelConn) ReadFrom(r io.Reader) (int64, error) {
	return tunnelCopy(c.Conn, r)
}

// WriteTo is used by io.Copy(backend, client).
func (c *tunnelConn) WriteTo(w io.Writer) (int64, error) {
	return tunnelCopy(w, c.Conn)
}

// CloseWrite propagates a half-close, which ReverseProxy relies on when one
// side finishes sending.
func (c *tunnelConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errNoCloseWrite
}

func tunnelCopy(dst io.Writer, src io.Reader) (written int64, err error) {
	small := make([]byte, tunnelSmallBufferSize)
	buf := small

	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			nw, werr := dst.Write(buf[:n])
			written += int64(nw)
			if werr != nil {
				err = werr
				break
			}
			if nw != n {
				err = io.ErrShortWrite
				break
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				err = rerr
			}
			break
		}

		switch {
		case n == len(buf) && len(buf) == len(small):
			// The small buffer filled up: more data is likely queued, switch
			// to a large pooled buffer for the burst.
			buf = tunnelBufferPool.Get()
		case n < len(buf) && len(buf) != len(small):
			// Burst drained: give the large buffer back before blocking on
			// a possibly idle connection.
			tunnelBufferPool.Put(buf)
			buf = small
		}
	}

	if len(buf) != len(small) {
		tunnelBufferPool.Put(buf)
	}
	return written, err
}
