package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The simulated mower (wiki Mower-Protocol §6 to §11): the state machine of §8,
// events, live driving, recording, paths and the firmware update. The
// connection is in comms.go, the motion model in motion.go. Everything runs from step(now), so tests drive it with a fake
// clock.

var faultCodes = []string{"motor_stall", "blade_stall", "internal"}

var faultMessages = map[string]string{
	"motor_stall": "A wheel does not turn",
	"blade_stall": "The blade does not turn",
	"internal":    "Internal error",
}

type faultInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type apState struct {
	Protocol   string             `json:"protocol"`
	Boot       int                `json:"boot"`
	Firmware   string             `json:"firmware"`
	Previous   *string            `json:"previous"`
	Partition  string             `json:"partition"`
	Mode       string             `json:"mode"`
	Control    *string            `json:"control"`
	Paused     *string            `json:"paused"`
	Path       *string            `json:"path"`
	Recording  *string            `json:"recording"`
	Fault      *faultInfo         `json:"fault"`
	SpeedLimit map[string]float64 `json:"speed_limit"`
	CertUntil  *int64             `json:"cert_until"`
	Time       *float64           `json:"time"`
}

const (
	driveTimeout = 400 * time.Millisecond
	driveMaxAge  = time.Second // and as much in the future
	pathBladeRPM = 2900        // on a path the firmware selects the speed (§7.1)
	maxBladeRPM  = 3000
)

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// cmdModes is the "Allowed in" column of §8; no entry means any mode.
var cmdModes = map[string][]string{
	"manual_start": {"idle"},
	"manual_stop":  {"manual"},
	"blade":        {"manual", "recording"},
	"follow":       {"idle", "manual"},
	"record_start": {"idle", "manual"},
	"record_stop":  {"recording"},
	"path_start":   {"idle"},
	"pause":        {"path"},
	"resume":       {"path"},
	"clear_fault":  {"fault"},
	"ota":          {"idle"},
	"restart":      {"idle", "fault"},
}

// oldFirmwareLacks are the commands that the switch old-firmware takes away (§2).
var oldFirmwareLacks = []string{"geometry", "status", "tasks", "memory", "network", "log_level"}

// duringUpdate are the commands that work while a firmware update runs (§6).
var duringUpdate = []string{"stop", "monitor_start", "monitor_stop", "status", "tasks", "memory", "network"}

var autopilotCmds = []string{"stop", "manual_start", "manual_stop", "blade", "speed_limit", "follow", "record_start", "record_stop",
	"path_start", "pause", "resume", "clear_fault", "monitor_start", "monitor_stop", "ota", "restart",
	"ntrip_set", "ntrip_clear", "geometry", "status", "tasks", "memory", "network", "log_level"}

type autopilot struct {
	cfg  simConfig
	sw   *switches
	sv   *store
	st   *savedState
	sink sink

	version string
	recv    *receiver
	mon     *monitor
	pathDL  *downloader
	fwDL    *downloader
	defs    []metricDef
	cat     catalogue

	// state (§7.1)
	mode      string
	control   string // server, link or "" (§17.4)
	paused    *string
	pathID    *string
	recording *string
	fault     *faultInfo
	seq       int
	lastState string

	// the connection and the server link (§4.2)
	mqttUp       bool
	serverOnline bool
	online       bool // reachable, as the last published status says
	linkSeen     bool // the server link was up since the start
	held         []heldMsg
	heldSize     int
	usage        map[string]*usage
	ntripUp      float64
	ntripDown    float64

	startedAt  time.Time
	clockSet   bool
	rawUp      bool
	lost       bool
	downSince  time.Time
	restartAt  time.Time
	bootReason string
	onlineAt   time.Time // since when it is online or offline
	logLevel   string    // §19.2
	logUntil   time.Time // when the level is warning again; zero: it holds
	logs       logBuffer
	confirm    *pendingOTA

	// live driving (§9)
	haveSeq     bool
	lastSeq     float64
	driving     bool
	lastDriveAt time.Time
	tgtV, tgtW  float64

	// the machine
	x, y, heading float64 // metres east, north of the origin; degrees clockwise from north
	speed, omega  float64 // m/s forward, rad/s left
	vl, vr        float64
	blade         bool
	bladeSet      float64 // rpm to hold while the blade is on
	bladeRPM      float64
	battery       float64 // percent
	lastStep      time.Time

	// fix and faults
	prevRTK   bool
	fixLostAt time.Time

	long *longCmd // the running long-running command
	path *pathRun
	rec  *recSession
	ota  *otaRun

	tele map[string]time.Time
}

type longCmd struct{ env cmdEnv }

type otaRun struct {
	env cmdEnv
	p   otaParams
}

func newAutopilot(cfg simConfig, sw *switches, sv *store, out sink) *autopilot {
	a := &autopilot{cfg: cfg, sw: sw, sv: sv, st: &sv.data, sink: out, battery: 92, heading: 90}
	a.version = a.st.version(cfg.version)
	a.defs = metricDefs(cfg.usagePeriod.Seconds())
	a.cat = buildCatalogue(a.defs, 1)
	a.recv = newReceiver(cfg.cmdMemory, cfg.clock, func() bool { return a.clockSet }, &sw.dropAcks)
	a.recv.publish = func(p []byte) { a.out("cmd/ack", 1, false, p) }
	a.mon = newMonitor(400, func(p []byte) { a.out("monitor", 0, false, p) }, a.monRates, a.value)
	a.pathDL = newDownloader(func(p []byte) { a.out("path/req", 1, false, p) })
	a.fwDL = newDownloader(func(p []byte) { a.out("fw/req", 1, false, p) })
	a.pathDL.timeout, a.fwDL.timeout = cfg.dlTimeout, cfg.dlTimeout
	a.fwDL.delay = func() time.Duration { return sw.downloadDelay }
	a.confirm = a.st.PendingOTA
	a.startUp(cfg.clock(), "power_on")
	return a
}

// startUp is a boot: everything volatile starts again.
func (a *autopilot) startUp(now time.Time, reason string) {
	a.startedAt, a.lastStep = now, now
	a.mode, a.control = "idle", ""
	a.paused, a.pathID, a.recording, a.fault = nil, nil, nil, nil
	a.seq, a.lastState = 0, ""
	a.clockSet, a.rawUp, a.linkSeen, a.lost, a.downSince = false, false, false, false, now
	a.held, a.heldSize = nil, 0
	a.usage = map[string]*usage{}
	a.ntripUp, a.ntripDown = 0, 0
	a.restartAt = time.Time{}
	a.haveSeq, a.driving, a.tgtV, a.tgtW = false, false, 0, 0
	a.speed, a.omega, a.vl, a.vr, a.blade, a.bladeSet, a.bladeRPM = 0, 0, 0, 0, false, 0, 0
	a.long, a.path, a.rec, a.ota = nil, nil, nil, nil
	a.fixLostAt = time.Time{}
	a.prevRTK = a.fixLevel() == 4
	a.tele = map[string]time.Time{}
	a.pathDL.cancel()
	a.fwDL.cancel()
	a.mon.endAll()
	a.recv.reset()
	a.bootReason = reason
	a.onlineAt, a.logLevel, a.logUntil = now, "warning", time.Time{}
	a.logs = logBuffer{}
	a.logf("warning", "main", "started: %s, firmware %s", reason, a.version)
	a.event("boot", map[string]any{"firmware": a.version, "reason": reason})
}

func (a *autopilot) fixLevel() int { return a.sw.fix }

func (a *autopilot) timeOrNil(now time.Time) *float64 {
	if !a.clockSet {
		return nil
	}
	t := tf(now)
	return &t
}

func (a *autopilot) event(name string, extra map[string]any) {
	m := map[string]any{"time": a.timeOrNil(a.cfg.clock()), "boot": a.st.Boot, "seq": a.seq, "event": name}
	for k, v := range extra {
		m[k] = v
	}
	a.seq++
	payload, _ := json.Marshal(m)
	a.out("event", 1, false, payload)
	slog.Info("event", "event", name, "extra", extra)
}

func (a *autopilot) beginRestart(now time.Time, reason string) {
	a.restartAt = now.Add(a.cfg.restart)
	a.bootReason = reason
	a.updateReach(now)
	slog.Info("restarting (simulated)", "reason", reason)
}

// onDrive applies a setpoint of the server (§9). One whose age is not known is
// dropped: no time in it, a time in the future, or no clock here.
func (a *autopilot) onDrive(payload []byte, now time.Time) {
	if a.mode != "manual" && a.mode != "recording" {
		return
	}
	var sp struct {
		Seq  *float64 `json:"seq"`
		Time *float64 `json:"time"`
		V    *float64 `json:"v"`
		W    *float64 `json:"w"`
	}
	if json.Unmarshal(payload, &sp) != nil || sp.Seq == nil || sp.V == nil || sp.W == nil ||
		math.IsNaN(*sp.V) || math.IsNaN(*sp.W) {
		return
	}
	if a.haveSeq && *sp.Seq <= a.lastSeq {
		return
	}
	if !a.clockSet || sp.Time == nil || math.Abs(tf(now)-*sp.Time) > driveMaxAge.Seconds() {
		return
	}
	a.haveSeq, a.lastSeq = true, *sp.Seq
	a.driving, a.lastDriveAt = true, now
	m := a.limitFor("manual")
	a.tgtV = math.Max(-m, math.Min(m, *sp.V))
	a.tgtW = math.Max(-maxTurn, math.Min(maxTurn, *sp.W))
}

// ---- commands ---------------------------------------------------------------------

// onCommand checks a command in the order of §5.1, then runs it.
func (a *autopilot) onCommand(payload []byte, now time.Time) {
	env, ok := a.recv.accept(payload)
	if !ok {
		return
	}
	slog.Info("<- cmd", "id", env.id, "cmd", env.cmd, "mode", a.mode)
	a.logf("debug", "command", "command %s in mode %s", env.cmd, a.mode)
	r := a.recv
	if !slices.Contains(autopilotCmds, env.cmd) || (a.sw.oldFirmware && slices.Contains(oldFirmwareLacks, env.cmd)) {
		r.fail(env, "unknown_cmd", "unknown command "+env.cmd)
		return
	}
	run, bad := a.prepare(env, now)
	if bad != "" {
		r.fail(env, "bad_request", bad)
		return
	}
	if code, msg := r.expiry(env); code != "" {
		r.fail(env, code, msg)
		return
	}
	if a.ota != nil && !slices.Contains(duringUpdate, env.cmd) {
		r.fail(env, "busy", "a firmware update is running")
		return
	}
	modes, restricted := cmdModes[env.cmd]
	// A command that works in any mode does not depend on who is in control.
	if a.control == "link" && restricted && env.cmd != "clear_fault" {
		r.fail(env, "not_in_control", "the direct link controls the mower")
		return
	}
	if restricted && !slices.Contains(modes, a.mode) {
		r.fail(env, "wrong_mode", env.cmd+" is not allowed in mode "+a.mode)
		return
	}
	run()
}

// prepare checks the parameters of a command and returns what runs it, or
// what is wrong with them.
func (a *autopilot) prepare(env cmdEnv, now time.Time) (run func(), bad string) {
	switch env.cmd {
	case "blade":
		return a.cmdBlade(env)
	case "speed_limit":
		return a.cmdSpeedLimit(env)
	case "follow":
		return a.cmdFollow(env)
	case "record_start":
		return a.cmdRecordStart(env)
	case "path_start":
		return a.cmdPathStart(env, now)
	case "ota":
		return a.startOTA(env, now)
	case "ntrip_set":
		return a.cmdNTRIPSet(env)
	case "log_level":
		return a.cmdLogLevel(env, now)
	}
	return func() { a.runPlain(env, now) }, ""
}

// runPlain runs a command without parameters, or a monitor command, whose
// failed ack has a result too.
func (a *autopilot) runPlain(env cmdEnv, now time.Time) {
	r := a.recv
	switch env.cmd {
	case "stop":
		a.cmdStop(env, now)
	case "manual_start":
		a.setMode("manual")
		r.done(env, nil)
	case "manual_stop":
		a.setMode("idle")
		r.done(env, nil)
	case "record_stop":
		n := a.stopRecording(now, true)
		a.setMode("manual")
		r.done(env, map[string]any{"index": n})
	case "pause":
		if a.paused == nil {
			a.pause("command", now)
		}
		r.done(env, nil)
	case "resume":
		if a.paused != nil {
			if a.fixLevel() < 4 {
				r.fail(env, "no_fix", "No fixed RTK solution")
				return
			}
			a.unpause(now)
		}
		r.done(env, nil)
	case "clear_fault":
		if cause := a.sw.fault; cause != "" {
			r.fail(env, cause, faultMessages[cause])
			return
		}
		a.fault = nil
		a.setMode("idle")
		a.event("fault_cleared", nil)
		r.done(env, nil)
	case "monitor_start":
		if code, msg := a.mon.start(env, now); code != "" {
			r.send(env, "failed", false, a.mon.result(), code, msg)
		} else {
			r.send(env, "done", true, a.mon.result(), "", "")
		}
	case "monitor_stop":
		session, _ := env.str("session")
		a.mon.stop(session)
		r.send(env, "done", true, a.mon.result(), "", "")
	case "restart":
		r.done(env, nil)
		a.beginRestart(now, "restart")
	case "ntrip_clear":
		a.setNTRIP(false)
		r.done(env, nil)
	case "geometry":
		r.done(env, geometry)
	case "status":
		r.done(env, a.condStatus(now))
	case "tasks":
		r.done(env, condTasks)
	case "memory":
		r.done(env, a.condMemory())
	case "network":
		r.done(env, a.condNetwork(now))
	}
}

func (a *autopilot) cmdBlade(env cmdEnv) (func(), string) {
	on, ok := env.boolean("on")
	if !ok {
		return nil, "blade needs on (true or false)"
	}
	rpm, ok := env.num("rpm")
	if on && (!ok || rpm < 0 || rpm > maxBladeRPM) {
		return nil, "blade on needs rpm, a number from 0 to 3000"
	}
	return func() {
		if on {
			if !a.driving {
				a.recv.fail(env, "failed", "no valid setpoints arrive")
				return
			}
			a.bladeSet = rpm
		}
		a.blade = on
		a.recv.done(env, nil)
	}, ""
}

// setMode changes the mode: the blade switches off and live driving starts
// afresh (§7.1, §9). A command that leaves idle takes control for its side
// (§17.4): the server, unless the direct link took it before the call.
func (a *autopilot) setMode(mode string) {
	a.mode = mode
	switch {
	case mode == "idle" || mode == "fault":
		a.control = ""
	case a.control == "":
		a.control = "server"
	}
	a.blade = false
	a.haveSeq, a.driving, a.tgtV, a.tgtW = false, false, 0, 0
	if mode != "path" {
		a.paused, a.pathID = nil, nil
	}
	if mode != "recording" {
		a.recording = nil
	}
}

func (a *autopilot) cmdStop(env cmdEnv, now time.Time) {
	switch {
	case a.ota != nil:
		a.fwDL.cancel()
		run := a.ota
		a.ota = nil
		a.recv.fail(run.env, "cancelled", "stopped before the restart")
	case a.path != nil:
		a.endPath("cancelled", "stopped", nil, now)
	}
	if a.rec != nil {
		a.stopRecording(now, true)
	}
	if a.mode != "fault" {
		a.setMode("idle")
	}
	a.blade, a.speed, a.omega = false, 0, 0
	a.recv.done(env, nil)
}

func (a *autopilot) cmdFollow(env cmdEnv) (func(), string) {
	pts, ok := parsePoints(env.raw["points"], 100)
	reverse, _ := env.boolean("reverse")
	typ := "transit"
	if env.has("type") {
		typ, _ = env.str("type")
	}
	switch {
	case !ok:
		return nil, "points must be 1-100 points [lat, lon]"
	case env.has("reverse") && !isBool(env.raw["reverse"]), !slices.Contains(segmentTypes, typ):
		return nil, "reverse is a boolean, type one of " + strings.Join(segmentTypes, ", ")
	}
	return func() {
		if a.fixLevel() < 4 {
			a.recv.fail(env, "no_fix", "No fixed RTK solution")
			return
		}
		a.recv.accepted(env)
		p := &pathRun{kind: "follow", env: env, returnMode: a.mode, reverse: reverse, phase: "drive", reached: -1}
		for _, pt := range pts {
			x, y := a.toLocal(pt[0], pt[1])
			p.pts = append(p.pts, pt2{x, y})
			p.bladeOn = append(p.bladeOn, typ != "transit")
			p.types = append(p.types, typ)
			p.segFirst = append(p.segFirst, false)
		}
		a.startPath(p)
	}, ""
}

func isBool(raw json.RawMessage) bool {
	var b bool
	return json.Unmarshal(raw, &b) == nil
}

func (a *autopilot) cmdPathStart(env cmdEnv, now time.Time) (func(), string) {
	path, ok1 := env.str("path")
	size, ok2 := env.num("size")
	sum, ok3 := env.str("sha256")
	from := 0.0
	okFrom := true
	if env.has("from_point") {
		from, okFrom = env.num("from_point")
	}
	if !ok1 || !validID(path) || !ok2 || size < 0 || size != math.Trunc(size) || size > maxPathBytes ||
		!ok3 || !sha256Re.MatchString(sum) || !okFrom || from < 0 || from != math.Trunc(from) {
		return nil, "path_start needs path (an id), size (bytes), sha256 (64 hex characters) and optionally from_point"
	}
	return func() {
		if a.fixLevel() < 4 {
			a.recv.fail(env, "no_fix", "No fixed RTK solution")
			return
		}
		a.recv.accepted(env)
		p := &pathRun{kind: "path", env: env, returnMode: "idle", phase: "download", reached: -1,
			pathID: path, size: int64(size), sha: sum, from: int(from)}
		a.startPath(p)
		a.pathID = &path
		a.pathDL.start(now, path+".json", nil, func(data []byte, _ [32]byte, err *dlError) { a.onPathFile(p, data, err) })
	}, ""
}

// onPathFile checks and parses the downloaded file (§11, step 3).
func (a *autopilot) onPathFile(p *pathRun, data []byte, err *dlError) {
	if a.path != p {
		return
	}
	now := a.cfg.clock()
	if err != nil {
		code, msg := downloadError(err, "bad_path")
		a.endPath(code, msg, nil, now)
		return
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != p.size || hex.EncodeToString(sum[:]) != p.sha {
		a.endPath("bad_path", "the file does not match size and sha256 of the command", nil, now)
		return
	}
	if msg := a.loadPath(p, data); msg != "" {
		a.endPath("bad_path", msg, nil, now)
		return
	}
	p.phase = "drive"
}

func (a *autopilot) loadPath(p *pathRun, data []byte) string {
	var f struct {
		Path     string `json:"path"`
		Segments []struct {
			Type   string   `json:"type"`
			Points []latlon `json:"points"`
		} `json:"segments"`
	}
	if json.Unmarshal(data, &f) != nil {
		return "the file is not a path"
	}
	if f.Path != p.pathID {
		return "the path id in the file differs from the command"
	}
	if len(f.Segments) == 0 {
		return "the path has no segments"
	}
	p.pts, p.bladeOn, p.types, p.segFirst = nil, nil, nil, nil
	for _, s := range f.Segments {
		if !slices.Contains(segmentTypes, s.Type) {
			return "a segment has no known type"
		}
		if len(s.Points) == 0 {
			return "a segment has no points"
		}
		for i, pt := range s.Points {
			if !pt.valid() {
				return "a point is not a position"
			}
			x, y := a.toLocal(pt[0], pt[1])
			p.pts = append(p.pts, pt2{x, y})
			p.bladeOn = append(p.bladeOn, s.Type != "transit" && i > 0)
			p.types = append(p.types, s.Type)
			p.segFirst = append(p.segFirst, i == 0)
		}
	}
	if p.from >= len(p.pts) {
		return "from_point is past the last point"
	}
	p.idx = p.from
	return ""
}

// latlon is a point [lat, lon] (§4): exactly two numbers.
type latlon [2]float64

func (p *latlon) UnmarshalJSON(b []byte) error {
	var v []float64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if len(v) != 2 {
		return errors.New("a point is [lat, lon]")
	}
	*p = latlon{v[0], v[1]}
	return nil
}

func (p latlon) valid() bool { return p[0] >= -90 && p[0] <= 90 && p[1] >= -180 && p[1] <= 180 }

func parsePoints(raw json.RawMessage, max int) ([]latlon, bool) {
	var pts []latlon
	if raw == nil || json.Unmarshal(raw, &pts) != nil || len(pts) < 1 || len(pts) > max {
		return nil, false
	}
	for _, p := range pts {
		if !p.valid() {
			return nil, false
		}
	}
	return pts, true
}

func (a *autopilot) cmdRecordStart(env cmdEnv) (func(), string) {
	session, ok := env.str("session")
	spacing := 0.1
	okSp := true
	if env.has("spacing") {
		spacing, okSp = env.num("spacing")
	}
	if !ok || !validID(session) || !okSp || spacing < 0.01 || spacing > 100 {
		return nil, "record_start needs session (an id) and optionally spacing (metres, 0.01-100)"
	}
	return func() {
		a.setMode("recording")
		a.recording = &session
		a.rec = &recSession{id: session, spacing: spacing, contig: false}
		a.recv.done(env, nil)
	}, ""
}

func (a *autopilot) startOTA(env cmdEnv, now time.Time) (func(), string) {
	p, bad := parseOTA(env)
	if bad != "" {
		return nil, bad
	}
	return func() {
		switch {
		case p.version == a.version:
			a.recv.fail(env, "same_version", "this version is already running")
			return
		case a.sw.signal < -105:
			a.recv.fail(env, "low_signal", "the signal is too weak to start an update")
			return
		}
		a.recv.accepted(env)
		run := &otaRun{env: env, p: p}
		a.ota = run
		a.fwDL.start(now, p.file, nil, func(data []byte, _ [32]byte, err *dlError) { a.otaDone(run, data, err) })
	}, ""
}

func (a *autopilot) otaDone(run *otaRun, data []byte, err *dlError) {
	if a.ota != run {
		return
	}
	now := a.cfg.clock()
	fail := func(code, msg string) {
		a.ota = nil
		a.recv.fail(run.env, code, msg)
	}
	if err != nil {
		code, msg := downloadError(err, "bad_image")
		fail(code, msg)
		return
	}
	if code, msg := verifyImage(run.p, data); code != "" {
		fail(code, msg)
		return
	}
	pend := &pendingOTA{ID: run.env.id, Cmd: run.env.cmd, Version: run.p.version, Previous: a.version, Rolled: a.sw.otaRollback}
	if !pend.Rolled {
		prev := a.version
		a.st.Previous, a.st.Firmware, a.st.Partition = &prev, run.p.version, flipPartition(a.st.Partition)
		a.version = run.p.version
	}
	a.st.PendingOTA = pend
	a.sv.save()
	a.confirm = pend
	a.ota = nil
	a.beginRestart(now, "restart")
}

// confirmUpdate sends the final ack of an update once the new image has
// reached the server (§6).
func (a *autopilot) confirmUpdate() {
	c := a.confirm
	if c == nil {
		return
	}
	a.confirm, a.st.PendingOTA = nil, nil
	a.sv.save()
	env := cmdEnv{id: c.ID, cmd: c.Cmd}
	if c.Rolled {
		a.recv.fail(env, "rolled_back", "the new image did not confirm; the old one runs again")
	} else {
		a.recv.done(env, map[string]any{"version": a.version, "previous": c.Previous, "partition": a.st.Partition})
	}
}

// ---- paths ------------------------------------------------------------------------

func (a *autopilot) startPath(p *pathRun) {
	a.path = p
	a.long = &longCmd{env: p.env}
	a.setMode("path")
	a.paused, a.pathID = nil, nil
	a.fixLostAt = time.Time{}
}

// endPath ends the running path: the final ack of its command is done (code
// empty) or the error, and the mode goes back to where it came from.
func (a *autopilot) endPath(code, msg string, result any, now time.Time) {
	p := a.path
	if p == nil {
		return
	}
	a.path, a.long = nil, nil
	a.pathDL.cancel()
	if code == "" {
		a.recv.done(p.env, result)
	} else {
		a.recv.fail(p.env, code, msg)
	}
	back := p.returnMode
	if a.mode == "path" {
		a.setMode(back)
	}
	a.blade, a.speed, a.omega, a.tgtV, a.tgtW = false, 0, 0, 0, 0
}

func (a *autopilot) pause(reason string, now time.Time) {
	r := reason
	a.paused = &r
	a.blade = false
	a.updatePauseDL(now)
}

func (a *autopilot) unpause(now time.Time) {
	a.paused = nil
	a.fixLostAt = time.Time{}
	a.updatePauseDL(now)
}

func (a *autopilot) updatePauseDL(now time.Time) {
	if a.path != nil && a.path.phase == "download" {
		a.pathDL.setPaused(a.paused != nil, now)
	}
}

// ---- faults -----------------------------------------------------------------------

func (a *autopilot) enterFault(code string, now time.Time) {
	if a.rec != nil {
		a.stopRecording(now, true)
	}
	switch {
	case a.path != nil:
		a.endPath(code, faultMessages[code], nil, now)
	case a.ota != nil:
		a.fwDL.cancel()
		run := a.ota
		a.ota = nil
		a.recv.fail(run.env, code, faultMessages[code])
	}
	a.setMode("fault")
	a.fault = &faultInfo{Code: code, Message: faultMessages[code]}
	a.blade, a.speed, a.omega = false, 0, 0
	a.logf("error", "motion", "fault %s: %s", code, faultMessages[code])
	a.event("fault", map[string]any{"code": code, "message": faultMessages[code]})
}

// ---- state ------------------------------------------------------------------------

func (a *autopilot) publishState(now time.Time) {
	var control *string
	if a.control != "" {
		control = &a.control
	}
	s := apState{Protocol: protocolVersion, Boot: a.st.Boot, Firmware: a.version, Previous: a.st.Previous,
		Partition: a.st.Partition, Mode: a.mode, Control: control, Paused: a.paused, Path: a.pathID, Recording: a.recording, Fault: a.fault, SpeedLimit: a.limits(), CertUntil: a.cfg.certUntil}
	key, _ := json.Marshal(s)
	if string(key) == a.lastState {
		return
	}
	a.lastState = string(key)
	s.Time = a.timeOrNil(now)
	payload, _ := json.Marshal(s)
	a.out("state", 1, true, payload)
}

func (a *autopilot) publishCatalogue() {
	a.out("metrics/index", 1, true, a.cat.index)
	for _, p := range a.cat.parts {
		a.out("metrics/"+p.name, 1, true, p.payload)
	}
}

func (a *autopilot) monRates(name string) ([]int, bool) {
	d, ok := lookupDef(a.defs, name)
	if strings.HasSuffix(d.Name, ".*") && a.value(name) == nil {
		return nil, false // a member of a family exists once it has data
	}
	return d.Rates, ok
}
