// Package ratelimit slows down clients that guess or ask too often.
//
// Everything is kept in memory: a restart forgets it, and several server
// instances would each count on their own (more than one instance would need a
// shared store).
package ratelimit

import (
	"net/netip"
	"time"
)

// Policy says how many failures are free and how the wait grows.
type Policy struct {
	// FreeFailures are allowed before waiting starts.
	FreeFailures int
	FirstDelay   time.Duration
	MaxDelay     time.Duration
	// ForgetAfter: a key with no failure for this long starts from zero again.
	ForgetAfter time.Duration
}

type entry struct {
	failures     int
	lastFailure  time.Time
	blockedUntil time.Time
}

// Backoff slows down a key (a name, an address) that keeps failing. It is not
// safe for concurrent use: the caller holds a mutex around it.
type Backoff struct {
	policy  Policy
	entries map[string]*entry
}

// pruneAt: old entries are dropped once the map is this big, so it can't grow forever.
const pruneAt = 10_000

// NewBackoff returns an empty Backoff.
func NewBackoff(p Policy) *Backoff {
	return &Backoff{policy: p, entries: map[string]*entry{}}
}

// Check returns how long key must wait before the next attempt (0 if it need not).
func (l *Backoff) Check(key string, now time.Time) time.Duration {
	if e := l.entries[key]; e != nil && e.blockedUntil.After(now) {
		return e.blockedUntil.Sub(now)
	}
	return 0
}

// Failure counts one failure of key.
func (l *Backoff) Failure(key string, now time.Time) {
	if len(l.entries) >= pruneAt {
		l.prune(now)
	}
	e := l.entries[key]
	if e == nil {
		e = &entry{lastFailure: now}
		l.entries[key] = e
	}
	if now.Sub(e.lastFailure) > l.policy.ForgetAfter {
		e.failures = 0
	}
	e.failures++
	e.lastFailure = now
	if extra := e.failures - (l.policy.FreeFailures + 1); extra >= 0 {
		// The first failure over the limit waits FirstDelay, then it doubles.
		delay := l.policy.MaxDelay
		if extra < 30 {
			delay = min(l.policy.FirstDelay<<extra, l.policy.MaxDelay)
		}
		e.blockedUntil = now.Add(delay)
	}
}

// Success forgets the failures of key.
func (l *Backoff) Success(key string) { delete(l.entries, key) }

func (l *Backoff) prune(now time.Time) {
	for k, e := range l.entries {
		if now.Sub(e.lastFailure) > l.policy.ForgetAfter && !e.blockedUntil.After(now) {
			delete(l.entries, k)
		}
	}
}

// AddrKey is the key of a client address. A host usually has a whole /64 of
// IPv6 addresses, so these count as one.
func AddrKey(ip netip.Addr) string {
	ip = ip.Unmap()
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip.String()
}

// Wait is d as whole seconds for Retry-After: rounded up, at least 1.
func Wait(d time.Duration) int {
	return max(int((d+time.Second-1)/time.Second), 1)
}

// Budget gives each key a number of requests that refills over time. It is not
// safe for concurrent use: the caller holds a mutex around it.
type Budget struct {
	burst int
	every time.Duration
	// full is when the budget of a key is full again.
	full map[string]time.Time
}

// NewBudget allows burst requests at once, and one more for each time every.
func NewBudget(burst int, every time.Duration) *Budget {
	return &Budget{burst: burst, every: every, full: map[string]time.Time{}}
}

// Take uses one request of key. If none is left, it uses nothing and returns
// how long to wait for the next one.
func (b *Budget) Take(key string, now time.Time) time.Duration { return b.TakeN(key, 1, now) }

// TakeN is Take for n requests: all of them or none.
func (b *Budget) TakeN(key string, n int, now time.Time) time.Duration {
	if len(b.full) >= pruneAt {
		for k, t := range b.full {
			if !t.After(now) {
				delete(b.full, k)
			}
		}
	}
	full := b.full[key]
	if full.Before(now) {
		full = now
	}
	full = full.Add(time.Duration(n) * b.every)
	if wait := full.Sub(now) - time.Duration(b.burst)*b.every; wait > 0 {
		return wait
	}
	b.full[key] = full
	return 0
}
