package rate

import (
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const smallIntLimit = 1024

var smallIntHeaderVals [smallIntLimit + 1][]string

func init() {
	for i := range smallIntHeaderVals {
		smallIntHeaderVals[i] = []string{strconv.Itoa(i)}
	}
}

func intHeaderVal(n int) []string {
	if n >= 0 && n <= smallIntLimit {
		return smallIntHeaderVals[n]
	}
	return []string{strconv.Itoa(n)}
}

type cachedUnixHeader struct {
	unix int64
	val  []string
}

type unixHeaderCache struct {
	cur atomic.Pointer[cachedUnixHeader]
}

func (c *unixHeaderCache) get(unix int64) []string {
	if cur := c.cur.Load(); cur != nil && cur.unix == unix {
		return cur.val
	}
	entry := &cachedUnixHeader{
		unix: unix,
		val:  []string{strconv.FormatInt(unix, 10)},
	}
	c.cur.Store(entry)
	return entry.val
}

var (
	contentTypeTextPlain = []string{"text/plain; charset=utf-8"}
	xContentTypeNoSniff  = []string{"nosniff"}
	tooManyRequestsBody  = []byte("Too Many Requests\n")
)

func writeTooManyRequests(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	delete(h, "Content-Length")
	h["Content-Type"] = contentTypeTextPlain
	h["X-Content-Type-Options"] = xContentTypeNoSniff
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(tooManyRequestsBody)
}

func Limit(requestLimit int, windowLength time.Duration, options ...Option) func(next http.Handler) http.Handler {
	return NewRateLimiter(requestLimit, windowLength, options...).Handler
}

type (
	KeyFunc func(r *http.Request) (string, error)
	Option  func(rl *rateLimiter)
)

func LimitAll(requestLimit int, windowLength time.Duration) func(next http.Handler) http.Handler {
	return Limit(requestLimit, windowLength)
}

func LimitByIP(requestLimit int, windowLength time.Duration) func(next http.Handler) http.Handler {
	return Limit(requestLimit, windowLength, WithKeyFuncs(KeyByIP))
}

func LimitByRealIP(requestLimit int, windowLength time.Duration) func(next http.Handler) http.Handler {
	return Limit(requestLimit, windowLength, WithKeyFuncs(KeyByRealIP))
}

// stripPort extracts the host part of a host:port string without allocating on
// bare IPs (including unbracketed IPv6 addresses).
func stripPort(addr string) string {
	if len(addr) == 0 {
		return ""
	}
	if addr[0] == '[' {
		end := strings.IndexByte(addr, ']')
		if end > 0 && end+1 < len(addr) && addr[end+1] == ':' {
			return addr[1:end]
		}
		return addr
	}
	colon := strings.LastIndexByte(addr, ':')
	if colon < 0 {
		return addr
	}
	if strings.IndexByte(addr[:colon], ':') >= 0 {
		// Multiple colons without brackets: bare IPv6 address.
		return addr
	}
	return addr[:colon]
}

func KeyByIP(r *http.Request) (string, error) {
	return canonicalizeIP(stripPort(r.RemoteAddr)), nil
}

func KeyByRealIP(r *http.Request) (string, error) {
	var ip string

	if tcip := r.Header.Get("True-Client-IP"); tcip != "" {
		ip = tcip
	} else if xrip := r.Header.Get("X-Real-IP"); xrip != "" {
		ip = xrip
	} else if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		i := strings.Index(xff, ", ")
		if i == -1 {
			i = len(xff)
		}
		ip = xff[:i]
	} else {
		ip = stripPort(r.RemoteAddr)
	}

	return canonicalizeIP(ip), nil
}

func KeyByEndpoint(r *http.Request) (string, error) {
	return r.URL.Path, nil
}

func WithKeyFuncs(keyFuncs ...KeyFunc) Option {
	return func(rl *rateLimiter) {
		if len(keyFuncs) > 0 {
			rl.keyFn = composedKeyFunc(keyFuncs...)
		}
	}
}

func WithKeyByIP() Option {
	return WithKeyFuncs(KeyByIP)
}

func WithKeyByRealIP() Option {
	return WithKeyFuncs(KeyByRealIP)
}

func WithLimitHandler(h http.HandlerFunc) Option {
	return func(rl *rateLimiter) {
		rl.onRequestLimit = h
	}
}

func WithLimitCounter(c LimitCounter) Option {
	return func(rl *rateLimiter) {
		rl.limitCounter = c
	}
}

func WithNoop() Option {
	return func(rl *rateLimiter) {}
}

func composedKeyFunc(keyFuncs ...KeyFunc) KeyFunc {
	if len(keyFuncs) == 1 {
		return keyFuncs[0]
	}
	return func(r *http.Request) (string, error) {
		var key strings.Builder
		for i := 0; i < len(keyFuncs); i++ {
			k, err := keyFuncs[i](r)
			if err != nil {
				return "", err
			}
			key.WriteString(k)
			key.WriteByte(':')
		}
		return key.String(), nil
	}
}

// canonicalizeIP returns a form of ip suitable for comparison to other IPs.
// For IPv4 addresses, this is simply the whole string.
// For IPv6 addresses, this is the /64 prefix.
func canonicalizeIP(ip string) string {
	isIPv6 := false
	for i := 0; i < len(ip); i++ {
		switch ip[i] {
		case '.':
			// IPv4
			return ip
		case ':':
			// IPv6
			isIPv6 = true
		}
		if isIPv6 {
			break
		}
	}
	if !isIPv6 {
		return ip
	}

	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is6() {
		return ip
	}

	b := addr.As16()
	clear(b[8:])
	return netip.AddrFrom16(b).String()
}
