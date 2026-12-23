package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// config holds everything the simulated mower needs; the zero values of the
// durations are replaced by the contract's numbers in newMower.
type simConfig struct {
	prefix, name string
	version      string
	statePath    string
	clock        func() time.Time
	certUntil    *int64 // the end of the link certificate in the state; null: none stored

	usagePeriod time.Duration // telemetry period of the data usage and the signal (60 s in the contract)
	restart     time.Duration // how long the mower is away on restart
	linkLost    time.Duration // §4.2: down this long is "lost" (10 s)
	fixGrace    time.Duration // §7.1: how long a path goes on without a fixed solution
	cmdMemory   time.Duration // §5: how long a command id is remembered (2 min)
	dlTimeout   time.Duration // §12.4 (10 s)

	originLat, originLon float64
}

func (c *simConfig) defaults() {
	if c.clock == nil {
		c.clock = time.Now
	}
	set := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	set(&c.usagePeriod, 60*time.Second)
	set(&c.restart, 2*time.Second)
	set(&c.linkLost, 10*time.Second)
	set(&c.fixGrace, 3*time.Second)
	set(&c.cmdMemory, 2*time.Minute)
	set(&c.dlTimeout, defaultTmout)
	if c.originLat == 0 && c.originLon == 0 {
		c.originLat, c.originLon = 54.687157, 25.279652
	}
	if c.version == "" {
		c.version = "0.0.0-sim"
	}
}

// switches provoke the edge cases (see applySwitch for the names).
type switches struct {
	dropAcks    atomic.Int64
	muted       bool   // link=down: the mower is away from the server
	fix         int    // index into fixNames
	fault       string // a fault cause the mower detects until it is cleared
	signal      int    // dBm
	otaRollback bool
	// downloadDelay is how long the mower waits before it asks for the next part of an image.
	downloadDelay time.Duration
	oldFirmware   bool // the commands of oldFirmwareLacks are unknown

	// How many of the next messages go wrong (§19).
	dropLogs, dropChunks, repeatChunks, damageChunks, cutChunks int
}

// mower is the simulated device. Every entry point takes the lock.
type mower struct {
	mu  sync.Mutex
	cfg simConfig
	sw  *switches
	st  *store
	ap  *autopilot
}

func newMower(cfg simConfig, out sink) *mower {
	cfg.defaults()
	m := &mower{cfg: cfg, sw: &switches{fix: 4, signal: -71}, st: loadStore(cfg.statePath)}
	m.st.data.start()
	m.st.save()
	m.ap = newAutopilot(cfg, m.sw, m.st, out)
	return m
}

// subscriptions are the topics the mower needs from the broker: its own (§3)
// and the server's status.
func (m *mower) subscriptions() []string {
	base := m.cfg.prefix + "/" + m.cfg.name + "/"
	subs := []string{m.cfg.prefix + "/status/server"}
	for _, t := range []string{"cmd", "drive", "path/chunk", "path/res", "fw/chunk", "fw/res", "crash/req", "crash/done"} {
		subs = append(subs, base+t)
	}
	return subs
}

// inbound handles a message from the broker; topic is the full topic.
func (m *mower) inbound(topic string, payload []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ap.inbound(topic, payload, m.cfg.clock())
}

// step advances the mower to the clock's now.
func (m *mower) step() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.cfg.clock()
	m.ap.step(now)
}

// setMQTT tells the mower whether its MQTT connection is up.
func (m *mower) setMQTT(up bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ap.setMQTT(up, m.cfg.clock())
}

// set flips a switch: name and value as in `devsim ctl`.
//
//	drop-acks N         the next N acks are not sent
//	link up|down        down: the mower is away from the server (offline, nothing sent or received)
//	direct-link on|off  a phone takes control over the direct link, or leaves; on works only in idle
//	fix <name>          none, single, dgps, rtk_float or rtk_fixed
//	fault <code>|none   a cause the mower detects: motor_stall, blade_stall, internal
//	battery <pct>       set the battery level
//	signal <dBm>        the modem's signal; below -105 an ota is refused with low_signal
//	ota-rollback on|off the next update does not confirm and is rolled back
//	download-delay <ms> the wait between two parts of an image; 370 is about the speed of LTE
//	old-firmware on|off the newer commands (geometry, status, …) get unknown_cmd
//	log <text>          the mower writes a log line with the level warning
//	log-flood N         N full log messages at once, against the limits
//	drop-logs N         the next N log messages are lost
//	crash <bytes>       the firmware crashes: a report of that size (1024 to 262144), and a restart
//	drop-chunks N       the next N parts of a crash report are lost
//	repeat-chunks N     the next N parts are sent twice
//	cut-chunks N        half of the next N parts is missing
//	damage-chunks N     a byte in the next N parts is wrong, which only the SHA-256 of the report shows
func (m *mower) set(name, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.cfg.clock()
	onOff := func() (bool, error) {
		switch strings.ToLower(value) {
		case "on", "true", "1", "down", "yes":
			return true, nil
		case "off", "false", "0", "up", "no":
			return false, nil
		}
		return false, fmt.Errorf("%s: want on/off, got %q", name, value)
	}
	count := func(p *int) error {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return fmt.Errorf("%s: want a number, got %q", name, value)
		}
		*p = n
		return nil
	}
	switch name {
	case "log":
		m.ap.logf("warning", "switch", "%s", value)
	case "log-flood":
		var n int
		if err := count(&n); err != nil {
			return err
		}
		m.ap.floodLogs(min(n, 1000))
	case "drop-logs":
		return count(&m.sw.dropLogs)
	case "drop-chunks":
		return count(&m.sw.dropChunks)
	case "repeat-chunks":
		return count(&m.sw.repeatChunks)
	case "cut-chunks":
		return count(&m.sw.cutChunks)
	case "damage-chunks":
		return count(&m.sw.damageChunks)
	case "crash":
		n, err := strconv.Atoi(value)
		if err != nil || n < minCrash || n > maxCrash {
			return fmt.Errorf("crash: want %d-%d bytes, got %q", minCrash, maxCrash, value)
		}
		m.ap.crash(n, now)
	case "drop-acks":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return fmt.Errorf("drop-acks: want a number, got %q", value)
		}
		m.sw.dropAcks.Store(int64(n))
	case "link":
		down, err := onOff()
		if err != nil {
			return err
		}
		m.sw.muted = down
		m.ap.updateReach(now)
	case "direct-link":
		on, err := onOff()
		switch {
		case err != nil:
			return err
		case !on:
			m.ap.phoneLeaves()
		case !m.ap.phoneTakes():
			return errors.New("direct-link: a phone takes control only in idle")
		}
	case "fix":
		for i, f := range fixNames {
			if f == value {
				m.sw.fix = i
				return nil
			}
		}
		return fmt.Errorf("fix: want one of %s, got %q", strings.Join(fixNames, ", "), value)
	case "fault":
		if value == "none" || value == "" {
			m.sw.fault = ""
			return nil
		}
		if _, ok := faultMessages[value]; !ok {
			return fmt.Errorf("fault: want none or one of %s, got %q", strings.Join(faultCodes, ", "), value)
		}
		m.sw.fault = value
	case "battery":
		p, err := strconv.ParseFloat(value, 64)
		if err != nil || p < 0 || p > 100 {
			return fmt.Errorf("battery: want 0-100, got %q", value)
		}
		m.ap.battery = p
	case "signal":
		n, err := strconv.Atoi(value)
		if err != nil || n > 0 || n < -140 {
			return fmt.Errorf("signal: want dBm (negative), got %q", value)
		}
		m.sw.signal = n
	case "ota-rollback":
		on, err := onOff()
		if err != nil {
			return err
		}
		m.sw.otaRollback = on
	case "download-delay":
		var ms int
		if err := count(&ms); err != nil {
			return err
		}
		m.sw.downloadDelay = time.Duration(ms) * time.Millisecond
	case "old-firmware":
		on, err := onOff()
		if err != nil {
			return err
		}
		m.sw.oldFirmware = on
	default:
		return fmt.Errorf("unknown switch %q", name)
	}
	return nil
}

// now is what the mower does at this moment, for tests.
func (m *mower) now() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]any{
		"mode": m.ap.mode, "control": m.ap.control, "left": m.ap.vl, "right": m.ap.vr, "blade": m.ap.blade,
	}
}

// switchNames lists them for the help text.
const switchNames = "drop-acks link direct-link fix fault battery signal ota-rollback download-delay old-firmware " +
	"log log-flood drop-logs crash drop-chunks repeat-chunks cut-chunks damage-chunks"
