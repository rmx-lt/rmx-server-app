package main

import (
	"strings"
	"testing"
	"time"
)

// The state machine of §8, written from the contract's table, not from the code.

var sha64 = strings.Repeat("a", 64)

// cmdParams are minimal valid parameters for each command, so that a command
// that is allowed in a mode gets past the parameter checks.
func cmdParams(r *rig, cmd string) []string {
	switch cmd {
	case "blade":
		return []string{`"on":true,"rpm":2500`}
	case "speed_limit":
		return []string{`"limits":{"edge":0.3}`}
	case "follow":
		return []string{pointsJSON(r.geo(30, 0))}
	case "record_start":
		return []string{`"session":"r-1"`}
	case "path_start":
		return []string{`"path":"j-1","size":10,"sha256":"` + sha64 + `"`}
	case "monitor_start":
		return []string{`"session":"m-1","metrics":["battery.v"],"rate":10`}
	case "ntrip_set":
		return []string{ntripParams}
	case "log_level":
		return []string{`"level":"info"`}
	case "ota":
		return []string{`"version":"9.9.9"`}
	}
	return nil
}

// inMode brings the mower into a mode.
func inMode(r *rig, mode string) {
	r.t.Helper()
	switch mode {
	case "idle":
	case "manual":
		r.cmd("p-manual", "manual_start")
	case "recording":
		r.cmd("p-manual", "manual_start")
		r.cmd("p-rec", "record_start", `"session":"r-0"`)
	case "path":
		r.cmd("p-follow", "follow", pointsJSON(r.geo(40, 0)))
	case "fault":
		if err := r.m.set("fault", "motor_stall"); err != nil {
			r.t.Fatal(err)
		}
		r.advance(100 * time.Millisecond)
	}
	if got := r.m.ap.mode; got != mode {
		r.t.Fatalf("could not enter mode %s, in %s", mode, got)
	}
}

func TestStateMachineTable(t *testing.T) {
	any5 := []string{"idle", "manual", "recording", "path", "fault"}
	// §8, "Allowed in".
	allowed := map[string][]string{
		"stop":          any5,
		"manual_start":  {"idle"},
		"manual_stop":   {"manual"},
		"blade":         {"manual", "recording"},
		"speed_limit":   any5,
		"follow":        {"idle", "manual"},
		"record_start":  {"idle", "manual"},
		"record_stop":   {"recording"},
		"path_start":    {"idle"},
		"pause":         {"path"},
		"resume":        {"path"},
		"clear_fault":   {"fault"},
		"monitor_start": any5,
		"monitor_stop":  any5,
		"ota":           {"idle"},
		"restart":       {"idle", "fault"},
		"ntrip_set":     any5,
		"ntrip_clear":   any5,
		"geometry":      any5,
		"status":        any5,
		"tasks":         any5,
		"memory":        any5,
		"network":       any5,
		"log_level":     any5,
	}
	for cmd, modes := range allowed {
		for _, mode := range any5 {
			t.Run(cmd+"/"+mode, func(t *testing.T) {
				r := newRig(t).online()
				inMode(r, mode)
				r.cmd("t-1", cmd, cmdParams(r, cmd)...)
				a := r.ack("t-1")
				if contains(modes, mode) {
					if a["error"] == "wrong_mode" {
						t.Fatalf("%s must be allowed in %s: %v", cmd, mode, a)
					}
				} else if a["error"] != "wrong_mode" || a["state"] != "failed" || a["ok"] != false {
					t.Fatalf("%s in %s must fail with wrong_mode: %v", cmd, mode, a)
				}
			})
		}
	}
}

func TestStateMachineTransitions(t *testing.T) {
	r := newRig(t).online()
	mode := func() string { return r.apState()["mode"].(string) }
	step := func(id, cmd string, wantMode string, params ...string) {
		t.Helper()
		r.cmd(id, cmd, params...)
		r.advance(100 * time.Millisecond)
		if a := r.ack(id); a["state"] != "done" {
			t.Fatalf("%s: %v", cmd, a)
		}
		if got := mode(); got != wantMode {
			t.Fatalf("after %s: mode %s, want %s", cmd, got, wantMode)
		}
	}
	step("a1", "manual_start", "manual")
	step("a2", "record_start", "recording", `"session":"r-1"`)
	if r.apState()["recording"] != "r-1" {
		t.Fatalf("recording session not in state: %v", r.apState())
	}
	step("a3", "record_stop", "manual")
	step("a4", "manual_stop", "idle")
	step("a5", "manual_start", "manual")
	step("a6", "stop", "idle")
	step("a7", "record_start", "recording", `"session":"r-2"`) // idle allows record_start
	step("a8", "stop", "idle")
	if r.apState()["recording"] != nil {
		t.Fatalf("recording not cleared: %v", r.apState())
	}

	// follow from manual returns to manual; from idle to idle.
	step("b1", "manual_start", "manual")
	r.cmd("b2", "follow", pointsJSON(r.geo(0.4, 0)))
	r.advance(100 * time.Millisecond)
	if mode() != "path" {
		t.Fatalf("follow: mode %s", mode())
	}
	r.advance(5 * time.Second)
	r.wantAck("b2", "done", "")
	if mode() != "manual" {
		t.Fatalf("after follow from manual: %s", mode())
	}
}

func TestStopIsAcceptedEverywhere(t *testing.T) {
	for _, mode := range []string{"idle", "manual", "recording", "path", "fault"} {
		r := newRig(t).online()
		inMode(r, mode)
		r.cmd("s-1", "stop")
		r.advance(100 * time.Millisecond)
		r.wantAck("s-1", "done", "")
		want := "idle"
		if mode == "fault" {
			want = "fault" // §8: fault stays fault
		}
		if got := r.apState()["mode"]; got != want {
			t.Errorf("stop in %s: mode %v, want %s", mode, got, want)
		}
	}
}

func TestLongRunningAcks(t *testing.T) {
	r := newRig(t).online()
	r.cmd("f-1", "follow", pointsJSON(r.geo(0.5, 0)))
	a := r.wantAck("f-1", "accepted", "")
	if a["ok"] != true {
		t.Fatal(a)
	}
	r.advance(6 * time.Second)
	acks := r.acks("f-1")
	if len(acks) != 2 || acks[1]["state"] != "done" || acks[1]["result"] == nil {
		t.Fatalf("want accepted then done with a result: %v", acks)
	}

	// stop ends a path with the final ack "cancelled".
	r.cmd("f-2", "follow", pointsJSON(r.geo(30, 0)))
	r.advance(time.Second)
	r.cmd("f-3", "stop")
	r.wantAck("f-2", "failed", "cancelled")
	r.wantAck("f-3", "done", "")
	r.advance(100 * time.Millisecond)
	if r.apState()["mode"] != "idle" {
		t.Fatal("not idle after stop")
	}
}

func TestFollowErrors(t *testing.T) {
	r := newRig(t).online()
	for id, params := range map[string][]string{
		"e1": {},
		"e2": {`"points":[]`},
		"e3": {`"points":[[1]]`},
		"e4": {`"points":[[91,0]]`},
		"e5": {pointsJSON(r.geo(1, 0)), `"type":"mow"`},
		"e6": {pointsJSON(r.geo(1, 0)), `"reverse":"yes"`},
	} {
		r.cmd(id, "follow", params...)
		r.wantAck(id, "failed", "bad_request")
	}
	var many [][2]float64
	for i := 0; i < 101; i++ {
		many = append(many, r.geo(float64(i)*0.1, 0))
	}
	r.cmd("e7", "follow", pointsJSON(many...))
	r.wantAck("e7", "failed", "bad_request")
	var hundred [][2]float64
	for i := 0; i < 100; i++ {
		hundred = append(hundred, r.geo(float64(i)*0.1, 0))
	}
	r.cmd("e8", "follow", pointsJSON(hundred...))
	r.wantAck("e8", "accepted", "")

	// no_fix without a fixed solution; the mode stays.
	r = newRig(t).online()
	_ = r.m.set("fix", "rtk_float")
	r.cmd("n1", "follow", pointsJSON(r.geo(1, 0)))
	r.wantAck("n1", "failed", "no_fix")
	r.cmd("n2", "path_start", `"path":"j","size":1,"sha256":"`+sha64+`"`)
	r.wantAck("n2", "failed", "no_fix")
	if r.m.ap.mode != "idle" {
		t.Fatal("mode changed on no_fix")
	}
}

func TestFollowReverseKeepsHeading(t *testing.T) {
	r := newRig(t).online()
	// Heading starts at 90° (east). A point 1 m to the west behind the mower is
	// reached by driving backwards, without turning round.
	r.cmd("rv", "follow", pointsJSON(r.geo(-1, 0)), `"reverse":true`)
	r.advance(8 * time.Second)
	r.wantAck("rv", "done", "")
	approx(t, "heading", r.m.ap.heading, 90, 3)
	approx(t, "x", r.m.ap.x, -1, 0.2)

	// Without reverse the mower turns round and drives there.
	r2 := newRig(t).online()
	r2.cmd("fw", "follow", pointsJSON(r2.geo(-1, 0)))
	r2.advance(12 * time.Second)
	r2.wantAck("fw", "done", "")
	approx(t, "heading", r2.m.ap.heading, 270, 25)
}

func TestFollowBlade(t *testing.T) {
	r := newRig(t).online()
	r.cmd("b1", "follow", pointsJSON(r.geo(2, 0)), `"type":"fill"`)
	r.advance(2 * time.Second)
	if !r.m.ap.blade {
		t.Fatal("blade off during a follow of type fill")
	}
	r.advance(10 * time.Second)
	r.wantAck("b1", "done", "")
	if r.m.ap.blade {
		t.Fatal("blade on after the path")
	}
	r.cmd("b2", "follow", pointsJSON(r.geo(4, 0)))
	r.advance(2 * time.Second)
	if r.m.ap.blade {
		t.Fatal("blade on in a follow without type")
	}
}

func TestBladeRules(t *testing.T) {
	r := newRig(t).online()
	r.cmd("m", "manual_start")
	// Without valid setpoints the blade does not start (§8).
	r.cmd("b0", "blade", `"on":true,"rpm":2000`)
	r.wantAck("b0", "failed", "failed")
	seq := 0
	r.driveFor(&seq, time.Second, 0, 0)
	r.cmd("b1", "blade", `"on":true,"rpm":2000`)
	r.wantAck("b1", "done", "")
	r.driveFor(&seq, 2*time.Second, 0, 0)
	approx(t, "rpm", r.m.ap.bladeRPM, 2000, 1)
	// A refused command changes nothing.
	for id, p := range map[string]string{"e1": `"rpm":1000`, "e2": `"on":true`, "e3": `"on":true,"rpm":3001`,
		"e4": `"on":true,"rpm":-1`, "e5": `"on":true,"rpm":"fast"`} {
		r.cmd(id, "blade", p)
		r.wantAck(id, "failed", "bad_request")
	}
	if !r.m.ap.blade || r.m.ap.bladeSet != 2000 {
		t.Fatalf("a refused command changed the blade: %v %v", r.m.ap.blade, r.m.ap.bladeSet)
	}
	// The speed changes while it runs; at 0 it is on and stands still.
	r.cmd("b2", "blade", `"on":true,"rpm":0`)
	r.wantAck("b2", "done", "")
	r.driveFor(&seq, 2*time.Second, 0, 0)
	if !r.m.ap.blade || r.m.ap.bladeRPM != 0 {
		t.Fatalf("rpm 0: on %v, %v rpm", r.m.ap.blade, r.m.ap.bladeRPM)
	}
	r.cmd("b3", "blade", `"on":false`) // off needs no rpm
	r.wantAck("b3", "done", "")
	if r.m.ap.blade {
		t.Fatal("blade on after on:false")
	}
	// Every mode change switches it off, and so does stop.
	r.cmd("b4", "blade", `"on":true,"rpm":3000`)
	r.cmd("rs", "record_start", `"session":"r-1"`)
	if r.m.ap.blade {
		t.Fatal("blade still on after a mode change")
	}
	r.driveFor(&seq, time.Second, 0, 0)
	r.cmd("b5", "blade", `"on":true,"rpm":3000`)
	r.wantAck("b5", "done", "")
	r.cmd("st", "stop")
	if r.m.ap.blade {
		t.Fatal("blade on after stop")
	}
}

func TestPauseResume(t *testing.T) {
	r := newRig(t).online()
	r.cmd("f", "follow", pointsJSON(r.geo(3, 0)), `"type":"fill"`)
	r.advance(2 * time.Second)
	r.cmd("p1", "pause")
	r.wantAck("p1", "done", "")
	r.advance(100 * time.Millisecond)
	if r.apState()["paused"] != "command" {
		t.Fatalf("paused: %v", r.apState()["paused"])
	}
	x := r.m.ap.x
	r.advance(2 * time.Second)
	approx(t, "x while paused", r.m.ap.x, x, 0.001)
	if r.m.ap.blade {
		t.Fatal("blade on while paused")
	}
	r.cmd("p2", "pause") // done also when already paused
	r.wantAck("p2", "done", "")
	r.cmd("r1", "resume")
	r.wantAck("r1", "done", "")
	r.advance(100 * time.Millisecond)
	if r.apState()["paused"] != nil {
		t.Fatal("still paused after resume")
	}
	if !r.m.ap.blade {
		t.Fatal("blade did not come back after resume inside a blade-on path")
	}
	r.cmd("r2", "resume") // done also when not paused
	r.wantAck("r2", "done", "")
	r.advance(10 * time.Second)
	r.wantAck("f", "done", "")

	// resume without a fixed solution: no_fix, and it stays paused.
	r = newRig(t).online()
	r.cmd("f", "follow", pointsJSON(r.geo(30, 0)))
	r.advance(time.Second)
	r.cmd("p", "pause")
	_ = r.m.set("fix", "rtk_float")
	r.cmd("r", "resume")
	r.wantAck("r", "failed", "no_fix")
	if r.m.ap.paused == nil {
		t.Fatal("resumed without a fix")
	}
}

func TestFixLossPausesAndResumes(t *testing.T) {
	r := newRig(t).online()
	r.cmd("f", "follow", pointsJSON(r.geo(40, 0)), `"type":"fill"`)
	r.advance(2 * time.Second)
	r.events()
	_ = r.m.set("fix", "rtk_float")
	r.advance(time.Second) // within the grace period the path goes on
	if r.m.ap.paused != nil {
		t.Fatal("paused at once")
	}
	r.advance(3 * time.Second)
	if p := r.apState()["paused"]; p != "fix" {
		t.Fatalf("paused = %v, want fix", p)
	}
	if r.m.ap.blade {
		t.Fatal("blade on while paused")
	}
	evs := r.events()
	names := eventNames(evs)
	if !contains(names, "fix_lost") || !contains(names, "path_paused") {
		t.Fatalf("events %v", names)
	}
	for _, e := range evs {
		if e["event"] == "fix_lost" && e["fix"] != "rtk_float" {
			t.Fatalf("fix_lost: %v", e)
		}
		if e["event"] == "path_paused" && e["reason"] != "fix" {
			t.Fatalf("path_paused: %v", e)
		}
	}
	_ = r.m.set("fix", "rtk_fixed")
	r.advance(500 * time.Millisecond)
	names = eventNames(r.events())
	if !contains(names, "fix_regained") || !contains(names, "path_resumed") {
		t.Fatalf("events after fix returned: %v", names)
	}
	if r.m.ap.paused != nil {
		t.Fatal("did not continue by itself")
	}
	if !r.m.ap.blade {
		t.Fatal("blade did not come back after a pause for the fix")
	}
}

func TestLinkLossPausesPathUntilResume(t *testing.T) {
	r := newRig(t).online()
	r.cmd("f", "follow", pointsJSON(r.geo(40, 0)), `"type":"fill"`)
	r.advance(2 * time.Second)
	r.events()
	r.serverStatus("offline")
	r.advance(9 * time.Second) // shorter drops change nothing
	if r.m.ap.paused != nil {
		t.Fatal("paused before 10 s")
	}
	r.advance(2500 * time.Millisecond)
	if p := r.apState()["paused"]; p != "link" {
		t.Fatalf("paused = %v, want link", p)
	}
	if !contains(eventNames(r.events()), "path_paused") {
		t.Fatal("no path_paused event")
	}
	r.serverStatus("online")
	r.advance(3 * time.Second)
	if r.apState()["paused"] != "link" {
		t.Fatal("did not stay paused when the link returned")
	}
	if r.m.ap.blade {
		t.Fatal("blade on while paused for the link")
	}
	r.cmd("r", "resume")
	r.wantAck("r", "done", "")
	r.advance(100 * time.Millisecond)
	if r.apState()["paused"] != nil {
		t.Fatal("resume did not continue")
	}
	if !r.m.ap.blade {
		t.Fatal("blade did not come back after resume from a link pause")
	}
}

func TestShortLinkDropChangesNothing(t *testing.T) {
	r := newRig(t).online()
	r.cmd("f", "follow", pointsJSON(r.geo(40, 0)))
	r.advance(time.Second)
	r.serverStatus("offline")
	r.advance(8 * time.Second)
	r.serverStatus("online")
	r.advance(15 * time.Second)
	if r.m.ap.paused != nil {
		t.Fatal("a drop shorter than 10 s paused the path")
	}
}

func TestFixPauseBecomesLinkPause(t *testing.T) {
	r := newRig(t).online()
	r.cmd("f", "follow", pointsJSON(r.geo(40, 0)))
	r.advance(time.Second)
	_ = r.m.set("fix", "none")
	r.advance(4 * time.Second)
	if r.m.ap.paused == nil || *r.m.ap.paused != "fix" {
		t.Fatal("not paused for the fix")
	}
	r.serverStatus("offline")
	r.advance(11 * time.Second)
	if p := r.apState()["paused"]; p != "link" {
		t.Fatalf("paused = %v, want link", p)
	}
	_ = r.m.set("fix", "rtk_fixed")
	r.advance(time.Second)
	if r.m.ap.paused == nil {
		t.Fatal("a path paused for the link continued with the fix")
	}
}

func TestFaults(t *testing.T) {
	r := newRig(t).online()
	r.cmd("f", "follow", pointsJSON(r.geo(40, 0)), `"type":"fill"`)
	r.advance(2 * time.Second)
	r.events()
	_ = r.m.set("fault", "motor_stall")
	r.advance(100 * time.Millisecond)
	s := r.apState()
	f, _ := s["fault"].(map[string]any)
	if s["mode"] != "fault" || f["code"] != "motor_stall" || f["message"] == "" {
		t.Fatalf("state after a fault: %v", s)
	}
	// The running command ends with the fault code.
	r.wantAck("f", "failed", "motor_stall")
	evs := r.events()
	if len(evs) != 1 || evs[0]["event"] != "fault" || evs[0]["code"] != "motor_stall" {
		t.Fatalf("events: %v", evs)
	}
	if r.m.ap.blade || r.m.ap.speed != 0 {
		t.Fatal("not stopped in fault")
	}
	// Motion is refused; stop leaves fault.
	r.cmd("g", "follow", pointsJSON(r.geo(1, 0)))
	r.wantAck("g", "failed", "wrong_mode")
	r.cmd("h", "manual_start")
	r.wantAck("h", "failed", "wrong_mode")
	// clear_fault fails with the code while the cause is there.
	r.cmd("c1", "clear_fault")
	r.wantAck("c1", "failed", "motor_stall")
	if r.m.ap.mode != "fault" {
		t.Fatal("left fault with the cause present")
	}
	_ = r.m.set("fault", "none")
	r.cmd("c2", "clear_fault")
	r.wantAck("c2", "done", "")
	r.advance(100 * time.Millisecond)
	if r.apState()["mode"] != "idle" || r.apState()["fault"] != nil {
		t.Fatalf("after clear_fault: %v", r.apState())
	}
	if !contains(eventNames(r.events()), "fault_cleared") {
		t.Fatal("no fault_cleared event")
	}
}

func TestFaultFromAnyMode(t *testing.T) {
	for _, mode := range []string{"idle", "manual", "recording", "path"} {
		for _, code := range faultCodes {
			r := newRig(t).online()
			inMode(r, mode)
			_ = r.m.set("fault", code)
			r.advance(100 * time.Millisecond)
			if r.m.ap.mode != "fault" || r.m.ap.fault.Code != code {
				t.Errorf("%s/%s: mode %s", mode, code, r.m.ap.mode)
			}
		}
	}
}

func TestEmptyBatteryBlocksNothing(t *testing.T) {
	r := newRig(t).online()
	r.events()
	_ = r.m.set("battery", "0")
	r.advance(time.Second)
	if evs := r.events(); len(evs) != 0 || r.m.ap.mode != "idle" {
		t.Fatalf("mode %s, events %v", r.m.ap.mode, evs)
	}
}

func TestEventsHaveBootAndSeq(t *testing.T) {
	r := newRig(t).online()
	_ = r.m.set("fix", "none")
	r.advance(100 * time.Millisecond)
	_ = r.m.set("fix", "rtk_fixed")
	r.advance(100 * time.Millisecond)
	evs := r.takeJSON("event")
	if len(evs) < 3 || evs[0]["event"] != "boot" || evs[0]["seq"].(float64) != 0 {
		t.Fatalf("events: %v", evs)
	}
	if evs[0]["firmware"] == nil || evs[0]["reason"] == nil {
		t.Fatalf("boot event: %v", evs[0])
	}
	for i, e := range evs {
		if int(e["seq"].(float64)) != i || e["boot"].(float64) != 1 || e["time"] == nil && i > 0 {
			t.Fatalf("event %d: %v", i, e)
		}
	}
}
