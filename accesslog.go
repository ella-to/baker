package baker

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// AccessLog returns a middleware that writes one line per request to out. The
// line starts with exactly these nginx fields:
//
//	log_format datacat '$remote_addr - $remote_user [$time_local] "$request" '
//	                   '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
//	                   '"$host" $request_time $upstream_response_time';
//
// followed by key=value fields useful when investigating an incident:
//
//	xff="$http_x_forwarded_for" req_bytes=N upstream=IP:PORT container="NAME" route="DOMAIN/PATH" scheme=http|https [tls=VERSION] trace_id=ID
//
//	  - $time_local is the time the request arrived ($request_time is how long
//	    it took), so long-lived connections such as WebSockets are placed when
//	    they started.
//	  - $request is the raw request line, query string included.
//	  - $request_time and $upstream_response_time are in seconds with
//	    millisecond resolution. $upstream_response_time runs from sending the
//	    request to the backend until its response was fully relayed, and is "-"
//	    when no request reached a backend (no route matched, a rule rejected
//	    the request).
//	  - $body_bytes_sent / req_bytes are the response / request body sizes as
//	    actually transferred. For a WebSocket (status 101) they are the bytes
//	    sent to / received from the client over the whole connection.
//	  - upstream / container / route are "-" when no route matched (404) and
//	    status 499 means the client went away before the backend answered.
//
// The returned middleware is safe to apply to several handlers (for example
// the HTTP and HTTPS servers): all of them share out. Writes to out are never
// concurrent and always carry whole lines; lines that arrive while a write is
// in progress are batched into the next one.
func AccessLog(out io.Writer) func(http.Handler) http.Handler {
	w := newBatchWriter(out)
	return func(next http.Handler) http.Handler {
		return &accessLogHandler{next: next, out: w}
	}
}

// maxPendingLog bounds the bytes queued behind a slow log destination. Once it
// is reached, requests wait for the destination instead of using more memory.
const maxPendingLog = 256 << 10

// batchWriter serializes writes to w without making requests queue on a lock
// that is held across a write syscall. An uncontended Write goes straight to w.
// A Write that finds another one in progress only appends to pending, which a
// background goroutine then writes out in as few calls as possible.
type batchWriter struct {
	w io.Writer

	mu      sync.Mutex
	drained sync.Cond // signaled when pending has been taken or busy cleared
	busy    bool      // a goroutine is writing to w
	pending []byte
	spare   []byte // recycled backing array for pending
}

func newBatchWriter(w io.Writer) *batchWriter {
	b := &batchWriter{w: w}
	b.drained.L = &b.mu
	return b
}

func (b *batchWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	for b.busy && len(b.pending) >= maxPendingLog {
		b.drained.Wait()
	}
	if b.busy {
		b.pending = append(b.pending, p...)
		b.mu.Unlock()
		return len(p), nil
	}
	b.busy = true
	b.mu.Unlock()

	defer b.release()
	return b.w.Write(p)
}

// release ends the caller's turn as the writer, handing any lines queued in
// the meantime to a goroutine so no request pays for the lines of others.
func (b *batchWriter) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) > 0 {
		go b.drain()
		return
	}
	b.busy = false
	b.drained.Broadcast()
}

func (b *batchWriter) drain() {
	b.mu.Lock()
	for len(b.pending) > 0 {
		batch := b.pending
		b.pending = b.spare[:0]
		b.spare = nil
		b.drained.Broadcast()
		b.mu.Unlock()

		_, _ = b.w.Write(batch)

		b.mu.Lock()
		b.spare = batch
	}
	b.busy = false
	b.drained.Broadcast()
	b.mu.Unlock()
}

type accessLogHandler struct {
	next http.Handler
	out  io.Writer
}

var (
	accessLogBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 512)
			return &b
		},
	}
	accessLogRecorderPool = sync.Pool{
		New: func() any {
			return &accessLogRecorder{}
		},
	}
)

type cachedLogTime struct {
	sec    int64
	offset int
	text   string
}

var logTimeCache atomic.Pointer[cachedLogTime]

func appendLogTime(b []byte, t time.Time) []byte {
	sec := t.Unix()
	_, offset := t.Zone()
	if c := logTimeCache.Load(); c != nil && c.sec == sec && c.offset == offset {
		return append(b, c.text...)
	}
	var buf [32]byte
	formatted := t.AppendFormat(buf[:0], accessLogTimeLayout)
	text := string(formatted)
	logTimeCache.Store(&cachedLogTime{sec: sec, offset: offset, text: text})
	return append(b, formatted...)
}

func (h *accessLogHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	rec := accessLogRecorderPool.Get().(*accessLogRecorder)
	rec.ResponseWriter = w
	rec.status = 0
	rec.written = 0
	rec.hijacked = false
	rec.routeInfo = RouteInfo{}

	var body *countingBody
	if r.Body != nil && r.Body != http.NoBody {
		body = &countingBody{ReadCloser: r.Body}
		r.Body = body
	}

	ri := routeInfoFromContext(r.Context())
	if ri == nil {
		ri = &rec.routeInfo
		r = r.WithContext(context.WithValue(r.Context(), routeInfoKey, ri))
	}

	// Log from a defer so the request is recorded even if a handler panics
	// (httputil.ReverseProxy aborts with http.ErrAbortHandler).
	defer func() {
		var reqBytes int64
		if body != nil {
			reqBytes = body.n.Load()
		}
		respBytes := rec.written
		if rec.hijacked {
			reqBytes += rec.tunnelIn.Load()
			respBytes += rec.tunnelOut.Load()
		}

		bp := accessLogBufPool.Get().(*[]byte)
		line := appendAccessLog((*bp)[:0], r, rec, ri, start, time.Since(start), reqBytes, respBytes)
		_, _ = h.out.Write(line)
		if cap(line) <= 4096 {
			*bp = line
			accessLogBufPool.Put(bp)
		}

		// Do not recycle hijacked recorders because tunnel goroutines may still
		// briefly update tunnelIn/tunnelOut after ServeHTTP returns.
		if !rec.hijacked {
			rec.ResponseWriter = nil
			rec.routeInfo = RouteInfo{}
			accessLogRecorderPool.Put(rec)
		}
	}()

	h.next.ServeHTTP(rec, r)
}

const accessLogTimeLayout = "02/Jan/2006:15:04:05 -0700"

func headerFirst(h http.Header, canonicalKey string) string {
	if v := h[canonicalKey]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func stripRemotePort(addr string) string {
	if len(addr) == 0 {
		return ""
	}
	if addr[0] == '[' {
		if end := strings.IndexByte(addr, ']'); end > 0 && end+1 < len(addr) && addr[end+1] == ':' {
			return addr[1:end]
		}
		return addr
	}
	colon := strings.LastIndexByte(addr, ':')
	if colon < 0 || strings.IndexByte(addr[:colon], ':') >= 0 {
		return addr
	}
	return addr[:colon]
}

func appendAccessLog(b []byte, r *http.Request, rec *accessLogRecorder, ri *RouteInfo, start time.Time, took time.Duration, reqBytes, respBytes int64) []byte {
	b = appendEscaped(b, stripRemotePort(r.RemoteAddr))

	b = append(b, " - "...)
	if len(r.Header["Authorization"]) > 0 {
		user, _, _ := r.BasicAuth()
		b = appendEscaped(b, user)
	} else {
		b = append(b, '-')
	}

	b = append(b, " ["...)
	b = appendLogTime(b, start)
	b = append(b, "] \""...)

	b = appendEscapedRaw(b, r.Method)
	b = append(b, ' ')
	uri := r.RequestURI
	if uri == "" {
		uri = r.URL.RequestURI()
	}
	b = appendEscapedRaw(b, uri)
	b = append(b, ' ')
	b = appendEscapedRaw(b, r.Proto)
	b = append(b, "\" "...)

	b = strconv.AppendInt(b, int64(rec.statusCode()), 10)
	b = append(b, ' ')
	b = strconv.AppendInt(b, respBytes, 10)

	b = appendQuoted(b, headerFirst(r.Header, "Referer"))
	b = appendQuoted(b, headerFirst(r.Header, "User-Agent"))
	b = appendQuoted(b, r.Host)

	// $request_time
	b = append(b, ' ')
	b = appendSeconds(b, took)

	// $upstream_response_time
	b = append(b, ' ')
	switch {
	case ri.upstreamTime > 0:
		b = appendSeconds(b, ri.upstreamTime)
	case !ri.upstreamStart.IsZero():
		// The proxy aborted (panicked) before recording the end.
		b = appendSeconds(b, time.Since(ri.upstreamStart))
	default:
		b = append(b, '-')
	}

	b = append(b, " xff="...)
	b = appendQuotedValue(b, headerFirst(r.Header, "X-Forwarded-For"))

	b = append(b, " req_bytes="...)
	b = strconv.AppendInt(b, reqBytes, 10)

	b = append(b, " upstream="...)
	if ri.Container != nil && ri.Container.Addr.IsValid() {
		b = ri.Container.Addr.AppendTo(b)
	} else {
		b = append(b, '-')
	}

	b = append(b, " container="...)
	b = appendQuotedValue(b, containerLabel(ri.Container))

	b = append(b, " route="...)
	b = appendQuotedValue(b, ri.Pattern)

	b = append(b, " scheme="...)
	if r.TLS != nil {
		b = append(b, "https"...)
		b = append(b, " tls="...)
		b = append(b, tlsVersionName(r.TLS.Version)...)
	} else {
		b = append(b, "http"...)
	}

	b = append(b, " trace_id="...)
	b = appendEscaped(b, headerFirst(rec.Header(), "X-Trace-Id"))

	return append(b, '\n')
}

// appendSeconds formats d like nginx's $request_time: seconds with
// millisecond resolution.
func appendSeconds(b []byte, d time.Duration) []byte {
	if d < 0 {
		return strconv.AppendFloat(b, d.Seconds(), 'f', 3, 64)
	}
	ms := (int64(d) + int64(time.Millisecond)/2) / int64(time.Millisecond)
	sec := ms / 1000
	rem := ms % 1000
	b = strconv.AppendInt(b, sec, 10)
	return append(b, '.', byte('0'+rem/100), byte('0'+(rem/10)%10), byte('0'+rem%10))
}

func containerLabel(c *Container) string {
	if c == nil {
		return ""
	}
	if c.Name != "" {
		return c.Name
	}
	return shortID(c.Id)
}

// appendQuoted appends ` "value"`, nginx style ("-" when empty).
func appendQuoted(b []byte, s string) []byte {
	return appendQuotedValue(append(b, ' '), s)
}

func appendQuotedValue(b []byte, s string) []byte {
	b = append(b, '"')
	b = appendEscaped(b, s)
	return append(b, '"')
}

// appendEscaped writes s the way nginx escapes log variables: "-" for an empty
// value, and `"`, `\`, control and non-ASCII bytes as \xHH, so a malicious
// header can never forge or break a log line.
func appendEscaped(b []byte, s string) []byte {
	if s == "" {
		return append(b, '-')
	}
	return appendEscapedRaw(b, s)
}

func appendEscapedRaw(b []byte, s string) []byte {
	const hex = "0123456789ABCDEF"
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' {
			if start < i {
				b = append(b, s[start:i]...)
			}
			b = append(b, '\\', 'x', hex[c>>4], hex[c&0xf])
			start = i + 1
		}
	}
	if start < len(s) {
		b = append(b, s[start:]...)
	}
	return b
}

func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLSv1.3"
	case tls.VersionTLS12:
		return "TLSv1.2"
	case tls.VersionTLS11:
		return "TLSv1.1"
	case tls.VersionTLS10:
		return "TLSv1"
	default:
		return "-"
	}
}

// countingBody counts request body bytes as the proxy reads them. The
// transport may read the body from its own goroutine, hence the atomic.
type countingBody struct {
	io.ReadCloser
	n atomic.Int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// accessLogRecorder captures the status code and response size. It implements
// http.Flusher and http.Hijacker directly (not only through Unwrap) because
// wrappers such as otelhttp only expose the interfaces their inner writer has.
type accessLogRecorder struct {
	http.ResponseWriter
	routeInfo RouteInfo
	status    int
	written   int64
	hijacked  bool

	// Bytes moved over a hijacked (WebSocket) connection. The two directions
	// are copied by separate goroutines that may outlive ServeHTTP briefly.
	tunnelIn  atomic.Int64
	tunnelOut atomic.Int64
}

func (a *accessLogRecorder) statusCode() int {
	if a.status == 0 {
		return http.StatusOK
	}
	return a.status
}

func (a *accessLogRecorder) WriteHeader(code int) {
	// Informational responses (100 Continue, 103 Early Hints) precede the
	// final status, which is the one worth logging.
	if a.status < 200 {
		a.status = code
	}
	a.ResponseWriter.WriteHeader(code)
}

func (a *accessLogRecorder) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	n, err := a.ResponseWriter.Write(p)
	a.written += int64(n)
	return n, err
}

func (a *accessLogRecorder) Flush() {
	if f, ok := a.ResponseWriter.(http.Flusher); ok {
		f.Flush()
		return
	}
	_ = http.NewResponseController(a.ResponseWriter).Flush()
}

func (a *accessLogRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(a.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	// The reverse proxy only hijacks after the backend agreed to switch
	// protocols, and writes the 101 straight to the connection.
	a.status = http.StatusSwitchingProtocols
	a.hijacked = true
	return &countingConn{Conn: conn, in: &a.tunnelIn, out: &a.tunnelOut}, brw, nil
}

func (a *accessLogRecorder) Unwrap() http.ResponseWriter {
	return a.ResponseWriter
}

type countingConn struct {
	net.Conn
	in, out *atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.in.Add(int64(n))
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.out.Add(int64(n))
	return n, err
}

// CloseWrite keeps half-close working for the WebSocket tunnel.
func (c *countingConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errNoCloseWrite
}
