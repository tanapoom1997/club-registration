package ratelimit

import (
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func newClock() *clock { return &clock{at: time.UnixMilli(1_796_804_518_250)} }

// LocalStore.incr: a window opens with the first request, counts every request (also past the
// limit) and closes window ms later; the TTL is what is left of it.
func TestCountsInFixedWindows(t *testing.T) {
	c := newClock()
	l := New(3, 15*time.Minute, c.now)

	for i := 1; i <= 3; i++ {
		if r := l.Incr("k"); r.Exceeded || r.RetryAfter != 900 {
			t.Fatalf("request %d: %+v", i, r)
		}
	}
	c.advance(1500 * time.Millisecond)
	if r := l.Incr("k"); !r.Exceeded || r.RetryAfter != 899 {
		t.Errorf("4th request 1.5 s in: %+v, want exceeded with 899 s left (ceil of 898.5)", r)
	}
	c.advance(15*time.Minute - 1500*time.Millisecond - time.Millisecond)
	if r := l.Incr("k"); !r.Exceeded || r.RetryAfter != 1 {
		t.Errorf("1 ms before the window ends: %+v", r)
	}
	c.advance(time.Millisecond)
	if r := l.Incr("k"); r.Exceeded || r.RetryAfter != 900 {
		t.Errorf("when the window ends: %+v, want a new window", r)
	}
}

func TestKeysCountApart(t *testing.T) {
	l := New(1, time.Minute, newClock().now)

	l.Incr("a")

	if r := l.Incr("b"); r.Exceeded {
		t.Error("b counted a's request")
	}
	if r := l.Incr("a"); !r.Exceeded {
		t.Error("a's second request passed a limit of 1")
	}
}

// toad-cache's LruMap of 5000 keys: a read or a write makes a key the most recent, and a new key
// past the size pushes out the least recent, which then starts again at 1.
func TestForgetsTheLeastRecentlyUsedKeyBeyondTheCacheSize(t *testing.T) {
	l := New(1, time.Hour, newClock().now)
	for i := range DefaultCacheSize {
		l.Incr(strconv.Itoa(i))
	}
	l.Incr("0") // the oldest becomes the most recent (and is now over its limit)

	l.Incr("new") // pushes out "1", now the least recent

	if r := l.Incr("1"); r.Exceeded {
		t.Error(`"1" was not forgotten`)
	}
	if r := l.Incr("0"); !r.Exceeded {
		t.Error(`"0" was forgotten although it was used recently`)
	}
	if n := len(l.items); n != DefaultCacheSize {
		t.Errorf("%d keys kept", n)
	}
}

func TestCountsEveryRequestOfConcurrentCallers(t *testing.T) {
	l := New(100, time.Hour, newClock().now)
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() { l.Incr("k") })
	}
	wg.Wait()

	if r := l.Incr("k"); !r.Exceeded {
		t.Error("the 101st request passed")
	}
}

func TestNormalizeIPAsTheNodePlugin(t *testing.T) {
	raw, err := os.ReadFile("testdata/node-normalize-ip.json")
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Vectors []struct{ IP, Key string }
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range data.Vectors {
		if got := NormalizeIP(v.IP); got != v.Key {
			t.Errorf("NormalizeIP(%q) = %q, Node %q", v.IP, got, v.Key)
		}
	}
}
