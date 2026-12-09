// Package ratelimit counts requests per key in fixed windows, in memory, as @fastify/rate-limit's
// LocalStore does for the Node api's limiters (app.createRateLimit). One process serves the whole
// school (README), so nothing needs sharing between machines.
package ratelimit

import (
	"container/list"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// DefaultCacheSize is the plugin's default: each limiter remembers at most this many keys, the
// least recently used going first. A key pushed out starts again at 1, as in Node; it also bounds
// the memory one limiter can take, however many addresses or login IDs come at it.
const DefaultCacheSize = 5000

// Limiter allows max requests per key in each window.
type Limiter struct {
	max    int
	window int64 // ms, as the plugin's Date.now() arithmetic
	size   int
	now    func() time.Time

	mu    sync.Mutex
	order *list.List // of *entry, least recently used first
	items map[string]*list.Element
}

type entry struct {
	key     string
	current int
	startMS int64
}

// New returns a limiter of maxRequests per window, on the clock now.
func New(maxRequests int, window time.Duration, now func() time.Time) *Limiter {
	return &Limiter{
		max:    maxRequests,
		window: window.Milliseconds(),
		size:   DefaultCacheSize,
		now:    now,
		order:  list.New(),
		items:  map[string]*list.Element{},
	}
}

// Result is one counted request.
type Result struct {
	// Exceeded: this request is over the limit (the count passed max).
	Exceeded bool
	// RetryAfter is the seconds until the window ends, rounded up: the Retry-After header.
	RetryAfter int
}

// Incr counts a request for key.
func (l *Limiter) Incr(key string) Result {
	nowMS := l.now().UnixMilli()
	l.mu.Lock()
	defer l.mu.Unlock()

	var e *entry
	if el, ok := l.items[key]; ok {
		l.order.MoveToBack(el)
		e = el.Value.(*entry)
	} else {
		if l.order.Len() >= l.size {
			oldest := l.order.Front()
			delete(l.items, oldest.Value.(*entry).key)
			l.order.Remove(oldest)
		}
		e = &entry{key: key, startMS: nowMS}
		l.items[key] = l.order.PushBack(e)
	}

	ttl := l.window
	switch {
	case e.current == 0 || e.startMS+l.window <= nowMS:
		// New, or its window has ended: this request opens a new one.
		e.current, e.startMS = 1, nowMS
	default:
		e.current++
		ttl = l.window - (nowMS - e.startMS)
	}
	return Result{Exceeded: e.current > l.max, RetryAfter: ceilSeconds(ttl)}
}

// ceilSeconds is Math.ceil(ms / 1000).
func ceilSeconds(ms int64) int {
	s := ms / 1000
	if ms%1000 > 0 {
		s++
	}
	return int(s)
}

// NormalizeIP is the plugin's key for an address: an IPv6 address stands for its /64 (one
// household or phone network hands out a whole /64), an IPv4-mapped one for the IPv4 address,
// and anything else is lower-cased as it is, an address or not.
func NormalizeIP(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is6() {
		return strings.ToLower(ip)
	}
	if addr.Is4In6() {
		return addr.Unmap().String()
	}
	prefix, err := addr.WithZone("").Prefix(64)
	if err != nil {
		return strings.ToLower(ip) // unreachable: every IPv6 address has a /64
	}
	return prefix.Addr().String()
}
