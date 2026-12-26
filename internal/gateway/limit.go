package gateway

import (
	"net/netip"
	"sync"
	"time"
)

// limiter allows a number of events per key in a sliding window.
type limiter struct {
	max    int
	window time.Duration
	now    func() time.Time

	mu     sync.Mutex
	events map[netip.Prefix][]time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, now: time.Now, events: map[netip.Prefix][]time.Time{}}
}

// allow counts an event and tells whether it is within the limit.
func (l *limiter) allow(key netip.Prefix) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Forget keys that went quiet, so that the map does not grow with every
	// address that ever called.
	if len(l.events) > 10_000 {
		for k := range l.events {
			if l.recent(k) == 0 {
				delete(l.events, k)
			}
		}
	}
	if l.recent(key) >= l.max {
		return false
	}
	l.events[key] = append(l.events[key], l.now())
	return true
}

// full tells whether allow would refuse another event, without counting one.
func (l *limiter) full(key netip.Prefix) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recent(key) >= l.max
}

// recent drops the events outside the window and returns how many are left.
func (l *limiter) recent(key netip.Prefix) int {
	events := l.events[key]
	for len(events) > 0 && l.now().Sub(events[0]) >= l.window {
		events = events[1:]
	}
	if len(events) > 0 {
		l.events[key] = events
	} else {
		delete(l.events, key)
	}
	return len(events)
}

// everyone is the key of limits that all clients share.
var everyone netip.Prefix

// limitKey is what a client is limited by. An IPv6 client usually owns a whole
// /64, so its single address means nothing.
func limitKey(ip netip.Addr) netip.Prefix {
	bits := ip.BitLen()
	if ip.Is6() {
		bits = 64
	}
	p, _ := ip.Prefix(bits)
	return p
}
