package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func statusTexts(r *rig) []string {
	var out []string
	for _, m := range r.msgs("status") {
		out = append(out, string(m.payload))
	}
	return out
}

func TestStatusAndLastWill(t *testing.T) {
	r := newRig(t)
	if len(r.msgs("status")) != 0 {
		t.Fatal("status before the connection")
	}
	r.m.setMQTT(true)
	if got := statusTexts(r); len(got) != 1 || got[0] != "online" {
		t.Fatalf("status after connect: %v", got)
	}
	// Cut off: the will says offline; back: online again.
	_ = r.m.set("link", "down")
	_ = r.m.set("link", "up")
	if got := statusTexts(r); strings.Join(got, ",") != "online,offline,online" {
		t.Fatalf("status: %v", got)
	}
}

func TestRestart(t *testing.T) {
	r := newRig(t).online()
	r.advance(5 * time.Second)
	r.events()
	r.cmd("rs", "restart")
	r.wantAck("rs", "done", "") // acks, then restarts
	if got := statusTexts(r); got[len(got)-1] != "offline" {
		t.Fatalf("status after restart: %v", got)
	}
	r.advance(time.Second)
	if got := statusTexts(r); got[len(got)-1] != "offline" {
		t.Fatal("back too early")
	}
	r.advance(3 * time.Second)
	if got := statusTexts(r); got[len(got)-1] != "online" {
		t.Fatalf("not back: %v", got)
	}
	if s := r.apState(); s["boot"].(float64) != 2 {
		t.Fatalf("boot after restart: %v", s["boot"])
	}
	evs := r.events()
	if len(evs) == 0 || evs[0]["event"] != "boot" || evs[0]["boot"].(float64) != 2 || evs[0]["seq"].(float64) != 0 || evs[0]["reason"] != "restart" {
		t.Fatalf("events after a restart: %v", evs)
	}
	// Its counters start again from 0 under the new boot (§16.3).
	var last map[string]any
	for _, m := range r.takeJSON("telemetry") {
		if m["metrics"].(map[string]any)["usage.total.up"] != nil {
			last = m
		}
	}
	if last["boot"].(float64) != 2 {
		t.Fatalf("telemetry boot %v", last["boot"])
	}
	if up := last["metrics"].(map[string]any)["usage.total.up"].(float64); up > 20000 {
		t.Fatalf("counter did not restart from 0: %v", up)
	}
}

// The commands of the old gateway are gone.
func TestOldCommandsAreUnknown(t *testing.T) {
	r := newRig(t).online()
	for _, c := range []string{"ping", "autopilot_reset"} {
		r.cmd("o-"+c, c)
		r.wantAck("o-"+c, "failed", "unknown_cmd")
	}
	// The certificate command exists only on the direct link (§17.6).
	r.cmd("c", "cert", `"part":1,"parts":1,"data":"x"`)
	r.wantAck("c", "failed", "unknown_cmd")
}

// ---- who is in control (§17.4, §17.5) -------------------------------------------------------

func TestControlFollowsTheMode(t *testing.T) {
	want := map[string]any{"idle": nil, "manual": "server", "recording": "server", "path": "server", "fault": nil}
	for mode, control := range want {
		r := newRig(t).online()
		inMode(r, mode)
		r.advance(100 * time.Millisecond)
		if s := r.apState(); s["control"] != control {
			t.Errorf("%s: control %v, want %v", mode, s["control"], control)
		}
	}
}

func TestDirectLinkInControl(t *testing.T) {
	r := newRig(t).online()
	set := func(v string) error { return r.m.set("direct-link", v) }
	if err := set("on"); err != nil {
		t.Fatal(err)
	}
	r.advance(100 * time.Millisecond)
	if s := r.apState(); s["mode"] != "manual" || s["control"] != "link" {
		t.Fatalf("%v", s)
	}
	for _, c := range []string{"manual_start", "manual_stop", "blade", "follow", "record_start", "path_start", "ota", "restart"} {
		r.cmd("n-"+c, c, cmdParams(r, c)...)
		r.wantAck("n-"+c, "failed", "not_in_control")
	}
	r.drive(1, 0.4, 0)
	r.advance(200 * time.Millisecond)
	if r.m.ap.speed != 0 {
		t.Fatal("a setpoint of the server moved the mower")
	}
	// A command that works in any mode does not depend on who is in control (§5.1).
	for _, c := range []string{"speed_limit", "monitor_start", "monitor_stop", "ntrip_set", "ntrip_clear", "geometry", "status", "tasks", "memory", "network", "log_level"} {
		r.cmd("l-"+c, c, cmdParams(r, c)...)
		r.wantAck("l-"+c, "done", "")
	}
	// The loss of the server link changes nothing.
	r.serverStatus("offline")
	r.advance(15 * time.Second)
	r.serverStatus("online")
	r.advance(time.Second)
	if s := r.apState(); s["mode"] != "manual" || s["control"] != "link" {
		t.Fatalf("after a lost server link: %v", s)
	}
	// To take over, the server sends stop and then manual_start.
	r.cmd("s", "stop")
	r.wantAck("s", "done", "")
	r.cmd("m", "manual_start")
	r.wantAck("m", "done", "")
	r.advance(100 * time.Millisecond)
	if s := r.apState(); s["control"] != "server" {
		t.Fatalf("%v", s)
	}
	// The phone cannot take control now, and its loss changes nothing.
	if set("on") == nil {
		t.Fatal("the phone took control from the server")
	}
	_ = set("off")
	if r.m.ap.mode != "manual" {
		t.Fatal("the loss of the direct link stopped the server's driving")
	}
	// A phone that leaves while it is in control leaves the mower in idle.
	r.cmd("s2", "stop")
	_ = set("on")
	_ = set("off")
	r.advance(100 * time.Millisecond)
	if s := r.apState(); s["mode"] != "idle" || s["control"] != nil {
		t.Fatalf("%v", s)
	}
}

// ---- corrections ------------------------------------------------------------------------

const ntripParams = `"host":"caster.example","port":2101,"mountpoint":"MOUNT","user":"someone","password":"ntrip-test-pass"`

func TestNTRIP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	r := newRig(t, func(c *simConfig) { c.statePath = path }).online()
	r.advance(5 * time.Second)
	if v := r.m.ap.value("usage.ntrip.down").(uint64); v != 0 {
		t.Fatalf("corrections without settings: %d", v)
	}
	r.cmd("n1", "ntrip_set", ntripParams)
	r.wantAck("n1", "done", "")
	// Corrections are traffic of their own, also after a restart.
	r.advance(20 * time.Second)
	if v := r.m.ap.value("usage.ntrip.down").(uint64); v < 5000 {
		t.Fatalf("ntrip down %d", v)
	}
	r.cmd("rs", "restart")
	r.advance(20 * time.Second)
	if v := r.m.ap.value("usage.ntrip.down").(uint64); v < 5000 {
		t.Fatalf("ntrip down after a restart %d", v)
	}
	// The password is never reported back and never stored.
	for _, m := range r.out {
		if bytes.Contains(m.payload, []byte("ntrip-test-pass")) {
			t.Fatalf("the password is in %s", m.topic)
		}
	}
	if b, err := os.ReadFile(path); err != nil || bytes.Contains(b, []byte("ntrip-test-pass")) {
		t.Fatalf("state file: %v", err)
	}
	// Without a position the caster sends nothing.
	_ = r.m.set("fix", "none")
	before := r.m.ap.value("usage.ntrip.down").(uint64)
	r.advance(5 * time.Second)
	if v := r.m.ap.value("usage.ntrip.down").(uint64); v != before {
		t.Fatalf("corrections without a position: %d", v-before)
	}
	_ = r.m.set("fix", "rtk_fixed")
	r.cmd("n2", "ntrip_clear")
	r.wantAck("n2", "done", "")
	r.advance(5 * time.Second)
	if v := r.m.ap.value("usage.ntrip.down").(uint64); v != before {
		t.Fatalf("corrections after ntrip_clear: %d", v-before)
	}
	for id, params := range map[string]string{
		"b1": `"port":2101,"mountpoint":"M","user":"u","password":"p"`,
		"b2": `"host":"h","port":"x","mountpoint":"M","user":"u","password":"p"`,
		"b3": `"host":"h","port":0,"mountpoint":"M","user":"u","password":"p"`,
		"b4": `"host":"h","port":2101,"user":"u","password":"p"`,
	} {
		r.cmd(id, "ntrip_set", params)
		r.wantAck(id, "failed", "bad_request")
	}
}

// ---- data usage -------------------------------------------------------------------------

func TestUsageCountsWholePackets(t *testing.T) {
	r := newRig(t).online()
	r.cmd("m", "manual_start")
	seq := 0
	r.driveFor(&seq, 5*time.Second, 0.3, 0)
	// What the mower counts for a topic is the sum of the MQTT packets.
	for _, topic := range []string{"telemetry", "event", "state"} {
		var want uint64
		for _, m := range r.out {
			if m.topic == topic {
				want += uint64(mqttPacketSize(testPrefix+"/"+testName+"/"+m.topic, len(m.payload), m.qos))
			}
		}
		got := r.m.ap.value("usage.mqtt.up." + topic)
		if want == 0 || got == nil || got.(uint64) != want {
			t.Errorf("usage.mqtt.up.%s = %v, want %d", topic, got, want)
		}
	}
	// A topic of the server keeps its full name, traffic down is counted too.
	if r.m.ap.value("usage.mqtt.down.mower/status/server") == nil {
		t.Error("no usage for mower/status/server")
	}
	if r.m.ap.value("usage.mqtt.down.drive") == nil || r.m.ap.value("usage.mqtt.down.cmd") == nil {
		t.Error("no down usage for the mower's topics")
	}
	// total is larger than ntrip plus the topics.
	var sum uint64
	for _, u := range r.m.ap.usage {
		sum += u.up
	}
	if total := r.m.ap.value("usage.total.up").(uint64); total <= sum {
		t.Errorf("total up %d is not above the topics' %d", total, sum)
	}
	// A family member appears in telemetry once it has data.
	r.advance(60 * time.Second)
	var last map[string]any
	for _, m := range r.takeJSON("telemetry") {
		if mm := m["metrics"].(map[string]any); mm["usage.total.up"] != nil {
			last = mm
		}
	}
	if _, ok := last["usage.mqtt.up.telemetry"]; !ok {
		t.Fatalf("no member for the telemetry topic: %v", last)
	}
	if _, ok := last["usage.mqtt.down.path/chunk"]; ok {
		t.Fatal("a member without data")
	}
}

func TestUsageTelemetryPeriod(t *testing.T) {
	// count is the number of telemetry messages that carry the data usage.
	count := func(r *rig) int {
		n := 0
		for _, m := range r.takeJSON("telemetry") {
			mm := m["metrics"].(map[string]any)
			_, usage := mm["usage.total.up"]
			_, signal := mm["signal.rssi"]
			if usage != signal {
				t.Fatalf("the signal and the usage have the same period: %v", mm)
			}
			if usage {
				n++
			}
		}
		return n
	}
	r := newRig(t).online()
	r.advance(190 * time.Second)
	if n := count(r); n != 4 {
		t.Fatalf("%d messages in 192 s, want one per 60 s", n)
	}
	// Another period outside idle; in idle every period is at least 10 s (§7.2).
	r2 := newRig(t, func(c *simConfig) { c.usagePeriod = 5 * time.Second }).online()
	r2.cmd("m", "manual_start")
	count(r2)
	r2.advance(21 * time.Second)
	if n := count(r2); n < 4 || n > 5 {
		t.Fatalf("%d messages in 21 s with a 5 s period", n)
	}
	if e, _ := r2.loadCatalogue().find("signal.rssi"); *e.Period != 5 {
		t.Fatalf("the catalogue says period %v", *e.Period)
	}
}

// ---- messages held while MQTT is down ----------------------------------------------------

func TestReliableMessagesHeldWhileCutOff(t *testing.T) {
	r := newRig(t).online()
	r.events()
	_ = r.m.set("link", "down")
	_ = r.m.set("fix", "none") // raises an event
	r.advance(time.Second)
	_ = r.m.set("fix", "rtk_fixed")
	r.advance(time.Second)
	if len(r.events()) != 0 {
		t.Fatal("events reached the broker while the mower was cut off")
	}
	n := len(r.out)
	_ = r.m.set("link", "up")
	evs := r.events()
	if len(r.out) == n || len(evs) < 2 {
		t.Fatalf("held events not delivered when MQTT came back: %v", evs)
	}
	if evs[0]["event"] != "fix_lost" || evs[1]["event"] != "fix_regained" {
		t.Fatalf("order: %v", evs)
	}
	// Online first, then the held messages.
	var idxStatus, idxEvent int
	for i, m := range r.out {
		if m.topic == "status" && string(m.payload) == "online" {
			idxStatus = i
		}
		if m.topic == "event" {
			idxEvent = i
		}
	}
	if idxStatus > idxEvent {
		t.Fatal("events before the status")
	}
}

func TestHoldLimits(t *testing.T) {
	r := newRig(t).online()
	_ = r.m.set("link", "down")
	a := r.m.ap
	big := bytes.Repeat([]byte("x"), 3000)
	for i := 0; i < 30; i++ { // 90 KB
		a.out("event", 1, false, big)
	}
	if a.heldSize > holdBytes || len(a.held) >= 30 {
		t.Fatalf("held %d messages, %d bytes", len(a.held), a.heldSize)
	}
	// QoS 0 is dropped at once.
	n := len(a.held)
	a.out("telemetry", 0, false, big)
	if len(a.held) != n {
		t.Fatal("QoS 0 was held")
	}
	// Older than 60 s: dropped.
	r.advance(61 * time.Second)
	a.out("event", 1, false, []byte("{}"))
	if len(a.held) != 1 {
		t.Fatalf("%d held after 61 s", len(a.held))
	}
}

// ---- firmware update (§6) --------------------------------------------------------------

func fwImage(version string, size int) []byte {
	b := bytes.Repeat([]byte{0x5A}, size)
	b[0] = 0xE9
	binary.LittleEndian.PutUint32(b[0x20:], 0xABCD5432)
	copy(b[0x30:], append([]byte(version), 0))
	return b
}

func TestOTA(t *testing.T) {
	r := newRig(t).online()
	img := fwImage("0.4.0", 100000) // 25 chunks
	r.files["fw/0.4.0.bin"] = img
	r.cmd("o1", "ota", `"version":"0.4.0"`, `"size":100000`)
	a := r.wantAck("o1", "accepted", "")
	if a["ok"] != true {
		t.Fatal(a)
	}
	if r.served["fw"] != 1 {
		t.Fatalf("requests %d", r.served["fw"])
	}
	// While it runs, every other command is busy, except monitor commands.
	r.cmd("o2", "manual_start")
	r.wantAck("o2", "failed", "busy")
	r.cmd("o3", "monitor_start", `"session":"m","metrics":["system.cpu"],"rate":1`)
	r.wantAck("o3", "done", "")
	r.cmd("o4", "restart")
	r.wantAck("o4", "failed", "busy")
	for _, c := range []string{"status", "tasks", "memory", "network"} {
		r.cmd("o-"+c, c)
		r.wantAck("o-"+c, "done", "")
	}
	r.cmd("o-l", "log_level", `"level":"info"`)
	r.wantAck("o-l", "failed", "busy")
	r.advance(time.Second)
	if r.served["fw"] != 25 {
		t.Fatalf("requests %d, want one per chunk", r.served["fw"])
	}
	// It restarts into the image; the final ack comes from the new image once it
	// has reached the server.
	if got := statusTexts(r); got[len(got)-1] != "offline" {
		t.Fatalf("status %v", got)
	}
	if len(r.acks("o1")) != 1 {
		t.Fatal("the final ack came before the restart")
	}
	r.advance(10 * time.Second)
	acks := r.acks("o1")
	if len(acks) != 2 || acks[1]["state"] != "done" {
		t.Fatalf("acks %v", acks)
	}
	res := acks[1]["result"].(map[string]any)
	if res["version"] != "0.4.0" || res["previous"] != "0.0.0-sim" || res["partition"] != "ota_1" {
		t.Fatalf("result %v", res)
	}
	s := r.apState()
	if s["firmware"] != "0.4.0" || s["previous"] != "0.0.0-sim" || s["partition"] != "ota_1" || s["boot"].(float64) != 2 {
		t.Fatalf("state %v", s)
	}
	// The same version again.
	r.cmd("o5", "ota", `"version":"0.4.0"`)
	r.wantAck("o5", "failed", "same_version")
	// Not busy any more.
	r.cmd("o6", "manual_start")
	r.wantAck("o6", "done", "")
	// ota is allowed in idle only.
	r.cmd("o7", "ota", `"version":"0.9.0"`)
	r.wantAck("o7", "failed", "wrong_mode")
}

func TestOTAErrors(t *testing.T) {
	cases := map[string]struct {
		params []string
		files  map[string][]byte
		drop   int
		signal string
		code   string
	}{
		"same version":  {[]string{`"version":"0.0.0-sim"`}, nil, 0, "", "same_version"},
		"no version":    {[]string{`"size":5`}, nil, 0, "", "bad_request"},
		"bad file name": {[]string{`"version":"1","file":"../x.bin"`}, nil, 0, "", "bad_request"},
		"bad size type": {[]string{`"version":"1","size":"big"`}, nil, 0, "", "bad_request"},
		"low signal":    {[]string{`"version":"1"`}, nil, 0, "-110", "low_signal"},
		"not found":     {[]string{`"version":"1"`}, nil, 0, "", "download_failed"},
		"no answers":    {[]string{`"version":"1"`}, map[string][]byte{"fw/1.bin": fwImage("1", 5000)}, 100, "", "download_failed"},
		"bad size":      {[]string{`"version":"1","size":4999`}, map[string][]byte{"fw/1.bin": fwImage("1", 5000)}, 0, "", "bad_size"},
		"other version": {[]string{`"version":"2"`, `"file":"1.bin"`}, map[string][]byte{"fw/1.bin": fwImage("1", 5000)}, 0, "", "bad_image"},
		"custom file":   {[]string{`"version":"3","file":"build-7.bin"`}, nil, 0, "", "download_failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t).online()
			for k, v := range tc.files {
				r.files[k] = v
			}
			r.drop["fw"] = tc.drop
			if tc.signal != "" {
				_ = r.m.set("signal", tc.signal)
			}
			r.cmd("o", "ota", tc.params...)
			r.advance(70 * time.Second)
			a := r.ack("o")
			if a["state"] != "failed" || a["error"] != tc.code {
				t.Fatalf("%v, want %s", a, tc.code)
			}
			// Nothing changed and it is not busy.
			r.cmd("p", "manual_start")
			r.wantAck("p", "done", "")
			if r.m.ap.version != "0.0.0-sim" {
				t.Fatal("version changed")
			}
		})
	}
}

func TestOTARolledBack(t *testing.T) {
	r := newRig(t).online()
	r.files["fw/0.5.0.bin"] = fwImage("0.5.0", 5000)
	_ = r.m.set("ota-rollback", "on")
	r.cmd("o", "ota", `"version":"0.5.0"`)
	r.advance(25 * time.Second)
	acks := r.acks("o")
	if len(acks) != 2 || acks[1]["error"] != "rolled_back" || acks[1]["state"] != "failed" {
		t.Fatalf("%v", acks)
	}
	if s := r.apState(); s["firmware"] != "0.0.0-sim" || s["partition"] != "ota_0" || s["boot"].(float64) != 3 {
		t.Fatalf("the old image should run again: %v", s)
	}
}

// stop cancels an update before the restart.
func TestStopCancelsOTA(t *testing.T) {
	r := newRig(t).online()
	r.files["fw/0.3.0.bin"] = fwImage("0.3.0", 9000)
	r.drop["fw"] = 1
	r.cmd("o2", "ota", `"version":"0.3.0"`)
	r.advance(time.Second)
	r.cmd("st", "stop")
	r.wantAck("o2", "failed", "cancelled")
	r.wantAck("st", "done", "")
	r.cmd("p2", "manual_start")
	r.wantAck("p2", "done", "")
}

func TestBootCounterSurvivesRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	r1 := newRig(t, func(c *simConfig) { c.statePath = path })
	if r1.m.ap.st.Boot != 1 {
		t.Fatal("first boot")
	}
	r2 := newRig(t, func(c *simConfig) { c.statePath = path })
	if r2.m.ap.st.Boot != 2 {
		t.Fatalf("boot after restarting devsim: %d", r2.m.ap.st.Boot)
	}
	r2.m.setMQTT(true)
	r2.serverStatus("online")
	r2.advance(2 * time.Second)
	if r2.apState()["boot"].(float64) != 2 {
		t.Fatal("state does not show the new boot")
	}
	var raw savedState
	b, _ := os.ReadFile(path)
	if json.Unmarshal(b, &raw) != nil || raw.Boot != 2 {
		t.Fatalf("state file: %s", b)
	}
}

func TestDownloadDelay(t *testing.T) {
	r := newRig(t).online()
	r.files["fw/0.4.0.bin"] = fwImage("0.4.0", 3*chunkSize)
	if err := r.m.set("download-delay", "2000"); err != nil {
		t.Fatal(err)
	}
	r.cmd("o", "ota", `"version":"0.4.0"`)
	r.advance(time.Second)
	if n := r.served["fw"]; n != 1 {
		t.Fatalf("%d requests in the first second", n)
	}
	r.advance(4 * time.Second)
	if n := r.served["fw"]; n != 3 {
		t.Fatalf("%d requests after 5 s", n)
	}
}
