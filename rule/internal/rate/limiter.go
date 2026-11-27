package rate

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
)

const numCounterShards = 64

type LimitCounter interface {
	Config(requestLimit int, windowLength time.Duration)
	Increment(key string, currentWindow time.Time) error
	IncrementBy(key string, currentWindow time.Time, amount int) error
	Get(key string, currentWindow, previousWindow time.Time) (int, int, error)
}

func NewRateLimiter(requestLimit int, windowLength time.Duration, options ...Option) *rateLimiter {
	return newRateLimiter(requestLimit, windowLength, options...)
}

func newRateLimiter(requestLimit int, windowLength time.Duration, options ...Option) *rateLimiter {
	rl := &rateLimiter{
		requestLimit:  requestLimit,
		windowLength:  windowLength,
		limitVal:      intHeaderVal(requestLimit),
		retryAfterVal: intHeaderVal(int(windowLength.Seconds())),
	}

	for _, opt := range options {
		opt(rl)
	}

	if rl.keyFn == nil {
		rl.keyFn = func(r *http.Request) (string, error) {
			return "*", nil
		}
	}

	if rl.limitCounter == nil {
		lc := newLocalCounter(windowLength)
		rl.limitCounter = lc
		rl.local = lc
	}
	rl.limitCounter.Config(requestLimit, windowLength)

	if rl.onRequestLimit == nil {
		rl.onRequestLimit = writeTooManyRequests
	}

	return rl
}

type rateLimiter struct {
	requestLimit   int
	windowLength   time.Duration
	limitVal       []string
	retryAfterVal  []string
	resetCache     unixHeaderCache
	keyFn          KeyFunc
	limitCounter   LimitCounter
	local          *localCounter
	onRequestLimit http.HandlerFunc
	mu             sync.Mutex
}

func (l *rateLimiter) Counter() LimitCounter {
	return l.limitCounter
}

func (l *rateLimiter) Status(key string) (bool, float64, error) {
	t := time.Now().UTC()
	currentWindow := t.Truncate(l.windowLength)
	previousWindow := currentWindow.Add(-l.windowLength)

	currCount, prevCount, err := l.limitCounter.Get(key, currentWindow, previousWindow)
	if err != nil {
		return false, 0, err
	}

	diff := t.Sub(currentWindow)
	rate := float64(prevCount)*(float64(l.windowLength)-float64(diff))/float64(l.windowLength) + float64(currCount)

	if rate > float64(l.requestLimit) {
		return false, rate, nil
	}
	return true, rate, nil
}

func (l *rateLimiter) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, err := l.keyFn(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusPreconditionRequired)
			return
		}

		hdr := w.Header()
		hdr["X-RateLimit-Limit"] = l.limitVal

		if l.local != nil {
			now := time.Now()
			remaining, resetUnix, allowed := l.local.allowAndIncrement(key, now, l.requestLimit, getIncrement(r.Context()))
			hdr["X-RateLimit-Reset"] = l.resetCache.get(resetUnix)
			hdr["X-RateLimit-Remaining"] = intHeaderVal(remaining)

			if !allowed {
				hdr["Retry-After"] = l.retryAfterVal
				l.onRequestLimit(w, r)
				return
			}

			next.ServeHTTP(w, r)
			return
		}

		currentWindow := time.Now().UTC().Truncate(l.windowLength)
		hdr["X-RateLimit-Reset"] = l.resetCache.get(currentWindow.Add(l.windowLength).Unix())

		l.mu.Lock()
		_, rate, err := l.Status(key)
		if err != nil {
			l.mu.Unlock()
			http.Error(w, err.Error(), http.StatusPreconditionRequired)
			return
		}
		nrate := int(math.Round(rate))

		remaining := 0
		if l.requestLimit > nrate {
			remaining = l.requestLimit - nrate
		}
		hdr["X-RateLimit-Remaining"] = intHeaderVal(remaining)

		if nrate >= l.requestLimit {
			l.mu.Unlock()
			hdr["Retry-After"] = l.retryAfterVal
			l.onRequestLimit(w, r)
			return
		}

		err = l.limitCounter.IncrementBy(key, currentWindow, getIncrement(r.Context()))
		if err != nil {
			l.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		l.mu.Unlock()

		next.ServeHTTP(w, r)
	})
}

type counterKey struct {
	keyHash uint64
	window  int64
}

type count struct {
	value         int
	updatedAtNano int64
}

type counterShard struct {
	mu            sync.Mutex
	counters      map[counterKey]count
	lastEvictNano int64
	_             [40]byte // pad to avoid false sharing across shards
}

type localCounter struct {
	shards       [numCounterShards]counterShard
	windowLength time.Duration
}

func newLocalCounter(windowLength time.Duration) *localCounter {
	c := &localCounter{
		windowLength: windowLength,
	}
	for i := range c.shards {
		c.shards[i].counters = make(map[counterKey]count)
	}
	return c
}

var _ LimitCounter = &localCounter{}

func (c *localCounter) Config(requestLimit int, windowLength time.Duration) {
	c.windowLength = windowLength
}

func (c *localCounter) Increment(key string, currentWindow time.Time) error {
	return c.IncrementBy(key, currentWindow, 1)
}

func (c *localCounter) IncrementBy(key string, currentWindow time.Time, amount int) error {
	nowNano := time.Now().UnixNano()
	keyHash := xxhash.Sum64String(key)
	ck := counterKey{keyHash: keyHash, window: currentWindow.Unix()}
	evictAfter := int64(c.windowLength * 3)

	s := &c.shards[keyHash&(numCounterShards-1)]
	s.mu.Lock()
	c.evictShardLocked(s, nowNano, evictAfter)
	v := s.counters[ck]
	v.value += amount
	v.updatedAtNano = nowNano
	s.counters[ck] = v
	s.mu.Unlock()

	return nil
}

func (c *localCounter) Get(key string, currentWindow, previousWindow time.Time) (int, int, error) {
	keyHash := xxhash.Sum64String(key)
	currKey := counterKey{keyHash: keyHash, window: currentWindow.Unix()}
	prevKey := counterKey{keyHash: keyHash, window: previousWindow.Unix()}

	s := &c.shards[keyHash&(numCounterShards-1)]
	s.mu.Lock()
	curr := s.counters[currKey].value
	prev := s.counters[prevKey].value
	s.mu.Unlock()

	return curr, prev, nil
}

// allowAndIncrement combines status check, eviction, and increment under a
// single shard lock and a single timestamp read.
func (c *localCounter) allowAndIncrement(key string, now time.Time, requestLimit, amount int) (remaining int, resetUnix int64, allowed bool) {
	utc := now.UTC()
	currentWindow := utc.Truncate(c.windowLength)
	previousWindow := currentWindow.Add(-c.windowLength)
	resetUnix = currentWindow.Add(c.windowLength).Unix()

	keyHash := xxhash.Sum64String(key)
	currKey := counterKey{keyHash: keyHash, window: currentWindow.Unix()}
	prevKey := counterKey{keyHash: keyHash, window: previousWindow.Unix()}
	nowNano := now.UnixNano()
	evictAfter := int64(c.windowLength * 3)

	s := &c.shards[keyHash&(numCounterShards-1)]
	s.mu.Lock()

	c.evictShardLocked(s, nowNano, evictAfter)

	currEntry := s.counters[currKey]
	prevCount := s.counters[prevKey].value

	diff := utc.Sub(currentWindow)
	rate := float64(prevCount)*(float64(c.windowLength)-float64(diff))/float64(c.windowLength) + float64(currEntry.value)
	nrate := int(math.Round(rate))

	if requestLimit > nrate {
		remaining = requestLimit - nrate
	}

	if nrate >= requestLimit {
		s.mu.Unlock()
		return remaining, resetUnix, false
	}

	currEntry.value += amount
	currEntry.updatedAtNano = nowNano
	s.counters[currKey] = currEntry

	s.mu.Unlock()
	return remaining, resetUnix, true
}

func (c *localCounter) evictShardLocked(s *counterShard, nowNano, evictAfter int64) {
	if evictAfter <= 0 || nowNano-s.lastEvictNano < evictAfter {
		return
	}
	s.lastEvictNano = nowNano
	for k, v := range s.counters {
		if nowNano-v.updatedAtNano >= evictAfter {
			delete(s.counters, k)
		}
	}
}

func LimitCounterKey(key string, window time.Time) uint64 {
	return limitCounterKeyUnix(key, window.Unix())
}

func limitCounterKeyUnix(key string, unix int64) uint64 {
	var stackBuf [128]byte
	if len(key)+20 <= len(stackBuf) {
		n := copy(stackBuf[:], key)
		b := strconv.AppendInt(stackBuf[:n], unix, 10)
		return xxhash.Sum64(b)
	}
	var h xxhash.Digest
	h.Reset()
	_, _ = h.WriteString(key)
	b := strconv.AppendInt(stackBuf[:0], unix, 10)
	_, _ = h.Write(b)
	return h.Sum64()
}
