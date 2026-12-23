//go:build integration

// Every command that the server may send (wiki Mower-Protocol §5.1, §8), from
// the API to the simulated mower and back: its answer and its errors.
//
// Covers: mower

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/db"
	"github.com/rmx-lt/rmx-server-app/internal/transfer"
)

type params = map[string]any

// simMower is a running devsim behind the API.
type simMower struct {
	*testApp
	name string
	set  func(name, value string)
}

func newSimMower(t *testing.T, app *testApp, sets ...string) *simMower {
	t.Helper()
	a := *app // the same server, but failures go to this test
	a.t = t
	name, set := startDevsimSwitches(t, &a, sets...)
	return &simMower{testApp: &a, name: name, set: set}
}

// waitFor waits up to 45 s: an update that is rolled back needs two restarts.
func (m *simMower) waitFor(what string, cond func() bool) {
	m.t.Helper()
	for deadline := time.Now().Add(45 * time.Second); !cond(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			m.t.Fatalf("%s: not in time: %s", m.name, what)
		}
	}
}

// start sends a command and returns it when it is accepted or over.
func (m *simMower) start(cmd string, p params) api.Command {
	m.t.Helper()
	status, c, body := m.sendCommand(m.name, params{"cmd": cmd, "params": p, "expires_in": 60})
	if status != 202 {
		m.t.Fatalf("%s: %d %s", cmd, status, body)
	}
	m.waitFor(cmd+": an ack", func() bool { c = m.command(m.name, c.ID); return c.State != api.CommandSent })
	return c
}

func (m *simMower) finish(c api.Command) api.Command {
	m.t.Helper()
	m.waitFor(c.Cmd+": the final ack", func() bool {
		c = m.command(m.name, c.ID)
		return c.State != api.CommandSent && c.State != api.CommandAccepted
	})
	return c
}

func (m *simMower) done(cmd string, p params) map[string]any {
	m.t.Helper()
	return m.isDone(m.finish(m.start(cmd, p)))
}

func (m *simMower) isDone(c api.Command) map[string]any {
	m.t.Helper()
	if c.State != api.CommandDone {
		b, _ := json.Marshal(c)
		m.t.Fatalf("%s is not done: %s", c.Cmd, b)
	}
	var result map[string]any
	_ = json.Unmarshal(c.Result, &result)
	return result
}

func (m *simMower) fails(cmd string, p params, code string) api.Command {
	m.t.Helper()
	return m.hasFailed(m.finish(m.start(cmd, p)), code)
}

func (m *simMower) hasFailed(c api.Command, code string) api.Command {
	m.t.Helper()
	if c.State != api.CommandFailed || c.Error == nil || *c.Error != code || c.Message == nil || *c.Message == "" {
		b, _ := json.Marshal(c)
		m.t.Fatalf("%s did not fail with %s and a message: %s", c.Cmd, code, b)
	}
	return c
}

type simState struct {
	Boot     int
	Mode     string
	Control  *string
	Paused   *string
	Firmware string
}

func (m *simMower) state() (s simState) {
	_ = json.Unmarshal(m.device(m.name).State, &s)
	return s
}

func (m *simMower) waitMode(mode string) {
	m.t.Helper()
	m.waitFor("mode "+mode, func() bool { return m.state().Mode == mode })
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// image is a file with the header of an ESP-IDF image that names its version.
func image(version string, size int) []byte {
	b := bytes.Repeat([]byte{0x5A}, size)
	b[0] = 0xE9
	binary.LittleEndian.PutUint32(b[0x20:], 0xABCD5432)
	copy(b[0x30:], append([]byte(version), 0))
	return b
}

const originLat, originLon = 54.687157, 25.279652

func at(north float64) [2]float64 { return [2]float64{originLat + north/111320, originLon} }

// commandsApp is a server with firmware images, two paths and caster settings.
func commandsApp(t *testing.T) (app *testApp, path []byte) {
	fw := filepath.Join(t.TempDir(), "autopilot")
	if err := os.Mkdir(fw, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"2.0.0.bin": image("2.0.0", 9000), "big.bin": image("3.0.0", 12<<20)} {
		if err := os.WriteFile(filepath.Join(fw, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pool := newDatabase(t)
	path, _ = json.Marshal(params{"path": "p-1", "segments": []any{params{"type": "transit", "points": [][2]float64{at(0), at(0.3)}}}})
	if err := transfer.StorePath(context.Background(), pool, "p-1", path); err != nil {
		t.Fatal(err)
	}
	return startAppOptions(t, pool, appOptions{firmwareDir: filepath.Dir(fw), env: map[string]string{
		"NTRIP_HOST": "caster.example", "NTRIP_MOUNTPOINT": "MOUNT", "NTRIP_USER": "rover", "NTRIP_PASSWORD": "caster-secret-for-the-test"}}), path
}

func TestEveryCommandFromTheAPIToTheSimulator(t *testing.T) {
	t.Parallel()
	app, path := commandsApp(t)

	t.Run("answers", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		socket := m.ws()

		// The condition and the constants.
		if s := m.done("status", nil); s["reset"] != "power_on" || s["log_level"] != "warning" {
			t.Errorf("status %v", s)
		}
		if r := m.done("tasks", nil); len(r["tasks"].([]any)) == 0 {
			t.Errorf("tasks %v", r)
		}
		if r := m.done("memory", nil); r["internal"] == nil || r["psram"] == nil || r["nvs"] == nil {
			t.Errorf("memory %v", r)
		}
		if r := m.done("network", nil); r["lte"] == nil || r["server"].(map[string]any)["up"] != true {
			t.Errorf("network %v", r)
		}
		eq(t, m.done("geometry", nil)["cut_width"].(float64), 0.22)
		eq(t, m.done("log_level", params{"level": "info", "seconds": 60})["seconds"].(float64), 60)
		eq(t, m.done("status", nil)["log_level"].(string), "info")
		eq(t, m.done("speed_limit", params{"limits": params{"edge": 0.25}})["edge"].(float64), 0.25)

		// The commands of the server itself.
		m.waitFor("ntrip_set", func() bool { return m.hasDone("ntrip_set") })
		socket.send("w", api.RequestMonitorWatch{Device: m.name, Metrics: []string{"battery.v"}, Rate: 10})
		watching := socket.await("w").V.(api.RpcOk).Data.V.(api.MonitorWatching)
		for {
			if s, ok := socket.next().V.(api.MsgMonitorSamples); ok && s.Session == watching.Session {
				break
			}
		}
		socket.send("u", api.RequestMonitorUnwatch{Device: m.name, Session: watching.Session})
		if isError(socket.await("u")) {
			t.Error("unwatch failed")
		}

		// Driving by hand.
		m.done("manual_start", nil)
		m.waitMode("manual")
		stop := make(chan struct{})
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				select {
				case <-stop:
					return
				case <-time.After(100 * time.Millisecond):
					socket.send("d", api.RequestDrive{Device: m.name})
				}
			}
		}()
		time.Sleep(500 * time.Millisecond)
		m.done("blade", params{"on": true, "rpm": 1000})
		m.done("blade", params{"on": false})
		close(stop)
		<-stopped
		m.done("manual_stop", nil)
		m.waitMode("idle")
		m.done("record_start", params{"session": "r-1", "spacing": 0.1})
		m.waitMode("recording")
		if n := m.done("record_stop", nil)["index"]; n == nil {
			t.Error("record_stop without index")
		}
		m.done("stop", nil)
		m.waitMode("idle")

		// Paths.
		follow := m.start("follow", params{"points": [][2]float64{at(0.6)}, "type": "transit"})
		eq(t, follow.State, api.CommandAccepted)
		m.done("pause", nil)
		m.waitFor("paused", func() bool { p := m.state().Paused; return p != nil && *p == "command" })
		m.done("resume", nil)
		m.isDone(m.finish(follow))
		m.waitMode("idle")
		if r := m.done("path_start", params{"path": "p-1", "size": len(path), "sha256": sha(path)}); r["points"] != 2.0 {
			t.Errorf("path_start %v", r)
		}

		// A fault, a restart and an update.
		m.set("fault", "motor_stall")
		m.waitMode("fault")
		m.set("fault", "none")
		m.done("clear_fault", nil)
		m.waitMode("idle")
		boot := m.state().Boot
		m.done("restart", nil)
		m.waitFor("the restart", func() bool { return m.state().Boot == boot+1 })
		eq(t, m.done("status", nil)["reset"].(string), "restart")
		if r := m.done("ota", params{"version": "2.0.0", "size": 9000}); r["version"] != "2.0.0" || r["previous"] != "0.0.0-sim" {
			t.Errorf("ota %v", r)
		}

		// Nothing of §8 is forgotten: these are the commands of the user that work through the server.
		for _, cmd := range []string{"stop", "manual_start", "manual_stop", "blade", "speed_limit", "follow", "record_start", "record_stop", "path_start",
			"pause", "resume", "clear_fault", "ota", "restart", "geometry", "status", "tasks", "memory", "network", "log_level"} {
			if !m.hasDone(cmd) {
				t.Errorf("%s was never done", cmd)
			}
		}
	})

	t.Run("wrong mode", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		for _, cmd := range []string{"manual_stop", "record_stop", "pause", "resume", "clear_fault"} {
			m.fails(cmd, nil, "wrong_mode")
		}
		m.fails("blade", params{"on": true, "rpm": 1000}, "wrong_mode")
		m.done("manual_start", nil)
		for cmd, p := range map[string]params{"manual_start": nil, "restart": nil, "ota": {"version": "2.0.0"},
			"path_start": {"path": "p-1", "size": len(path), "sha256": sha(path)}} {
			m.fails(cmd, p, "wrong_mode")
		}
		m.fails("blade", params{"on": true, "rpm": 1000}, "failed") // no setpoints arrive
		m.done("stop", nil)
		m.fails("record_start", params{"session": "r-1", "spacing": 1000}, "bad_request") // the mower has narrower limits than the contract

		// A fault ends a running command with its code, and stays while its cause is there.
		follow := m.start("follow", params{"points": [][2]float64{at(50)}})
		m.set("fault", "motor_stall")
		m.hasFailed(m.finish(follow), "motor_stall")
		m.fails("clear_fault", nil, "motor_stall")
		m.fails("follow", params{"points": [][2]float64{at(1)}}, "wrong_mode")
		m.fails("record_start", params{"session": "r-2"}, "wrong_mode")
		m.done("status", nil)
	})

	t.Run("the direct link in control", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		m.set("direct-link", "on")
		for cmd, p := range map[string]params{"manual_start": nil, "manual_stop": nil, "blade": {"on": false}, "follow": {"points": [][2]float64{at(1)}},
			"record_start": {"session": "r-1"}, "record_stop": nil, "path_start": {"path": "p-1", "size": len(path), "sha256": sha(path)},
			"pause": nil, "resume": nil, "ota": {"version": "2.0.0"}, "restart": nil} {
			m.fails(cmd, p, "not_in_control")
		}
		for cmd, p := range map[string]params{"geometry": nil, "status": nil, "tasks": nil, "memory": nil, "network": nil,
			"log_level": {"level": "error"}, "speed_limit": {"limits": params{"max": nil}}} {
			m.done(cmd, p)
		}
		m.done("stop", nil)
		m.done("manual_start", nil)
	})

	t.Run("paths that fail", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		m.fails("path_start", params{"path": "nobody", "size": 10, "sha256": sha(nil)}, "download_failed")
		m.fails("path_start", params{"path": "p-1", "size": len(path), "sha256": sha(nil)}, "bad_path")
		follow := m.start("follow", params{"points": [][2]float64{at(50)}})
		m.done("stop", nil)
		m.hasFailed(m.finish(follow), "cancelled")
		m.start("follow", params{"points": [][2]float64{at(50)}})
		m.done("pause", nil)
		m.set("fix", "rtk_float")
		m.fails("resume", nil, "no_fix")
		m.done("stop", nil)
		m.fails("follow", params{"points": [][2]float64{at(1)}}, "no_fix")
		m.fails("path_start", params{"path": "p-1", "size": len(path), "sha256": sha(path)}, "no_fix")
	})

	t.Run("updates that fail", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		m.fails("ota", params{"version": "0.0.0-sim"}, "same_version")
		m.fails("ota", params{"version": "9.9.9"}, "download_failed")
		m.fails("ota", params{"version": "2.0.0", "size": 1}, "bad_size")
		m.fails("ota", params{"version": "2.0.1", "file": "2.0.0.bin"}, "bad_image")
		m.set("signal", "-110")
		m.fails("ota", params{"version": "2.0.0"}, "low_signal")
		m.set("signal", "-71")

		// While an update runs, only stop and the commands that read the condition work.
		update := m.start("ota", params{"version": "3.0.0", "file": "big.bin"})
		eq(t, update.State, api.CommandAccepted)
		m.done("status", nil)
		for cmd, p := range map[string]params{"manual_start": nil, "geometry": nil, "log_level": {"level": "info"}} {
			m.fails(cmd, p, "busy")
		}
		m.done("stop", nil)
		m.hasFailed(m.finish(update), "cancelled")

		m.set("ota-rollback", "on")
		m.fails("ota", params{"version": "2.0.0"}, "rolled_back")
	})

	// A firmware from before these commands says unknown_cmd, and the user reads why.
	t.Run("an older firmware", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		m.set("old-firmware", "on")
		for _, cmd := range []string{"geometry", "status", "tasks", "memory", "network", "log_level"} {
			var p params
			if cmd == "log_level" {
				p = params{"level": "info"}
			}
			c := m.fails(cmd, p, "unknown_cmd")
			if !strings.Contains(*c.Message, "firmware of the mower does not know the command "+cmd) {
				t.Errorf("%s: %s", cmd, *c.Message)
			}
		}
		m.done("manual_start", nil)
		m.done("stop", nil)
	})

	// The server refuses these itself: nothing reaches the mower.
	t.Run("refused by the API", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		for _, c := range []params{
			{"cmd": "cert", "params": params{"part": 1, "parts": 1, "data": "x"}},
			{"cmd": "ntrip_set"}, {"cmd": "ntrip_clear"}, {"cmd": "monitor_start"}, {"cmd": "monitor_stop"}, {"cmd": "dance"},
			{"cmd": "status", "params": params{"x": 1}},
			{"cmd": "blade", "params": params{"on": true}},
			{"cmd": "blade", "params": params{"on": true, "rpm": 3001}},
			{"cmd": "follow", "params": params{"points": []any{}}},
			{"cmd": "speed_limit", "params": params{"limits": params{"max": -1}}},
			{"cmd": "record_start", "params": params{"session": "a b"}},
			{"cmd": "path_start", "params": params{"path": "p-1"}},
			{"cmd": "ota"},
			{"cmd": "log_level", "params": params{"level": "loud"}},
			{"cmd": "log_level", "params": params{"level": "info", "seconds": 3601}},
			{"cmd": "stop", "expires_in": 0},
		} {
			if status, _, body := m.sendCommand(m.name, c); status != 400 {
				t.Errorf("%v: %d %s", c, status, body)
			}
		}
		for _, c := range m.commands() {
			if c.Cmd != "ntrip_set" && c.Cmd != "geometry" { // the server's own
				t.Errorf("%s was sent", c.Cmd)
			}
		}
	})
}

// Without caster settings, the server takes them away from a mower that has them.
func TestRemovedCasterSettingsAreCleared(t *testing.T) {
	t.Parallel()
	app, _ := commandsApp(t)
	m := newSimMower(t, app)
	m.waitFor("ntrip_set", func() bool { return m.hasDone("ntrip_set") })
	m.waitFor("the corrections", func() bool {
		return m.done("network", nil)["ntrip"].(map[string]any)["up"] == true
	})
	app.shutdown()
	// The server closed its pool.
	pool, err := db.Connect(context.Background(), app.pool.Config().ConnString(), 5)
	if err != nil {
		t.Fatal(err)
	}
	app2 := startAppOptions(t, pool, appOptions{sameDatabase: true, env: map[string]string{"MQTT_TOPIC_PREFIX": app.prefix}})
	m2 := &simMower{testApp: app2, name: m.name, set: m.set}
	m2.waitFor("ntrip_clear", func() bool { return m2.hasDone("ntrip_clear") })
	if up := m2.done("network", nil)["ntrip"].(map[string]any)["up"]; up != false {
		t.Errorf("the corrections still run")
	}
}

func (m *simMower) commands() []api.Command {
	m.t.Helper()
	status, _, body := m.req(m.http, "GET", "/api/devices/"+m.name+"/commands?limit=1000", nil)
	eq(m.t, status, 200)
	return decode[api.CommandList](m.t, body).Commands
}

func (m *simMower) hasDone(cmd string) bool {
	return slices.ContainsFunc(m.commands(), func(c api.Command) bool { return c.Cmd == cmd && c.State == api.CommandDone })
}
