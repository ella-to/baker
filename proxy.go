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
	"strings"
	"sync"
	"time"
)

const proxyBufferSize = 128 * 1024

// bufferPool is a sync.Pool-backed httputil.BufferPool so the ReverseProxy
// reuses 128KiB copy buffers across requests instead of allocating one per
// proxied response. Storing *[proxyBufferSize]byte pointers avoids boxing a
// slice header on Put.
type bufferPool struct {
	pool sync.Pool
}

func newBufferPool() *bufferPool {
	return &bufferPool{
		pool: sync.Pool{
			New: func() any {
				return new([proxyBufferSize]byte)
			},
		},
	}
}

func (b *bufferPool) Get() []byte {
	return b.pool.Get().(*[proxyBufferSize]byte)[:]
}

func (b *bufferPool) Put(p []byte) {
	if cap(p) == proxyBufferSize {
		b.pool.Put((*[proxyBufferSize]byte)(p[:proxyBufferSize]))
	}
}

// proxyFactory holds what every per-container reverse proxy shares: the
// connection pool (transport), the copy buffer pool and the error handler.
type proxyFactory struct {
	transport      *http.Transport
	timedTransport http.RoundTripper
	bufferPool     httputil.BufferPool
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
		ReadBufferSize:        32 * 1024,
		WriteBufferSize:       32 * 1024,
		// A proxy must pass the body through as the backend encoded it. With
		// compression enabled the transport would add "Accept-Encoding: gzip"
		// for clients that did not ask for it and then spend CPU decompressing
		// the response.
		DisableCompression: true,
	}

	return &proxyFactory{
		transport:      transport,
		timedTransport: timedTransport{transport},
		bufferPool:     newBufferPool(),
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

type staticHeader struct {
	key string
	val []string
}

var (
	xfpHTTP  = []string{"http"}
	xfpHTTPS = []string{"https"}
)

// splitHostPortFast extracts the host from a valid host:port string without
// allocating an error when RemoteAddr has no port.
func splitHostPortFast(addr string) (string, bool) {
	if len(addr) == 0 {
		return "", false
	}
	if addr[0] == '[' {
		end := strings.IndexByte(addr, ']')
		if end < 1 || end+1 >= len(addr) || addr[end+1] != ':' {
			return "", false
		}
		return addr[1:end], true
	}
	colon := strings.LastIndexByte(addr, ':')
	if colon < 0 || strings.IndexByte(addr[:colon], ':') >= 0 {
		return "", false
	}
	return addr[:colon], true
}

// setXForwarded mirrors httputil.ProxyRequest.SetXForwarded while avoiding
// per-request canonicalization scans and separate slice allocations for each
// header.
func setXForwarded(pr *httputil.ProxyRequest) {
	outHdr := pr.Out.Header
	clientIP, ok := splitHostPortFast(pr.In.RemoteAddr)
	if ok {
		prior := outHdr["X-Forwarded-For"]
		if len(prior) > 0 {
			clientIP = strings.Join(prior, ", ") + ", " + clientIP
		}
		// Pack both single-element slices into one backing array.
		vals := [2]string{clientIP, pr.In.Host}
		outHdr["X-Forwarded-For"] = vals[0:1:1]
		outHdr["X-Forwarded-Host"] = vals[1:2:2]
	} else {
		delete(outHdr, "X-Forwarded-For")
		outHdr["X-Forwarded-Host"] = []string{pr.In.Host}
	}

	if pr.In.TLS == nil {
		outHdr["X-Forwarded-Proto"] = xfpHTTP
	} else {
		outHdr["X-Forwarded-Proto"] = xfpHTTPS
	}
}

// forContainer builds the reverse proxy for one container. It is created once
// when the container is routed, so the per-request path does minimal allocation
// for target selection or header preparation.
//
// The same proxy also serves WebSocket (and any other protocol) upgrades:
// httputil.ReverseProxy forwards the upgrade request and, once the backend
// answers 101 Switching Protocols, splices the two connections together as a
// raw byte stream. That avoids decoding and re-encoding every frame, and keeps
// subprotocols, extensions, close codes and message sizes intact.
func (f *proxyFactory) forContainer(c *Container) http.Handler {
	targetHost := c.Addr.String()

	var hostOverride string
	headers := make([]staticHeader, 0, len(c.Meta.Static.Headers))
	for k, v := range c.Meta.Static.Headers {
		if strings.EqualFold(k, "host") {
			hostOverride = v
			continue
		}
		headers = append(headers, staticHeader{
			key: http.CanonicalHeaderKey(k),
			val: []string{v},
		})
	}

	return &httputil.ReverseProxy{
		Transport:    f.timedTransport,
		BufferPool:   f.bufferPool,
		ErrorHandler: proxyErrorHandler,
		Rewrite: func(pr *httputil.ProxyRequest) {
			outURL := pr.Out.URL
			outURL.Scheme = "http"
			outURL.Host = targetHost
			if !strings.HasPrefix(outURL.Path, "/") {
				outURL.Path = "/" + outURL.Path
			}
			if outURL.RawPath != "" && !strings.HasPrefix(outURL.RawPath, "/") {
				outURL.RawPath = "/" + outURL.RawPath
			}

			setXForwarded(pr)

			switch {
			case hostOverride != "":
				pr.Out.Host = hostOverride
			case isUpgradeRequest(pr.In):
				// Keep the public host for upgrades: WebSocket servers commonly
				// verify the Origin header against Host, which would fail
				// against the container's IP address.
				pr.Out.Host = pr.In.Host
			default:
				pr.Out.Host = ""
			}

			for _, h := range headers {
				pr.Out.Header[h.key] = h.val
			}

			if slog.Default().Enabled(pr.In.Context(), slog.LevelDebug) {
				slog.Debug("rewriting url", "from", pr.In.URL.String(), "to", pr.Out.URL.String())
			}
		},
	}
}

// The upstream response time ($upstream_response_time in nginx) runs from the
// moment the request is sent to the backend until the backend's response has
// been fully relayed, i.e. it excludes time spent in rules (rate limiting, ...)
// before proxying. For a WebSocket it covers the whole connection, as in nginx.
//
// timedTransport marks the start when the request is handed to the transport
// and Server.ServeHTTP marks the end when the handler returns. Both run on the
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

// isUpgradeRequest reports whether r asks to switch protocols, e.g. WebSocket.
// Connection is a comma separated token list ("keep-alive, Upgrade" is what
// Firefox sends), so a plain equality check is not enough.
func isUpgradeRequest(r *http.Request) bool {
	vals := r.Header["Upgrade"]
	if len(vals) == 0 || vals[0] == "" {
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
// a pooled 64KiB buffer only while a burst is in flight.

const (
	tunnelSmallBufferSize = 8 << 10
	tunnelLargeBufferSize = 64 << 10
)

var (
	tunnelLargePool = sync.Pool{
		New: func() any {
			return new([tunnelLargeBufferSize]byte)
		},
	}
	tunnelSmallPool = sync.Pool{
		New: func() any {
			return new([tunnelSmallBufferSize]byte)
		},
	}
)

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
	smallArr := tunnelSmallPool.Get().(*[tunnelSmallBufferSize]byte)
	defer tunnelSmallPool.Put(smallArr)
	small := smallArr[:]
	buf := small
	var largeArr *[tunnelLargeBufferSize]byte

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
		case n == len(buf) && largeArr == nil:
			// The small buffer filled up: more data is likely queued, switch
			// to a large pooled buffer for the burst.
			largeArr = tunnelLargePool.Get().(*[tunnelLargeBufferSize]byte)
			buf = largeArr[:]
		case n < len(buf) && largeArr != nil:
			// Burst drained: give the large buffer back before blocking on
			// a possibly idle connection.
			tunnelLargePool.Put(largeArr)
			largeArr = nil
			buf = small
		}
	}

	if largeArr != nil {
		tunnelLargePool.Put(largeArr)
	}
	return written, err
}
