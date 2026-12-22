package ratelimit

import (
	"net/netip"
	"testing"
	"time"
)

var policy = Policy{FreeFailures: 5, FirstDelay: time.Second, MaxDelay: 15 * time.Minute, ForgetAfter: time.Hour}

func TestFreeFailuresThenDoublingDelay(t *testing.T) {
	const s = time.Second
	l := NewBackoff(policy)
	t0 := time.Now()
	for range 5 {
		if l.Check("u", t0) != 0 {
			t.Fatal("blocked too early")
		}
		l.Failure("u", t0)
	}
	// Five failures are free.
	if l.Check("u", t0) != 0 {
		t.Fatal("blocked after five failures")
	}
	l.Failure("u", t0)
	if l.Check("u", t0) != s || l.Check("u", t0.Add(s)) != 0 {
		t.Fatal("first wait is not 1 s")
	}
	l.Failure("u", t0.Add(s))
	if l.Check("u", t0.Add(s)) != 2*s {
		t.Fatal("second wait is not 2 s")
	}
	l.Failure("u", t0.Add(3*s))
	if l.Check("u", t0.Add(3*s)) != 4*s {
		t.Fatal("third wait is not 4 s")
	}
	// Other keys are not affected.
	if l.Check("other", t0) != 0 {
		t.Fatal()
	}
}

func TestDelayIsCapped(t *testing.T) {
	l := NewBackoff(policy)
	t0 := time.Now()
	for range 100 {
		l.Failure("u", t0)
	}
	if got := l.Check("u", t0); got != policy.MaxDelay {
		t.Fatal(got)
	}
}

func TestSuccessAndTimeReset(t *testing.T) {
	const s = time.Second
	l := NewBackoff(policy)
	t0 := time.Now()
	for range 6 {
		l.Failure("u", t0)
	}
	if l.Check("u", t0) == 0 {
		t.Fatal()
	}
	l.Success("u")
	if l.Check("u", t0) != 0 {
		t.Fatal()
	}
	for range 5 {
		l.Failure("v", t0)
	}
	// After forgetAfter, the count starts again: the next failure is free.
	later := t0.Add(policy.ForgetAfter + s)
	l.Failure("v", later)
	if l.Check("v", later) != 0 {
		t.Fatal()
	}
}

func TestPruneDropsOnlyOldEntries(t *testing.T) {
	l := NewBackoff(policy)
	t0 := time.Now()
	l.Failure("old", t0)
	later := t0.Add(policy.ForgetAfter + time.Second)
	l.Failure("new", later)
	l.prune(later)
	if _, ok := l.entries["old"]; ok {
		t.Error("old entry kept")
	}
	if _, ok := l.entries["new"]; !ok {
		t.Error("new entry dropped")
	}
}

func TestBudget(t *testing.T) {
	b := NewBudget(3, 10*time.Second)
	t0 := time.Now()
	for range 3 {
		if w := b.Take("a", t0); w != 0 {
			t.Fatal("blocked within the budget", w)
		}
	}
	if w := b.Take("a", t0); w != 10*time.Second {
		t.Fatal(w)
	}
	if w := b.Take("b", t0); w != 0 {
		t.Fatal("another key is blocked", w)
	}
	// A refused request uses nothing: one is free after 10 s, and only one.
	t1 := t0.Add(10 * time.Second)
	if b.Take("a", t1) != 0 || b.Take("a", t1) == 0 {
		t.Fatal("refill is not one request")
	}
}

func TestAddrKeyAndWait(t *testing.T) {
	key := func(s string) string { return AddrKey(netip.MustParseAddr(s)) }
	if key("2001:db8::1") != key("2001:db8::ffff:2") || key("2001:db8::1") == key("2001:db8:0:1::1") {
		t.Fatal("IPv6 is not counted per /64")
	}
	if key("::ffff:192.0.2.1") != "192.0.2.1" || key("192.0.2.1") == key("192.0.2.2") {
		t.Fatal("IPv4")
	}
	if Wait(1) != 1 || Wait(1500*time.Millisecond) != 2 || Wait(0) != 1 {
		t.Fatal("Wait")
	}
}
