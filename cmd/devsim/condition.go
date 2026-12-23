package main

import (
	"encoding/json"
	"math"
	"slices"
	"time"
)

// What the mower tells about itself on request (wiki Mower-Protocol §8
// Geometry, §8.1) and the log level (§19.2). The numbers that change are the
// ones of the telemetry, so the two never disagree.

// Together with the metrics system.memory.pct and system.psram.pct.
const (
	memoryTotal = 444_416
	psramTotal  = 8_388_608
)

// geometry is the example of §8, which holds the values of the mower.
var geometry = json.RawMessage(`{"outline":[[-0.15,0.1375],[-0.15,-0.1375],[0.205,-0.1375],[0.2675,-0.2],[0.3675,-0.2],` +
	`[0.43,-0.1375],[0.43,0.1375],[0.3675,0.2],[0.2675,0.2],[0.205,0.1375]],` +
	`"wheels":{"track_width":0.375,"diameter":0.3,"width":0.05},"antenna":[0.18,0],` +
	`"blades":[{"centre":[0.18,0],"diameter":0.22}],"cut_width":0.22}`)

// wheels are the ones of geometry, so the movement fits what the mower tells.
var wheels = func() (w struct {
	TrackWidth float64 `json:"track_width"`
	Diameter   float64 `json:"diameter"`
}) {
	g := struct{ Wheels any }{&w}
	if err := json.Unmarshal(geometry, &g); err != nil {
		panic(err)
	}
	return w
}()

// condTasks lists the tasks with the least free stack first; core null: it can run on both.
var condTasks = json.RawMessage(`{"count":6,"tasks":[` +
	`{"name":"IDLE0","core":0,"priority":0,"cpu":88,"stack_free":620},` +
	`{"name":"IDLE1","core":1,"priority":0,"cpu":68.5,"stack_free":640},` +
	`{"name":"motion","core":1,"priority":20,"cpu":11.8,"stack_free":1820},` +
	`{"name":"mqtt","core":null,"priority":5,"cpu":3.2,"stack_free":2410},` +
	`{"name":"control","core":null,"priority":10,"cpu":2.1,"stack_free":3104},` +
	`{"name":"gnss","core":null,"priority":8,"cpu":1.4,"stack_free":3380}]}`)

func (a *autopilot) condStatus(now time.Time) map[string]any {
	return map[string]any{
		"uptime": int(a.uptime()), "reset": a.bootReason, "clock": a.clockSet,
		"temperature": a.value("system.temperature"), "load": []any{a.value("system.core0"), a.value("system.core1")},
		"gateway": "rmx-mower-gateway,1.0.0,0000000", "log_level": a.logLevelAt(now), "crash_report": a.st.Crash != nil,
		"parts": map[string]bool{"motors": true, "gnss": true, "gateway": true, "modem": true, "wifi": true},
	}
}

func (a *autopilot) condMemory() map[string]any {
	free, psram := a.value("system.memory.free"), a.value("system.psram.free")
	return map[string]any{
		"internal": map[string]any{"total": memoryTotal, "free": free, "min_free": a.value("system.memory.min_free"), "largest": a.value("system.memory.largest")},
		"psram":    map[string]any{"total": psramTotal, "free": psram, "min_free": psram, "largest": psram},
		"nvs":      map[string]any{"nvs": a.value("system.nvs.pct"), "identity": 18.0},
	}
}

func (a *autopilot) condNetwork(now time.Time) map[string]any {
	since := int(now.Sub(a.onlineAt).Seconds())
	var noCaster any
	ntrip := a.st.NTRIP && a.fixLevel() >= 1
	switch {
	case !a.st.NTRIP:
		noCaster = "No caster settings"
	case !ntrip:
		noCaster = "No position for the caster"
	}
	phone := 0
	if a.control == "link" {
		phone = 1
	}
	// The question came through the server, so these two are up.
	return map[string]any{
		"lte":    map[string]any{"up": true, "seconds": since, "rssi": a.sw.signal, "error": nil},
		"server": map[string]any{"up": true, "seconds": since, "error": nil},
		"ntrip":  map[string]any{"up": ntrip, "seconds": since, "error": noCaster},
		"wifi":   map[string]any{"up": true, "clients": phone, "link": phone == 1},
	}
}

// logLevelAt is the level now: a level with an end falls back to warning.
func (a *autopilot) logLevelAt(now time.Time) string {
	if !a.logUntil.IsZero() && !now.Before(a.logUntil) {
		a.logLevel, a.logUntil = "warning", time.Time{}
	}
	return a.logLevel
}

func (a *autopilot) cmdLogLevel(env cmdEnv, now time.Time) (func(), string) {
	level, _ := env.str("level")
	if !slices.Contains([]string{"error", "warning", "info", "debug"}, level) {
		return nil, "level must be error, warning, info or debug"
	}
	var seconds *int
	if level == "info" || level == "debug" { // the others have no end
		n := 600.0
		if env.has("seconds") {
			var ok bool
			if n, ok = env.num("seconds"); !ok || n < 1 || n > 3600 || n != math.Trunc(n) {
				return nil, "seconds must be a whole number from 1 to 3600"
			}
		}
		s := int(n)
		seconds = &s
	}
	return func() {
		a.logLevel, a.logUntil = level, time.Time{}
		if seconds != nil {
			a.logUntil = now.Add(time.Duration(*seconds) * time.Second)
		}
		a.logf("info", "log", "log level %s", level)
		a.recv.done(env, map[string]any{"level": level, "seconds": seconds})
	}, ""
}
