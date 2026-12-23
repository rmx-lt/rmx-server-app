package main

import (
	"math"
	"slices"
	"strings"
	"time"
)

// The mower's own connection to the server (wiki Mower-Protocol §3, §4.2,
// §7.2 data usage, §17.4): the retained status, what is sent and received on
// its topics, the byte counters, reliable messages held while MQTT is down,
// and which side controls the mower.

const (
	holdMax   = 60 * time.Second // §4.3: how long the MQTT client keeps unsent reliable messages
	holdBytes = 64 * 1024
)

type heldMsg struct {
	topic   string
	retain  bool
	payload []byte
	at      time.Time
}

type usage struct{ up, down uint64 }

// reachable: MQTT is up, and the mower is not cut off or restarting.
func (a *autopilot) reachable() bool {
	return a.mqttUp && !a.sw.muted && a.restartAt.IsZero()
}

func (a *autopilot) setMQTT(up bool, now time.Time) {
	a.mqttUp = up
	a.updateReach(now)
}

// updateReach publishes the status: online when the mower becomes reachable,
// offline (the last will, here played by the mower) when it is cut off or
// restarts. The clock is set from network time at the first connection (§4.1).
func (a *autopilot) updateReach(now time.Time) {
	r := a.reachable()
	if r == a.online {
		return
	}
	a.online, a.onlineAt = r, now
	switch {
	case r:
		a.clockSet = true
		a.emit("status", 1, true, []byte("online"))
		a.flushHeld(now)
	case a.mqttUp:
		a.emit("status", 1, true, []byte("offline"))
	}
}

func (a *autopilot) base() string { return a.cfg.prefix + "/" + a.cfg.name + "/" }

func (a *autopilot) count(name string, size int, up bool) {
	u := a.usage[name]
	if u == nil {
		u = &usage{}
		a.usage[name] = u
	}
	if up {
		u.up += uint64(size)
	} else {
		u.down += uint64(size)
	}
}

// emit publishes one message and counts its bytes.
func (a *autopilot) emit(rel string, qos byte, retain bool, payload []byte) {
	a.count(rel, mqttPacketSize(a.base()+rel, len(payload), qos), true)
	a.sink(rel, qos, retain, payload)
}

// out sends a message (§4.3). While the mower is not reachable, reliable ones
// are held for up to 60 s and 64 KB and the others are gone.
func (a *autopilot) out(rel string, qos byte, retain bool, payload []byte) {
	if a.online {
		a.emit(rel, qos, retain, payload)
		return
	}
	if qos == 0 {
		return
	}
	now := a.cfg.clock()
	a.held = append(a.held, heldMsg{rel, retain, slices.Clone(payload), now})
	a.heldSize += len(payload)
	for len(a.held) > 0 && (a.heldSize > holdBytes || now.Sub(a.held[0].at) > holdMax) {
		a.heldSize -= len(a.held[0].payload)
		a.held = a.held[1:]
	}
}

func (a *autopilot) flushHeld(now time.Time) {
	held := a.held
	a.held, a.heldSize = nil, 0
	for _, h := range held {
		if now.Sub(h.at) <= holdMax {
			a.emit(h.topic, 1, h.retain, h.payload)
		}
	}
}

// inbound takes a message from the broker; topic is the full topic.
func (a *autopilot) inbound(topic string, payload []byte, now time.Time) {
	if topic == a.cfg.prefix+"/status/server" {
		a.serverOnline = string(payload) == "online"
		a.stepLink(now) // now: a server that restarts fast is offline for less than one step
		if a.online {
			a.count(topic, mqttPacketSize(topic, len(payload), 1), false)
		}
		return
	}
	rel, ok := strings.CutPrefix(topic, a.base())
	if !ok || !a.online {
		return
	}
	a.count(rel, mqttPacketSize(topic, len(payload), 1), false)
	switch rel {
	case "cmd":
		a.onCommand(payload, now)
	case "drive":
		if a.control != "link" { // §17.4: setpoints of the side that is not in control are ignored
			a.onDrive(payload, now)
		}
	case "path/chunk":
		a.pathDL.onChunk(payload, now)
	case "path/res":
		a.pathDL.onRes(payload)
	case "fw/chunk":
		a.fwDL.onChunk(payload, now)
	case "fw/res":
		a.fwDL.onRes(payload)
	case "crash/req":
		a.onCrashRequest(payload)
	case "crash/done":
		a.onCrashDone(payload)
	}
}

// ---- corrections ------------------------------------------------------------------

func (a *autopilot) cmdNTRIPSet(env cmdEnv) (func(), string) {
	host, ok1 := env.str("host")
	port, ok2 := env.num("port")
	_, ok3 := env.str("mountpoint")
	_, ok4 := env.str("user")
	_, ok5 := env.str("password")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || host == "" || port < 1 || port > 65535 || port != math.Trunc(port) {
		return nil, "ntrip_set needs host, port (1-65535), mountpoint, user and password"
	}
	return func() {
		a.setNTRIP(true)
		a.recv.done(env, nil)
	}, ""
}

// setNTRIP keeps only that settings are stored: the simulator does not connect
// to a caster, so it has no use for a password.
func (a *autopilot) setNTRIP(set bool) {
	a.st.NTRIP = set
	a.sv.save()
}

// stepNTRIP counts the caster's traffic: corrections down, a position every 10 s up.
func (a *autopilot) stepNTRIP(dt float64) {
	if a.st.NTRIP && a.online && a.fixLevel() >= 1 {
		a.ntripDown += 600 * dt
		a.ntripUp += 9.5 * dt
	}
}

// ---- data usage -------------------------------------------------------------------

func wobble(t, period, amp float64) float64 { return amp * math.Sin(2*math.Pi*t/period) }

// usageValue is a usage.* metric now; nil for a topic that carried no data.
func (a *autopilot) usageValue(name string) any {
	total := func(topics uint64, ntrip, setup float64) uint64 {
		// What the SIM is charged for: the traffic plus encryption, connection
		// set-up and keep-alive overhead.
		return uint64((float64(topics)+ntrip)*1.07 + a.uptime()*6 + setup)
	}
	var sum usage
	for _, u := range a.usage {
		sum.up += u.up
		sum.down += u.down
	}
	switch name {
	case "usage.total.up":
		return total(sum.up, a.ntripUp, 2800)
	case "usage.total.down":
		return total(sum.down, a.ntripDown, 2400)
	case "usage.ntrip.up":
		return uint64(a.ntripUp)
	case "usage.ntrip.down":
		return uint64(a.ntripDown)
	}
	if topic, ok := strings.CutPrefix(name, "usage.mqtt.up."); ok {
		if u := a.usage[topic]; u != nil && u.up > 0 {
			return u.up
		}
	}
	if topic, ok := strings.CutPrefix(name, "usage.mqtt.down."); ok {
		if u := a.usage[topic]; u != nil && u.down > 0 {
			return u.down
		}
	}
	return nil
}

// ---- the direct link --------------------------------------------------------------

// phoneTakes is a phone that sends manual_start over the direct link. The
// simulator has no direct link itself, only its effect on the server's side.
func (a *autopilot) phoneTakes() bool {
	if a.mode != "idle" || a.ota != nil || !a.restartAt.IsZero() {
		return false
	}
	a.control = "link"
	a.setMode("manual")
	return true
}

// phoneLeaves is the loss of the direct link (§17.5).
func (a *autopilot) phoneLeaves() {
	if a.control == "link" {
		a.setMode("idle")
	}
}
