package baker

import (
	"context"
	"time"
)

// RouteInfo carries the matched route back to an outer handler (for example
// the OTel metrics middleware or the access log) after baker has resolved a
// request to a registered endpoint. Using the matched pattern instead of the
// raw request path keeps metric/label cardinality bounded by the number of
// registered routes rather than by the number of distinct URLs seen.
type RouteInfo struct {
	// Pattern is the matched "domain+path" route, or empty if no route matched.
	Pattern string
	// Container is the backend the request was proxied to, or nil if no route
	// matched.
	Container *Container

	// upstreamStart is when the request was sent to the backend (zero if it
	// never was, e.g. no route matched or a rule rejected it) and
	// upstreamTime how long the backend took until its response was fully
	// relayed. Both are set by the proxy and read by the access log.
	upstreamStart time.Time
	upstreamTime  time.Duration
}

type routeInfoKeyType struct{}

var routeInfoKey routeInfoKeyType

// WithRouteInfo returns a context carrying a RouteInfo and the pointer to it.
// Wrap the request context before invoking baker, then read the RouteInfo
// afterwards to learn which route (if any) handled the request.
//
// If ctx already carries a RouteInfo (an outer middleware installed one), that
// one is returned unchanged so every layer observes the same result.
func WithRouteInfo(ctx context.Context) (context.Context, *RouteInfo) {
	if ri := routeInfoFromContext(ctx); ri != nil {
		return ctx, ri
	}
	ri := &RouteInfo{}
	return context.WithValue(ctx, routeInfoKey, ri), ri
}

func routeInfoFromContext(ctx context.Context) *RouteInfo {
	ri, _ := ctx.Value(routeInfoKey).(*RouteInfo)
	return ri
}
