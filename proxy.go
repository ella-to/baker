package baker

import (
	"context"
	"errors"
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

func proxyErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		// The client went away; there is nobody to answer and nothing wrong
		// with the backend.
		slog.Debug("proxy request canceled", "host", r.Host, "path", r.URL.Path)
	} else {
		slog.Error("proxy backend error", "error", err, "host", r.Host, "path", r.URL.Path)
	}
	w.WriteHeader(http.StatusBadGateway)
}

// forContainer builds the reverse proxy for one container. It is created once
// when the container is routed, so the per-request path does no allocation for
// target selection or header preparation.
func (f *proxyFactory) forContainer(c *Container) *httputil.ReverseProxy {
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

	return &httputil.ReverseProxy{
		Transport:    f.transport,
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
