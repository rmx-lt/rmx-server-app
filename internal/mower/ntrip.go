package mower

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/config"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/mqtt"
)

// Corrections (wiki Mower-Protocol §13). The NTRIP client runs on the mower
// and keeps its settings across restarts, so the server sends them once per
// mower (ntrip_set) and again when they change. The settings come from the
// server's environment (NTRIP_*, see config.NTRIP): the password is a secret
// like the MQTT password, so it is never written to the database, the log or
// the API. What the server stores per mower is a keyed fingerprint of what the
// mower acknowledged, which cannot be turned back into the password.
//
// The server decides when to send as the mower's state arrives, which happens
// whenever the mower's link to the server comes up: no fingerprint stored, or a
// different one, means send. After a try that did not succeed it tries again by
// itself (ntripTick), while the mower is online. Settings that were removed from the server's
// environment send ntrip_clear to a mower that has them.

// ntripRetry is how long after sending (or failing to send) the server waits
// before it tries again for the same mower. It is longer than a command without
// an ack stays open (20 s), so two tries never run at the same time.
const ntripRetry = 30 * time.Second

type ntripSync struct {
	cfg   config.NTRIP
	key   []byte
	store ntripStore

	mu      sync.Mutex
	lastTry map[core.DeviceID]time.Time
	// next is when to look again at a mower that may still need the settings.
	next map[core.DeviceID]time.Time
}

// SetNTRIP sets the caster settings the service sends to the mowers. key keys
// the fingerprint kept in the database (the MQTT password will do: it is a
// secret the server already has).
func (s *Service) SetNTRIP(cfg config.NTRIP, key string) {
	s.ntrip = &ntripSync{
		cfg: cfg, key: []byte(key), store: dbNtrip{s.pool},
		lastTry: map[core.DeviceID]time.Time{}, next: map[core.DeviceID]time.Time{},
	}
}

// NTRIP returns the settings without the password.
func (s *Service) NTRIP() api.NtripSettings {
	if s.ntrip == nil || !s.ntrip.cfg.Configured() {
		return api.NtripSettings{}
	}
	c := s.ntrip.cfg
	return api.NtripSettings{
		Configured: true, Host: c.Host, Port: int(c.Port), Mountpoint: c.Mountpoint, User: c.User,
		PasswordSet: c.Password != "",
	}
}

// fingerprint identifies the settings: a keyed hash over all fields, password included.
func (n *ntripSync) fingerprint() string {
	h := hmac.New(sha256.New, n.key)
	for _, f := range []string{n.cfg.Host, strconv.Itoa(int(n.cfg.Port)), n.cfg.Mountpoint, n.cfg.User, n.cfg.Password} {
		h.Write([]byte(strconv.Itoa(len(f)) + ":" + f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// syncNTRIP sends the caster settings to a mower whose state st just arrived,
// when they are due.
func (s *Service) syncNTRIP(ctx context.Context, device core.DeviceID, st State) {
	n := s.ntrip
	if n == nil || s.pub == nil {
		return
	}
	// A mower whose protocol the server does not support gets nothing but ota (§2).
	if st.Protocol != "" && !ProtocolSupported(st.Protocol) {
		n.settled(device)
		return
	}
	s.tryNTRIP(ctx, device, !mqtt.Retained(ctx))
}

// ntripTick tries again for the mowers whose last try is ntripRetry ago.
func (s *Service) ntripTick(ctx context.Context, now time.Time) {
	if s.ntrip == nil || s.pub == nil || !s.pub.Connected() {
		return
	}
	for _, device := range s.ntrip.waiting(now) {
		s.tryNTRIP(ctx, device, false)
	}
}

// tryNTRIP sends the caster settings to a mower when they are due. online says
// that the mower is known to be there; without it the stored status decides.
func (s *Service) tryNTRIP(ctx context.Context, device core.DeviceID, online bool) {
	n := s.ntrip
	n.again(device, s.now())
	sent, err := n.store.fingerprint(ctx, device)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("reading the NTRIP fingerprint failed", "device", string(device), "error", err)
		}
		return
	}
	fp := ""
	if n.cfg.Configured() {
		fp = n.fingerprint()
	}
	if sent == fp {
		n.settled(device)
		return
	}
	if !online {
		if online, err = n.store.online(ctx, device); err != nil && ctx.Err() == nil {
			slog.Error("reading the status of a mower failed", "device", string(device), "error", err)
		}
	}
	if !online || !n.due(device, s.now()) {
		return
	}
	if fp == "" {
		s.sendNTRIP(ctx, device, "ntrip_clear", nil, nil, func(a Ack) {
			if a.State == "done" {
				if err := n.store.forget(s.runCtx(), device); err != nil {
					slog.Error("forgetting the NTRIP fingerprint failed", "device", string(device), "error", err)
				}
			}
		})
		return
	}
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	s.sendNTRIP(ctx, device, "ntrip_set",
		map[string]json.RawMessage{
			"host": raw(n.cfg.Host), "port": raw(n.cfg.Port), "mountpoint": raw(n.cfg.Mountpoint), "user": raw(n.cfg.User),
		},
		map[string]json.RawMessage{"password": raw(n.cfg.Password)},
		func(a Ack) {
			if a.State != "done" {
				if a.State == "failed" {
					slog.Warn("a mower did not take the NTRIP settings", "device", string(device), "error", a.Error)
				}
				return
			}
			if err := n.store.save(s.runCtx(), device, fp, s.now()); err != nil {
				slog.Error("storing the NTRIP fingerprint failed", "device", string(device), "error", err)
			}
		})
}

// again plans the next look at device.
func (n *ntripSync) again(device core.DeviceID, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.next[device] = now.Add(ntripRetry)
}

// settled ends the tries for device.
func (n *ntripSync) settled(device core.DeviceID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.next, device)
}

// waiting lists the mowers to look at now.
func (n *ntripSync) waiting(now time.Time) []core.DeviceID {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []core.DeviceID
	for device, at := range n.next {
		if !now.Before(at) {
			out = append(out, device)
		}
	}
	return out
}

// due reports whether the server may try for device now, and notes the try. If
// it is too early, the next look is ntripRetry after the last try.
func (n *ntripSync) due(device core.DeviceID, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if last, ok := n.lastTry[device]; ok && now.Sub(last) < ntripRetry {
		n.next[device] = last.Add(ntripRetry)
		return false
	}
	n.lastTry[device] = now
	return true
}

func (s *Service) sendNTRIP(ctx context.Context, device core.DeviceID, cmd string, params, secret map[string]json.RawMessage, hook func(Ack)) {
	if _, err := s.dispatch(ctx, outgoing{
		device: device, cmd: cmd, params: params, secret: secret,
		persist: true, hook: hook,
	}); err != nil {
		slog.Error("sending the NTRIP settings failed", "device", string(device), "cmd", cmd, "error", err)
	}
}
