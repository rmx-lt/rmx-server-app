package mower

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// Live driving (wiki Mower-Protocol §9). The browser sends its setpoint over
// the WebSocket about 10 times per second. The server publishes each one once,
// when it arrives (QoS 0, no acks), with a counter and its own clock. It never
// repeats or keeps one: when they stop, for whatever reason, the mower stops
// the motors 0.4 s later by itself.
//
// To the mower, every browser is "the server". So the server decides which
// one drives: the socket whose manual_start (or record_start) the mower did.

const (
	// maxLag is how much later than the fastest one a setpoint may arrive. After
	// a stalled network, the old ones arrive in one burst. It is as long as the
	// mower waits (§9): a normal drive has no gap like that, or the mower stops.
	maxLag = 400 * time.Millisecond
	// lagLeak lets the fastest one be forgotten, per second: the clock of the
	// browser runs a little differently, and a network can become slower.
	lagLeak = 10 * time.Millisecond
)

// driver is who drives a mower, and the counter of its setpoints.
type driver struct {
	// socket may send setpoints; nil when nobody may.
	socket *core.Socket
	// command is the id of the command that began it. It stays when the socket
	// is gone, because the mower stays in its mode. Empty after a stop.
	command string
	seq     int64 // of this mower: it grows by one per setpoint (§9)
	// stopped is the arrival of the last stop: no start from before it counts.
	stopped int64
	// wire is held while a setpoint, a start or a stop goes to the broker, so
	// that nothing that moves the mower goes out after a stop. It has room for one.
	wire chan struct{}

	// base is the smallest difference between our clock and the browser's.
	base   time.Duration
	lastAt time.Time // of the last setpoint; zero before the first
}

type driving struct {
	mu   sync.Mutex
	devs map[core.DeviceID]*driver
}

func (d *driving) init() { d.devs = map[core.DeviceID]*driver{} }

func (d *driving) of(device core.DeviceID) *driver {
	st := d.devs[device]
	if st == nil {
		st = &driver{wire: make(chan struct{}, 1)}
		d.devs[device] = st
	}
	return st
}

// take makes socket the driver, from the command that the mower did. A stop
// that arrived after the command wins.
func (d *driving) take(device core.DeviceID, socket *core.Socket, command string, arrival int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.of(device)
	if arrival < st.stopped {
		return
	}
	st.socket, st.command, st.base, st.lastAt = socket, command, 0, time.Time{}
}

// stop ends the driving at once, before the mower knows: no more setpoints, and
// no command from before it that starts something.
func (d *driving) stop(device core.DeviceID, arrival int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.of(device)
	if arrival <= st.stopped {
		return // known already, and somebody can have started again since
	}
	st.socket, st.command, st.stopped = nil, "", arrival
}

// stoppedAfter reports whether a stop came after a request.
func (d *driving) stoppedAfter(device core.DeviceID, arrival int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return arrival < d.of(device).stopped
}

// lockWire holds the way of device to the broker until the caller calls the
// func. A stop goes on after orderWait: what holds the way is with the broker by
// then, or waits for a connection that is gone.
func (d *driving) lockWire(device core.DeviceID, stop bool) (unlock func()) {
	d.mu.Lock()
	wire := d.of(device).wire
	d.mu.Unlock()
	var enough <-chan time.Time
	if stop {
		enough = time.After(orderWait)
	}
	select {
	case wire <- struct{}{}:
		return func() { <-wire }
	case <-enough:
		return func() {}
	}
}

// release takes the setpoints away from socket; the mower stays in its mode.
func (d *driving) release(device core.DeviceID, socket *core.Socket) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st := d.of(device); st.socket == socket {
		st.socket = nil
	}
}

// command is the id of the command that began the driving; nil for none.
func (d *driving) command(device core.DeviceID) *string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c := d.of(device).command; c != "" {
		return &c
	}
	return nil
}

// Setpoint is the message on drive (§9).
type Setpoint struct {
	Seq  int64   `json:"seq"`
	Time float64 `json:"time"`
	V    float64 `json:"v"`
	W    float64 `json:"w"`
}

// setpoint is what to publish for a request of socket, or false when it is not
// the driver or the request is old.
func (d *driving) setpoint(device core.DeviceID, socket *core.Socket, req api.RequestDrive, now time.Time) (Setpoint, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.devs[device]
	if st == nil || st.socket == nil || st.socket != socket || socket.Ended() || st.late(req.At, now) {
		return Setpoint{}, false
	}
	st.seq++
	return Setpoint{Seq: st.seq, Time: float64(now.UnixMilli()) / 1000, V: req.V, W: req.W}, true
}

// late reports whether a setpoint that the browser made at `at` (ms on its own
// clock) needed much longer than the fastest one.
func (st *driver) late(at float64, now time.Time) bool {
	diff := time.Duration(now.UnixMicro())*time.Microsecond - time.Duration(at*float64(time.Millisecond))
	if st.lastAt.IsZero() {
		st.base = diff
	} else {
		st.base += time.Duration(now.Sub(st.lastAt).Seconds() * float64(lagLeak))
	}
	st.base = min(st.base, diff)
	st.lastAt = now
	return diff-st.base > maxLag
}

// Drive publishes the browser's setpoint. One from a socket that does not
// drive, and one that comes late, is dropped without an error: both are normal
// for a moment after somebody else stopped the mower, or after a stalled network.
func (s *Service) Drive(ctx context.Context, req api.RequestDrive) error {
	device, ok := core.ParseDeviceID(req.Device)
	if !ok {
		return apperr.NotFound("device not found")
	}
	if !finite(req.V) || !finite(req.W) || !finite(req.At) || math.Abs(req.At) > 1e12 {
		return apperr.BadRequest("v, w and at must be finite numbers")
	}
	if s.pub == nil {
		return apperr.Internal(errors.New("driving is not connected to MQTT"))
	}
	socket := core.SocketFrom(ctx)
	defer s.drv.lockWire(device, false)()
	sp, ok := s.drv.setpoint(device, socket, req, s.now())
	if !ok {
		return nil
	}
	body, err := json.Marshal(sp)
	if err != nil {
		return apperr.Internal(err)
	}
	if err := s.pub.PublishFast(ctx, device, DriveTopic, body); err != nil {
		// The mower stops now. It must not move again by itself when the broker is back.
		s.drv.release(device, socket)
		return apperr.Conflict("the server has no connection to the mower")
	}
	return nil
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// Link says whether a command can reach the mower now, and who drives it.
func (s *Service) Link(ctx context.Context, name string) (api.MowerLink, error) {
	device, ok := core.ParseDeviceID(name)
	if !ok {
		return api.MowerLink{}, apperr.NotFound("device not found")
	}
	row, err := getDevice(ctx, s.pool, device)
	if errors.Is(err, errNoDevice) {
		return api.MowerLink{}, apperr.NotFound("device not found")
	}
	if err != nil {
		return api.MowerLink{}, apperr.DB(err)
	}
	online := row.status != nil && *row.status == StatusOnline
	return api.MowerLink{Reachable: online && s.pub != nil && s.pub.Connected(), Driver: s.drv.command(device)}, nil
}
