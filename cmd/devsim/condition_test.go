package main

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// The commands that read the condition, written from the tables of §8.1.

func keys(m map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

func wantKeys(t *testing.T, what string, v any, names ...string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	got := keys(m)
	for _, n := range names {
		if !got[n] {
			t.Errorf("%s: no field %s in %v", what, n, v)
		}
		delete(got, n)
	}
	if !ok || len(got) > 0 {
		t.Errorf("%s: not in the contract: %v", what, got)
	}
	return m
}

func TestConditionCommands(t *testing.T) {
	r := newRig(t).online()
	r.advance(60 * time.Second)
	result := func(cmd string) any {
		r.cmd("r-"+cmd, cmd)
		a := r.wantAck("r-"+cmd, "done", "")
		if b, _ := json.Marshal(a); len(b) > 4096 {
			t.Errorf("%s: the ack has %d bytes", cmd, len(b))
		}
		return a["result"]
	}
	s := wantKeys(t, "status", result("status"), "uptime", "reset", "clock", "temperature", "load", "gateway", "log_level", "crash_report", "parts")
	wantKeys(t, "parts", s["parts"], "motors", "gnss", "gateway", "modem", "wifi")
	if s["reset"] != "power_on" || s["clock"] != true || s["log_level"] != "warning" || s["uptime"].(float64) < 60 || len(s["load"].([]any)) != 2 {
		t.Errorf("status %v", s)
	}
	tk := wantKeys(t, "tasks", result("tasks"), "count", "tasks")
	last := -1.0
	list := tk["tasks"].([]any)
	if len(list) == 0 || len(list) > 32 || tk["count"].(float64) != float64(len(list)) {
		t.Errorf("tasks %v", tk)
	}
	for _, v := range list {
		one := wantKeys(t, "task", v, "name", "core", "priority", "cpu", "stack_free")
		if free := one["stack_free"].(float64); free < last {
			t.Errorf("the task with the least free stack comes first: %v", list)
		} else {
			last = free
		}
	}
	m := wantKeys(t, "memory", result("memory"), "internal", "psram", "nvs")
	for _, k := range []string{"internal", "psram"} {
		mem := wantKeys(t, k, m[k], "total", "free", "min_free", "largest")
		if mem["free"].(float64) >= mem["total"].(float64) || mem["min_free"].(float64) > mem["free"].(float64) {
			t.Errorf("%s %v", k, mem)
		}
	}
	n := wantKeys(t, "network", result("network"), "lte", "server", "ntrip", "wifi")
	wantKeys(t, "lte", n["lte"], "up", "seconds", "rssi", "error")
	wantKeys(t, "server", n["server"], "up", "seconds", "error")
	wantKeys(t, "wifi", n["wifi"], "up", "clients", "link")
	if c := wantKeys(t, "ntrip", n["ntrip"], "up", "seconds", "error"); c["up"] != false || c["error"] == nil {
		t.Errorf("ntrip without settings: %v", c)
	}
	wantKeys(t, "geometry", result("geometry"), "outline", "wheels", "antenna", "blades", "cut_width")

	// After a restart the reason and the uptime are new.
	r.cmd("rs", "restart")
	r.advance(10 * time.Second)
	r.cmd("after", "status")
	if s := r.ack("after")["result"].(map[string]any); s["reset"] != "restart" || s["uptime"].(float64) > 10 {
		t.Errorf("after a restart: %v", s)
	}
}

func TestLogLevel(t *testing.T) {
	r := newRig(t).online()
	level := func(id string) any {
		r.cmd(id, "status")
		return r.ack(id)["result"].(map[string]any)["log_level"]
	}
	r.cmd("a", "log_level", `"level":"info","seconds":30`)
	if res := r.wantAck("a", "done", "")["result"].(map[string]any); res["level"] != "info" || res["seconds"] != 30.0 {
		t.Fatalf("%v", res)
	}
	r.advance(29 * time.Second)
	if l := level("a1"); l != "info" {
		t.Fatalf("after 29 s: %v", l)
	}
	r.advance(2 * time.Second)
	if l := level("a2"); l != "warning" {
		t.Fatalf("after 31 s: %v", l)
	}
	r.cmd("b", "log_level", `"level":"debug"`)
	if res := r.wantAck("b", "done", "")["result"].(map[string]any); res["seconds"] != 600.0 {
		t.Fatalf("600 s unless given: %v", res)
	}
	// error has no end, and a restart ends it.
	r.cmd("c", "log_level", `"level":"error","seconds":5`)
	if res := r.wantAck("c", "done", "")["result"].(map[string]any); res["seconds"] != nil {
		t.Fatalf("%v", res)
	}
	r.advance(20 * time.Second)
	if l := level("c1"); l != "error" {
		t.Fatalf("%v", l)
	}
	r.cmd("rs", "restart")
	r.advance(10 * time.Second)
	if l := level("c2"); l != "warning" {
		t.Fatalf("after a restart: %v", l)
	}
	for id, p := range map[string]string{"x1": `"level":"loud"`, "x2": `"seconds":5`, "x3": `"level":"info","seconds":0`, "x4": `"level":"info","seconds":3601`, "x5": `"level":"info","seconds":1.5`} {
		r.cmd(id, "log_level", p)
		r.wantAck(id, "failed", "bad_request")
	}
}

// §5.1, "Which error comes first".
func TestTheFirstErrorIsReported(t *testing.T) {
	past, future := `"expires_at":1700000000`, `"expires_at":9999999999`
	r := newRig(t).online()
	_ = r.m.set("direct-link", "on")
	expect := func(id, cmd, code string, params ...string) {
		t.Helper()
		r.cmd(id, cmd, params...)
		r.wantAck(id, "failed", code)
	}
	expect("a", "dance", "unknown_cmd", past)
	expect("b", "blade", "bad_request", `"on":1`, past)
	expect("c", "ota", "expired", `"version":"1"`, past)
	expect("d", "ota", "not_in_control", `"version":"1"`, future) // and it is the wrong mode
	r.cmd("s", "stop")
	expect("e", "blade", "wrong_mode", `"on":true,"rpm":1`) // and no setpoints arrive
	r.files["fw/1.bin"] = testImage("1", 9000)
	r.drop["fw"] = 1
	r.cmd("o", "ota", `"version":"1"`)
	r.wantAck("o", "accepted", "")
	expect("f", "record_start", "bad_request", `"session":"no spaces"`)
	expect("g", "record_stop", "busy") // and it is the wrong mode
}

func TestOldFirmware(t *testing.T) {
	r := newRig(t).online()
	_ = r.m.set("old-firmware", "on")
	for _, c := range []string{"geometry", "status", "tasks", "memory", "network", "log_level"} {
		r.cmd("n-"+c, c, cmdParams(r, c)...)
		r.wantAck("n-"+c, "failed", "unknown_cmd")
	}
	r.cmd("m", "manual_start")
	r.wantAck("m", "done", "")
}

// A turn on the spot moves the wheels by the track width that geometry tells.
func TestMovementUsesTheTrackWidthOfTheGeometry(t *testing.T) {
	var g struct {
		Wheels struct {
			TrackWidth float64 `json:"track_width"`
			Diameter   float64 `json:"diameter"`
		}
	}
	if err := json.Unmarshal(geometry, &g); err != nil || g.Wheels.TrackWidth != 0.375 {
		t.Fatalf("%v %+v", err, g)
	}
	r := newRig(t).online()
	r.cmd("m", "manual_start")
	seq := 0
	r.driveFor(&seq, 3*time.Second, 0, 1)
	want := g.Wheels.TrackWidth / 2
	approx(t, "left", r.m.ap.vl, -want, 0.001)
	approx(t, "right", r.m.ap.vr, want, 0.001)
	approx(t, "rpm", float64(r.m.ap.value("drive.right.rpm").(int)), want/(math.Pi*g.Wheels.Diameter)*60, 0.5)
}
