package rate

import (
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
)

// BucketCounter is the interface for token bucket storage.
type BucketCounter interface {
	// Take attempts to take n tokens from the bucket identified by key.
	// Returns the number of tokens remaining and whether the tokens were taken.
	Take(key string, n int) (remaining int, ok bool)
	// Config configures the bucket with capacity and refill rate.
	Config(capacity int, refillRate float64)
}

func NewBucketRateLimiter(capacity int, refillDuration time.Duration, options ...BucketOption) *bucketRateLimiter {
	return newBucketRateLimiter(capacity, refillDuration, options...)
}

func newBucketRateLimiter(capacity int, refillDuration time.Duration, options ...BucketOption) *bucketRateLimiter {
	// refillRate is tokens per second to refill to reach capacity over refillDuration
	refillRate := float64(capacity) / refillDuration.Seconds()

	rl := &bucketRateLimiter{
		capacity:       capacity,
		refillRate:     refillRate,
		refillDuration: refillDuration,
		limitVal:       intHeaderVal(capacity),
		retryAfterVal:  intHeaderVal(int(refillDuration.Seconds())),
	}

	for _, opt := range options {
		opt(rl)
	}

	if rl.keyFn == nil {
		rl.keyFn = func(r *http.Request) (string, error) {
			return "*", nil
		}
	}

	if rl.bucketCounter == nil {
		lc := newLocalBucketCounter(capacity, refillRate, refillDuration)
		rl.bucketCounter = lc
		rl.local = lc
	}
	rl.bucketCounter.Config(capacity, refillRate)

	if rl.onRequestLimit == nil {
		rl.onRequestLimit = writeTooManyRequests
	}

	return rl
}

type BucketOption func(*bucketRateLimiter)

type bucketRateLimiter struct {
	capacity       int
	refillRate     float64
	refillDuration time.Duration
	limitVal       []string
	retryAfterVal  []string
	resetCache     unixHeaderCache
	keyFn          KeyFunc
	bucketCounter  BucketCounter
	local          *localBucketCounter
	onRequestLimit http.HandlerFunc
	mu             sync.Mutex
}

func (l *bucketRateLimiter) Counter() BucketCounter {
	return l.bucketCounter
}

func (l *bucketRateLimiter) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, err := l.keyFn(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusPreconditionRequired)
			return
		}

		var remaining int
		var ok bool
		var resetUnix int64

		if l.local != nil {
			now := time.Now()
			remaining, ok = l.local.takeAt(key, getIncrement(r.Context()), now.UnixNano())
			resetUnix = now.Add(l.refillDuration).Unix()
		} else {
			l.mu.Lock()
			remaining, ok = l.bucketCounter.Take(key, getIncrement(r.Context()))
			l.mu.Unlock()
			resetUnix = time.Now().Add(l.refillDuration).Unix()
		}

		hdr := w.Header()
		hdr["X-RateLimit-Limit"] = l.limitVal
		hdr["X-RateLimit-Remaining"] = intHeaderVal(remaining)
		hdr["X-RateLimit-Reset"] = l.resetCache.get(resetUnix)

		if !ok {
			hdr["Retry-After"] = l.retryAfterVal
			l.onRequestLimit(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

type bucket struct {
	tokens        float64
	updatedAtNano int64
}

type bucketShard struct {
	mu            sync.Mutex
	buckets       map[string]bucket
	lastEvictNano int64
	_             [40]byte // pad to avoid false sharing across shards
}

type localBucketCounter struct {
	shards         []bucketShard
	buckets        map[string]*bucket // retained for legacy struct-literal construction in tests
	capacity       int
	refillRate     float64
	refillDuration time.Duration
	lastEvictNano  int64
	mu             sync.Mutex
}

func newLocalBucketCounter(capacity int, refillRate float64, refillDuration time.Duration) *localBucketCounter {
	shards := make([]bucketShard, numCounterShards)
	for i := range shards {
		shards[i].buckets = make(map[string]bucket)
	}
	return &localBucketCounter{
		shards:         shards,
		capacity:       capacity,
		refillRate:     refillRate,
		refillDuration: refillDuration,
	}
}

var _ BucketCounter = &localBucketCounter{}

func (c *localBucketCounter) Config(capacity int, refillRate float64) {
	c.mu.Lock()
	c.capacity = capacity
	c.refillRate = refillRate
	c.mu.Unlock()
}

func (c *localBucketCounter) Take(key string, n int) (remaining int, ok bool) {
	return c.takeAt(key, n, time.Now().UnixNano())
}

func (c *localBucketCounter) takeAt(key string, n int, nowNano int64) (remaining int, ok bool) {
	evictAfter := int64(c.refillDuration * 3)

	if len(c.shards) > 0 {
		s := &c.shards[xxhash.Sum64String(key)&(numCounterShards-1)]
		s.mu.Lock()

		if evictAfter > 0 && nowNano-s.lastEvictNano >= evictAfter {
			s.lastEvictNano = nowNano
			for k, v := range s.buckets {
				if nowNano-v.updatedAtNano >= evictAfter {
					delete(s.buckets, k)
				}
			}
		}

		b, exists := s.buckets[key]
		if !exists {
			b = bucket{
				tokens:        float64(c.capacity),
				updatedAtNano: nowNano,
			}
		}

		elapsed := float64(nowNano-b.updatedAtNano) / 1e9
		b.tokens = math.Min(float64(c.capacity), b.tokens+elapsed*c.refillRate)
		b.updatedAtNano = nowNano

		if b.tokens < float64(n) {
			s.buckets[key] = b
			s.mu.Unlock()
			return int(b.tokens), false
		}

		b.tokens -= float64(n)
		s.buckets[key] = b
		s.mu.Unlock()
		return int(b.tokens), true
	}

	// Fallback path for direct struct-literal construction (e.g. unit tests).
	c.mu.Lock()
	defer c.mu.Unlock()

	if evictAfter > 0 && nowNano-c.lastEvictNano >= evictAfter {
		c.lastEvictNano = nowNano
		for k, v := range c.buckets {
			if nowNano-v.updatedAtNano >= evictAfter {
				delete(c.buckets, k)
			}
		}
	}

	b, exists := c.buckets[key]
	if !exists {
		b = &bucket{
			tokens:        float64(c.capacity),
			updatedAtNano: nowNano,
		}
		c.buckets[key] = b
	}

	elapsed := float64(nowNano-b.updatedAtNano) / 1e9
	b.tokens = math.Min(float64(c.capacity), b.tokens+elapsed*c.refillRate)
	b.updatedAtNano = nowNano

	if b.tokens < float64(n) {
		return int(b.tokens), false
	}

	b.tokens -= float64(n)
	return int(b.tokens), true
}

// BucketLimit creates a new rate limiter middleware using token bucket algorithm.
func BucketLimit(capacity int, refillDuration time.Duration, options ...BucketOption) func(next http.Handler) http.Handler {
	return NewBucketRateLimiter(capacity, refillDuration, options...).Handler
}

// BucketLimitByIP creates a rate limiter using token bucket algorithm keyed by IP.
func BucketLimitByIP(capacity int, refillDuration time.Duration) func(next http.Handler) http.Handler {
	return BucketLimit(capacity, refillDuration, WithBucketKeyFuncs(KeyByIP))
}

// BucketLimitByRealIP creates a rate limiter using token bucket algorithm keyed by real IP.
func BucketLimitByRealIP(capacity int, refillDuration time.Duration) func(next http.Handler) http.Handler {
	return BucketLimit(capacity, refillDuration, WithBucketKeyFuncs(KeyByRealIP))
}

// WithBucketKeyFuncs sets the key functions for the bucket rate limiter.
func WithBucketKeyFuncs(keyFuncs ...KeyFunc) BucketOption {
	return func(rl *bucketRateLimiter) {
		if len(keyFuncs) > 0 {
			rl.keyFn = composedKeyFunc(keyFuncs...)
		}
	}
}

// WithBucketLimitHandler sets the handler called when rate limit is exceeded.
func WithBucketLimitHandler(h http.HandlerFunc) BucketOption {
	return func(rl *bucketRateLimiter) {
		rl.onRequestLimit = h
	}
}

// WithBucketCounter sets a custom bucket counter implementation.
func WithBucketCounter(c BucketCounter) BucketOption {
	return func(rl *bucketRateLimiter) {
		rl.bucketCounter = c
	}
}
