// Package otel provides OTel instrumentation for ella.to/baker without
// touching the baker package itself. Wrap a baker server with NewHandler
// and every inbound request produces a span (kind=Server) and three RED
// metrics (request count, error count, duration histogram).
//
//	srv := baker.NewServer(...)
//	srv.RegisterDriver(docker.RegisterDriver)
//	handler := otel.NewHandler(srv)
//	http.ListenAndServe(":80", handler)
//
// Because baker is an HTTP reverse proxy, NewHandler also surfaces the
// active trace id as the X-Trace-Id response header so callers can pivot
// from a request to its Tempo trace, and uses WithPublicEndpoint by
// default since baker is the edge of the system.
package otel

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"

	"ella.to/baker"
	otelella "ella.to/otel"
	otelconfig "ella.to/otel/config"
	otelhttp "ella.to/otel/http"
	oteltrace "ella.to/otel/trace"
)

const (
	meterName          = "ella.to/baker"
	maxCachedAttrSets  = 4096
)

var statusCodeStrings [600]string

func init() {
	for i := 100; i < len(statusCodeStrings); i++ {
		statusCodeStrings[i] = strconv.Itoa(i)
	}
}

func statusCodeString(code int) string {
	if code >= 100 && code < len(statusCodeStrings) {
		return statusCodeStrings[code]
	}
	return strconv.Itoa(code)
}

func Init(ctx context.Context, version string) func() {
	otelConfig := otelconfig.FromEnv()
	otelConfig.ServiceName = "baker"
	otelConfig.ServiceVersion = version

	otelShutdown, err := otelella.Init(ctx, otelConfig)
	if err != nil {
		slog.ErrorContext(ctx, "failed to initialize OpenTelemetry", "error", err)
		os.Exit(1)
	}

	return func() {
		if err = otelShutdown(context.WithoutCancel(ctx)); err != nil {
			slog.ErrorContext(ctx, "failed to shutdown OpenTelemetry", "error", err)
		}
	}
}

type handlerOptions struct {
	operation       string
	publicEndpoint  bool
	skipMetrics     bool
	skipHeader      bool
	extraOptionsFns []otelhttp.HandlerOption
}

// Option configures NewHandler.
type Option func(*handlerOptions)

// WithOperation overrides the operation name used as the default span
// name. Defaults to "baker.proxy".
func WithOperation(name string) Option {
	return func(o *handlerOptions) { o.operation = name }
}

// WithPublicEndpoint signals that this handler accepts traffic from
// untrusted callers. Default true.
func WithPublicEndpoint(public bool) Option {
	return func(o *handlerOptions) { o.publicEndpoint = public }
}

// WithoutMetrics disables the RED metrics emitted alongside spans. Useful
// when the caller already runs their own metrics middleware (for example
// the existing baker prometheus exporter).
func WithoutMetrics() Option {
	return func(o *handlerOptions) { o.skipMetrics = true }
}

// WithoutTraceIDHeader disables the X-Trace-Id response header.
func WithoutTraceIDHeader() Option {
	return func(o *handlerOptions) { o.skipHeader = true }
}

// NewHandler returns an http.Handler that wraps next with OTel tracing and
// metrics suitable for the baker reverse proxy edge.
func NewHandler(next http.Handler, opts ...Option) http.Handler {
	o := &handlerOptions{
		operation:      "baker.proxy",
		publicEndpoint: true,
	}
	for _, fn := range opts {
		fn(o)
	}

	h := next
	if !o.skipMetrics {
		h = newMetricsMiddleware(h)
	}

	httpOpts := []otelhttp.HandlerOption{
		otelhttp.WithOperation(o.operation),
	}
	if o.publicEndpoint {
		httpOpts = append(httpOpts, otelhttp.WithPublicEndpoint())
	}
	if o.skipHeader {
		httpOpts = append(httpOpts, otelhttp.WithoutTraceIDHeader())
	}
	httpOpts = append(httpOpts, o.extraOptionsFns...)

	return otelhttp.NewHandler(h, httpOpts...)
}

// Disabled reports whether telemetry is turned off (ELLA_OTEL_DISABLED).
func Disabled() bool {
	return otelconfig.FromEnv().Disabled
}

// NewDisabledHandler is the counterpart of NewHandler for when telemetry is
// disabled. It skips the span and metric bookkeeping that no-op providers would
// discard anyway, and keeps the one visible effect: a request that carries a
// valid traceparent gets its trace id back as the X-Trace-Id response header.
func NewDisabledHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header["Traceparent"]) > 0 {
			ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
			if id := oteltrace.IDFromContext(ctx); id != "" {
				w.Header().Set(otelhttp.TraceIDHeader, id)
			}
		}
		next.ServeHTTP(w, r)
	})
}

type metricAttrKey struct {
	host   string
	method string
	route  string
	status int
}

var statusRecorderPool = sync.Pool{
	New: func() any {
		return &statusRecorder{}
	},
}

// metricsMiddleware emits RED metrics for every request flowing through
// the baker proxy, using the OTel global meter provider.
type metricsMiddleware struct {
	next          http.Handler
	requests      metric.Int64Counter
	errors        metric.Int64Counter
	duration      metric.Float64Histogram
	attrCache     sync.Map // metricAttrKey -> *metricOpts
	attrCacheSize atomic.Int64
}

func newMetricsMiddleware(next http.Handler) *metricsMiddleware {
	meter := otel.Meter(meterName)

	requests, err := meter.Int64Counter(
		"baker.http.requests",
		metric.WithDescription("Number of HTTP requests handled by baker."),
		metric.WithUnit("{request}"),
	)
	if err != nil {
		panic(err)
	}
	errors, err := meter.Int64Counter(
		"baker.http.errors",
		metric.WithDescription("Number of HTTP requests with status >= 500."),
		metric.WithUnit("{error}"),
	)
	if err != nil {
		panic(err)
	}
	duration, err := meter.Float64Histogram(
		"baker.http.duration",
		metric.WithDescription("Duration of HTTP requests handled by baker."),
		metric.WithUnit("s"),
	)
	if err != nil {
		panic(err)
	}

	return &metricsMiddleware{next: next, requests: requests, errors: errors, duration: duration}
}

// metricOpts holds the prebuilt option slices for one attribute set, so
// recording a measurement does not allocate a variadic slice per call.
type metricOpts struct {
	add    []metric.AddOption
	record []metric.RecordOption
}

func newMetricOpts(host, method, route string, status int) *metricOpts {
	attrs := metric.WithAttributeSet(attribute.NewSet(
		attribute.String("http.host", host),
		attribute.String("http.method", method),
		attribute.String("http.route", route),
		attribute.String("http.status_code", statusCodeString(status)),
	))
	return &metricOpts{
		add:    []metric.AddOption{attrs},
		record: []metric.RecordOption{attrs},
	}
}

func (m *metricsMiddleware) metricOpts(host, method, route string, status int) *metricOpts {
	if route == "unmatched" {
		return newMetricOpts(host, method, route, status)
	}

	key := metricAttrKey{host: host, method: method, route: route, status: status}
	if v, ok := m.attrCache.Load(key); ok {
		return v.(*metricOpts)
	}
	opts := newMetricOpts(host, method, route, status)
	if m.attrCacheSize.Load() < maxCachedAttrSets {
		if _, loaded := m.attrCache.LoadOrStore(key, opts); !loaded {
			m.attrCacheSize.Add(1)
		}
	}
	return opts
}

func (m *metricsMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := statusRecorderPool.Get().(*statusRecorder)
	rec.ResponseWriter = w
	rec.status = http.StatusOK
	rec.wroteHeader = false
	rec.hijacked = false

	// Carry a RouteInfo so baker can report which registered route handled the
	// request. Using the matched route pattern (not the raw URL path) as the
	// metric attribute keeps time-series cardinality bounded by the number of
	// registered routes instead of growing without bound across distinct URLs.
	origCtx := r.Context()
	ctx, routeInfo := baker.WithRouteInfo(origCtx)
	if ctx != origCtx {
		r = r.WithContext(ctx)
	}
	m.next.ServeHTTP(rec, r)

	status := rec.status
	hijacked := rec.hijacked
	if !hijacked {
		rec.ResponseWriter = nil
		statusRecorderPool.Put(rec)
	}

	route := routeInfo.Pattern
	if route == "" {
		route = "unmatched"
	}

	opts := m.metricOpts(r.Host, r.Method, route, status)

	m.requests.Add(ctx, 1, opts.add...)
	if status >= 500 {
		m.errors.Add(ctx, 1, opts.add...)
	}
	m.duration.Record(ctx, time.Since(start).Seconds(), opts.record...)
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	hijacked    bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

// Hijack is required so the wrapped handler stays compatible with baker's
// WebSocket upgrade path. Returning an error rather than panicking lets
// callers fail gracefully when the underlying writer does not support it.
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("otelbaker: response writer does not support hijacking")
	}
	s.hijacked = true
	return hj.Hijack()
}

// Flush forwards to the underlying writer when supported, so streaming
// responses (SSE, chunked transfer) flush promptly.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}
