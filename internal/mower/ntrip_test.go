package mower

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/config"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/mqtt"
)

// memNtrip is the ntripStore of one mower.
type memNtrip struct {
	mu  sync.Mutex
	fp  string
	off bool
}

func (m *memNtrip) fingerprint(context.Context, core.DeviceID) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fp, nil
}

func (m *memNtrip) save(_ context.Context, _ core.DeviceID, fp string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fp = fp
	return nil
}

func (m *memNtrip) forget(ctx context.Context, d core.DeviceID) error {
	return m.save(ctx, d, "", time.Time{})
}

func (m *memNtrip) online(context.Context, core.DeviceID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.off, nil
}

func (m *memNtrip) setOffline(off bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.off = off
}

var testCaster = config.NTRIP{Host: "caster.example", Port: 2101, Mountpoint: "MOUNT", User: "me", Password: "s3cret-value"}

func newNtripRig(t *testing.T, cfg config.NTRIP) (*rig, *memNtrip) {
	t.Helper()
	r, store := newRig(t), &memNtrip{}
	r.SetNTRIP(cfg, "k")
	r.ntrip.store = store
	return r, store
}

// state is a live state of m1.
func (r *rig) state() { r.syncNTRIP(context.Background(), "m1", State{}) }

// answer ends the nth command to m1 as its last one.
func (r *rig) answer(t *testing.T, n int, outcome string) {
	t.Helper()
	sent := r.pub.waitFor(t, "cmd", n)
	r.ack(t, "m1", `{"id":"`+idOf(t, sent[n-1].payload)+`","cmd":"ntrip_set",`+outcome+`}`)
}

// quiet checks that no more than n commands went out. A publish runs in the
// background, so it gets a moment.
func (r *rig) quiet(t *testing.T, n int, why string) {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	if got := len(r.pub.waitFor(t, "cmd", n)); got != n {
		t.Fatalf("%s: %d commands, want %d", why, got, n)
	}
}

const (
	ackDone   = `"state":"done"`
	ackFailed = `"state":"failed","error":"failed"`
)

// The mower refuses while a motor runs, and its state "idle" comes within the
// 30 s: the server tries again by itself, until the mower takes the settings.
func TestNTRIPIsSentAgainAfterAFailure(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	r, _ := newNtripRig(t, testCaster)
	r.state()
	r.answer(t, 1, ackFailed)
	r.advance(10 * time.Second)
	r.state() // idle, skipped
	r.advance(19 * time.Second)
	r.quiet(t, 1, "within 30 s")
	r.advance(time.Second)
	r.answer(t, 2, ackFailed) // a motor runs again
	r.advance(30 * time.Second)
	r.answer(t, 3, ackDone)
	for range 3 {
		r.advance(30 * time.Second)
	}
	r.quiet(t, 3, "after the success")
	if len(r.ntrip.next) != 0 {
		t.Error("a try is still planned after the success")
	}
	if strings.Contains(logs.String(), testCaster.Password) {
		t.Error("the password is in the log")
	}
}

// No answer: the command goes out 4 times and ends before the next try starts.
func TestNTRIPIsSentAgainWithoutAnAnswer(t *testing.T) {
	r, _ := newNtripRig(t, testCaster)
	r.state()
	r.pub.waitFor(t, "cmd", 1)
	for n := 2; n <= 4; n++ {
		r.advance(5 * time.Second)
		r.pub.waitFor(t, "cmd", n)
	}
	r.advance(5 * time.Second)
	if len(r.cmds.open) != 0 {
		t.Fatal("the first try is still open")
	}
	r.advance(10 * time.Second)
	sent := r.pub.waitFor(t, "cmd", 5)
	if idOf(t, sent[4].payload) == idOf(t, sent[0].payload) {
		t.Fatal("not a new command")
	}
	r.quiet(t, 5, "the second try")
}

func TestNTRIPWaitsForAnOfflineMower(t *testing.T) {
	r, store := newNtripRig(t, testCaster)
	r.state()
	r.answer(t, 1, ackFailed)
	store.setOffline(true)
	for range 3 {
		r.advance(30 * time.Second)
	}
	r.syncNTRIP(mqtt.WithRetained(context.Background(), true), "m1", State{}) // the broker's copy
	r.quiet(t, 1, "offline")

	r.advance(10 * time.Second)
	store.setOffline(false)
	r.state() // back: at once
	r.answer(t, 2, ackDone)
}

func TestNTRIPClearIsSentAgain(t *testing.T) {
	r, store := newNtripRig(t, config.NTRIP{})
	store.fp = "old"
	r.state()
	r.answer(t, 1, ackFailed)
	r.advance(30 * time.Second)
	r.answer(t, 2, ackDone)
	r.advance(30 * time.Second)
	r.quiet(t, 2, "after the success")
}
