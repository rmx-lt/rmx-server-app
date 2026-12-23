package mower

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// Commands and acks (wiki Mower-Protocol §5). Only the server publishes
// commands. A command gets an id, is published on cmd, and is sent
// again with the same id when no ack comes within 5 s, up to 3 times; after
// that the outcome is unknown. A new boot value of the mower fails every open
// command of it, except an update, which restarts the mower itself. The mower answers with one final ack, and first with
// "accepted" when the command is long-running.

const (
	// AckTimeout is how long the server waits for an ack before it sends again (§5).
	AckTimeout = 5 * time.Second
	// MaxResends is how often a command is sent again (§5).
	MaxResends = 3
	// updateWait is how long an update may take to report after a restart of the
	// mower. Without a limit, an update that the restart ended stays open for ever.
	updateWait = 10 * time.Minute
	// maxExpiresIn is the longest expires_in the API takes, in seconds.
	maxExpiresIn = 3600
	// tickInterval is how often the open commands and the monitor streams are looked at.
	tickInterval = 250 * time.Millisecond
	// orderWait is how long a command waits for the one before it to go out.
	orderWait = 300 * time.Millisecond
)

// errUnknownCmd is the mower's answer when its firmware is older than the command (§2).
const errUnknownCmd = "unknown_cmd"

// Error codes the server itself puts on a command; the mower's are in §5.
const (
	errMowerRestarted = "mower_restarted"
	errNoAck          = "no_ack"
	errServerRestart  = "server_restarted"
	errStopped        = "stopped"
)

// storeTimeout is how long the entry of a stop may wait for the database.
const storeTimeout = 10 * time.Second

// stoppedMessage is the answer to a start that a stop overtook.
const stoppedMessage = "a stop came after this command, so it was not sent"

// Publisher is the part of *mqtt.Client the service publishes with.
type Publisher interface {
	// Publish sends with QoS 1.
	Publish(ctx context.Context, device core.DeviceID, suffix string, payload []byte) error
	// PublishFast sends with QoS 0.
	PublishFast(ctx context.Context, device core.DeviceID, suffix string, payload []byte) error
	// Connected reports whether messages go out now.
	Connected() bool
}

// ---- Acks -----------------------------------------------------------------------------

// Ack is a parsed ack (§5).
type Ack struct {
	ID      string
	Cmd     string
	State   string // "accepted", "done" or "failed"
	Result  json.RawMessage
	Error   string
	Message string
}

// Final reports whether the ack ends the command.
func (a Ack) Final() bool { return a.State != "accepted" }

// ParseAck checks an ack: an id, and a state of accepted, done or failed.
// Other fields are kept as they are or ignored (§2).
func ParseAck(payload []byte) (Ack, error) {
	var raw struct {
		ID      string          `json:"id"`
		Cmd     string          `json:"cmd"`
		State   string          `json:"state"`
		Result  json.RawMessage `json:"result"`
		Error   *string         `json:"error"`
		Message *string         `json:"message"`
	}
	if err := decodeObject(payload, &raw); err != nil {
		return Ack{}, err
	}
	if !core.ValidID(raw.ID) {
		return Ack{}, errors.New("id is missing or not valid")
	}
	switch raw.State {
	case "accepted", "done", "failed":
	default:
		return Ack{}, fmt.Errorf("state %q is not accepted, done or failed", truncate(raw.State, 20))
	}
	a := Ack{ID: raw.ID, Cmd: raw.Cmd, State: raw.State}
	if r := bytes.TrimSpace(raw.Result); len(r) > 0 && string(r) != "null" {
		if r[0] != '{' {
			return Ack{}, errors.New("result is not an object")
		}
		a.Result = json.RawMessage(r)
	}
	if raw.Error != nil {
		a.Error = *raw.Error
	}
	if raw.Message != nil {
		a.Message = *raw.Message
	}
	return a, nil
}

// ---- The life of one command: pure transitions ---------------------------------------

func strp(s string) *string { return &s }

// isOpen reports whether a command still waits for its outcome.
func isOpen(c api.Command) bool {
	return c.State == api.CommandSent || c.State == api.CommandAccepted
}

// applyAck moves a command by an ack. It reports whether anything changed.
// A final ack is never overwritten, with one exception: a command the server
// failed because the mower restarted may still get its own final ack, because
// the id is kept across a restart (an update ends that way, §6).
func applyAck(c api.Command, a Ack, now time.Time) (api.Command, bool) {
	revivable := c.State == api.CommandFailed && c.Error != nil && *c.Error == errMowerRestarted
	switch c.State {
	case api.CommandSent, api.CommandAccepted, api.CommandUnknown:
	case api.CommandFailed:
		if !revivable {
			return c, false
		}
	default:
		return c, false
	}
	if a.State == "accepted" {
		if c.State == api.CommandAccepted || revivable {
			return c, false
		}
		c.State = api.CommandAccepted
		c.UpdatedAt = now
		c.Error, c.Message = nil, nil
		if a.Result != nil {
			c.Result = a.Result
		}
		return c, true
	}
	c.UpdatedAt, c.FinishedAt = now, &now
	if a.Result != nil {
		c.Result = a.Result
	}
	c.Error, c.Message = nil, nil
	if a.State == "done" {
		c.State = api.CommandDone
		return c, true
	}
	c.State = api.CommandFailed
	code := a.Error
	if code == "" {
		code = "failed"
	}
	c.Error = &code
	if code == errUnknownCmd {
		c.Message = strp("The firmware of the mower does not know the command " + c.Cmd + ". A newer firmware can bring it")
	} else if a.Message != "" {
		c.Message = strp(a.Message)
	}
	return c, true
}

// markLost ends a command that got no ack after the last resend.
func markLost(c api.Command, now time.Time) (api.Command, bool) {
	if !isOpen(c) {
		return c, false
	}
	c.State, c.UpdatedAt, c.FinishedAt = api.CommandUnknown, now, &now
	c.Error = strp(errNoAck)
	c.Message = strp("No ack after the last resend; read the mower's state to see whether it ran")
	return c, true
}

// markMowerRestarted fails a command whose mower started again (§5).
func markMowerRestarted(c api.Command, now time.Time) (api.Command, bool) {
	if !isOpen(c) {
		return c, false
	}
	c.State, c.UpdatedAt, c.FinishedAt = api.CommandFailed, now, &now
	c.Error = strp(errMowerRestarted)
	c.Message = strp("The mower restarted; the command is gone")
	return c, true
}

// markServerRestarted closes a command the server lost track of when it stopped.
func markServerRestarted(c api.Command, now time.Time) (api.Command, bool) {
	if !isOpen(c) {
		return c, false
	}
	c.State, c.UpdatedAt, c.FinishedAt = api.CommandUnknown, now, &now
	c.Error = strp(errServerRestart)
	c.Message = strp("The server restarted while the command was open; read the mower's state to see whether it ran")
	return c, true
}

// markStopped closes a command that did not go out, because a stop came after it.
func markStopped(c api.Command, now time.Time) (api.Command, bool) {
	if !isOpen(c) {
		return c, false
	}
	c.State, c.UpdatedAt, c.FinishedAt = api.CommandFailed, now, &now
	c.Error, c.Message = strp(errStopped), strp(stoppedMessage)
	return c, true
}

// ---- The ledger: where commands are kept ----------------------------------------------

// ledger keeps the commands (the commands table). update reads a command,
// applies fn and stores the result if fn reports a change; it returns the
// stored command and whether it changed.
type ledger interface {
	insert(ctx context.Context, c api.Command) error
	update(ctx context.Context, id string, fn func(api.Command) (api.Command, bool)) (api.Command, bool, error)
	// openIDs lists the ids of the open commands of a device; device "" is every device.
	openIDs(ctx context.Context, device core.DeviceID) ([]string, error)
}

// ---- The open commands ------------------------------------------------------------------

// pending is a command the server still waits for: the exact bytes to send
// again, and what to do with the outcome.
type pending struct {
	id      string
	device  core.DeviceID
	cmd     string
	payload []byte
	// sends is how often it has been published; nextAt when to look at it again.
	sends  int
	nextAt time.Time
	// accepted stops the resends: the mower has it.
	accepted bool
	// failAt is when an update is given up after a restart of the mower; zero before one.
	failAt time.Time
	// persist: the command is in the ledger. Monitor keep-alives are not.
	persist bool
	// arrival is that of the request for it (core.Arrive).
	arrival int64
	// storing: a stop that went out before its entry is in the ledger. later are
	// the changes since, for the entry. Both under commands.mu.
	storing bool
	later   []change
	// hook is told about every ack that changes the command, and with a
	// synthetic ack ("failed" and a server error code) when the command is lost.
	hook func(a Ack)
	// take makes who sent the command the driver (changeDriver).
	take func(command string)
}

// change is a step of a command, false when it does not apply.
type change = func(api.Command) (api.Command, bool)

// outgoing is a command to send.
type outgoing struct {
	device core.DeviceID
	cmd    string
	// params are stored and shown; secret ones go on the wire only.
	params map[string]json.RawMessage
	secret map[string]json.RawMessage
	// expiresIn is seconds from now; 0 for none.
	expiresIn int
	by        *string
	persist   bool
	hook      func(a Ack)
	take      func(command string)
}

func newID(prefix string) string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic("mower: no random numbers: " + err.Error())
	}
	return prefix + hex.EncodeToString(b)
}

// wire builds the command message (§5): id, cmd, expires_at, then the parameters.
func (o outgoing) wire(id string, now time.Time) ([]byte, error) {
	m := map[string]json.RawMessage{}
	for k, v := range o.params {
		m[k] = v
	}
	for k, v := range o.secret {
		m[k] = v
	}
	m["id"], _ = json.Marshal(id)
	m["cmd"], _ = json.Marshal(o.cmd)
	if o.expiresIn > 0 {
		m["expires_at"], _ = json.Marshal(now.Add(time.Duration(o.expiresIn) * time.Second).Unix())
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxPayloadBytes {
		return nil, apperr.BadRequest("the command is %d bytes; a message is at most %d", len(b), MaxPayloadBytes)
	}
	return b, nil
}

func (o outgoing) storedParams() json.RawMessage {
	b, err := json.Marshal(o.params)
	if err != nil || len(o.params) == 0 {
		return json.RawMessage(`{}`)
	}
	return b
}

// dispatch creates a command, keeps it, and starts sending it. The first
// publish happens in the background; the resends follow from tick.
func (s *Service) dispatch(ctx context.Context, o outgoing) (api.Command, error) {
	if s.pub == nil {
		return api.Command{}, apperr.Internal(errors.New("commands are not connected to MQTT"))
	}
	p, cmd, err := s.prepare(ctx, o)
	if err != nil {
		return api.Command{}, err
	}
	if o.persist {
		if s.overtaken(p) {
			return api.Command{}, apperr.Conflict(stoppedMessage)
		}
		if err := s.cmds.ledger.insert(ctx, cmd); err != nil {
			return api.Command{}, apperr.DB(err)
		}
	}
	s.start(p)
	if o.persist {
		s.send(api.MsgCommand{Command: cmd})
	}
	return cmd, nil
}

// dispatchStop sends a stop at once. The database comes after it: it decides
// the answer and the entry, and not whether the mower stops. The func brings
// the entry up to date, for after the answer.
func (s *Service) dispatchStop(ctx context.Context, o outgoing) (api.Command, func(), error) {
	if s.pub == nil {
		return api.Command{}, nil, apperr.Internal(errors.New("commands are not connected to MQTT"))
	}
	p, cmd, err := s.prepare(ctx, o)
	if err != nil {
		return api.Command{}, nil, err
	}
	p.storing = true
	s.start(p)

	// The person can close the page now: the entry is still made.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	row, err := getDevice(ctx, s.pool, o.device)
	switch {
	case errors.Is(err, errNoDevice):
		s.forget(p)
		return api.Command{}, nil, apperr.NotFound("device not found")
	case err == nil:
		if err := checkAllowed(row, o.cmd); err != nil {
			s.forget(p)
			return api.Command{}, nil, err
		}
		err = s.cmds.ledger.insert(ctx, cmd)
	}
	if err != nil {
		slog.Error("a stop was sent, but it cannot be stored", "device", string(o.device), "cmd", o.cmd, "id", p.id, "error", err)
		return api.Command{}, nil, apperr.DB(err)
	}
	s.send(api.MsgCommand{Command: cmd})
	return cmd, func() { s.storeLater(p) }, nil
}

// storeLater brings the entry of a stop up to date with what happened before it was there.
func (s *Service) storeLater(p *pending) {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	for {
		s.cmds.mu.Lock()
		later := p.later
		p.later = nil
		p.storing = len(later) > 0
		s.cmds.mu.Unlock()
		if len(later) == 0 {
			return
		}
		for _, fn := range later {
			c, changed, err := s.cmds.ledger.update(ctx, p.id, fn)
			if err != nil {
				slog.Error("storing the outcome of a stop failed", "id", p.id, "error", err)
			} else if changed {
				s.send(api.MsgCommand{Command: c})
			}
		}
	}
}

// update changes the entry of a command, now or as soon as it is there.
func (s *Service) update(ctx context.Context, p *pending, fn change) (api.Command, bool, error) {
	s.cmds.mu.Lock()
	if p.storing {
		p.later = append(p.later, fn)
		s.cmds.mu.Unlock()
		return api.Command{}, false, nil
	}
	s.cmds.mu.Unlock()
	return s.cmds.ledger.update(ctx, p.id, fn)
}

// forget ends the wait for a command.
func (s *Service) forget(p *pending) {
	s.cmds.mu.Lock()
	defer s.cmds.mu.Unlock()
	delete(s.cmds.open, p.id)
}

// prepare makes a command: what to send, and its entry in the ledger.
func (s *Service) prepare(ctx context.Context, o outgoing) (*pending, api.Command, error) {
	now := s.now()
	id := newID("c-")
	payload, err := o.wire(id, now)
	if err != nil {
		return nil, api.Command{}, err
	}
	return &pending{
			id: id, device: o.device, cmd: o.cmd, payload: payload, arrival: core.Arrival(core.Arrive(ctx)),
			sends: 1, nextAt: now.Add(AckTimeout), persist: o.persist, hook: o.hook, take: o.take,
		}, api.Command{
			ID: id, Device: string(o.device), Cmd: o.cmd, Params: o.storedParams(),
			State: api.CommandSent, Attempts: 1, RequestedBy: o.by, CreatedAt: now, UpdatedAt: now,
		}, nil
}

// start sends a command in the background, after the ones before it. Only a
// stop does not wait for them.
func (s *Service) start(p *pending) {
	s.cmds.mu.Lock()
	for _, q := range s.cmds.open {
		if q.device == p.device && outdates(p.cmd, q.cmd) {
			q.sends = 1 + MaxResends
		}
	}
	s.cmds.open[p.id] = p
	before, sent := s.cmds.last[p.device], make(chan struct{})
	s.cmds.last[p.device] = sent
	s.cmds.mu.Unlock()
	go func() {
		defer close(sent)
		if before != nil && !isStop(p.cmd) {
			select {
			case <-before:
			case <-time.After(orderWait):
			}
		}
		if !s.transmit(p) {
			s.refuse(p)
		}
	}()
}

// refuse fails a command that a stop overtook before it went out.
func (s *Service) refuse(p *pending) {
	s.forget(p)
	ctx, now := s.runCtx(), s.now()
	c, changed, err := s.update(ctx, p, func(c api.Command) (api.Command, bool) { return markStopped(c, now) })
	switch {
	case err != nil && ctx.Err() == nil:
		slog.Error("storing a refused command failed", "id", p.id, "error", err)
	case changed:
		s.send(api.MsgCommand{Command: c})
	}
	if p.hook != nil {
		p.hook(Ack{ID: p.id, Cmd: p.cmd, State: "failed", Error: errStopped, Message: stoppedMessage})
	}
}

// isStop reports whether cmd ends the driving.
func isStop(cmd string) bool { return cmd == "stop" || cmd == "manual_stop" }

// overtaken reports whether p starts something and a stop came after it.
func (s *Service) overtaken(p *pending) bool {
	return outdates("stop", p.cmd) && s.drv.stoppedAfter(p.device, p.arrival)
}

// outdates reports whether a new command makes sending an older one again
// wrong: a repeated manual_start or blade must not start what the user has
// stopped since.
func outdates(cmd, older string) bool {
	switch older {
	case "blade":
		return cmd == "blade" || isStop(cmd)
	case "manual_start", "follow", "record_start", "path_start", "resume":
		return isStop(cmd)
	}
	return false
}

// transmit publishes a pending command once (QoS 1). A failure is logged and
// counts as a send: the resend follows after the ack timeout. It returns false
// for a start that a stop overtook: that one does not go out.
func (s *Service) transmit(p *pending) bool {
	if outdates("stop", p.cmd) || isStop(p.cmd) {
		defer s.drv.lockWire(p.device, isStop(p.cmd))()
		if s.overtaken(p) {
			return false
		}
	}
	ctx, cancel := context.WithTimeout(s.runCtx(), 15*time.Second)
	defer cancel()
	if err := s.pub.Publish(ctx, p.device, CommandTopic, p.payload); err != nil && ctx.Err() == nil {
		slog.Warn("publishing a command failed", "device", string(p.device), "cmd", p.cmd, "id", p.id, "error", err)
	}
	return true
}

// ---- Resend, outcome unknown ----------------------------------------------------------

// tick looks at the open commands: one with no ack after 5 s is sent again
// with the same id, up to 3 times; after the last resend and another 5 s its
// outcome is unknown. It also runs the monitor keep-alives, the
// crash report downloads and the next tries of the NTRIP settings.
func (s *Service) tick(ctx context.Context, now time.Time) {
	var resend, lost, restarted []*pending
	s.cmds.mu.Lock()
	for id, p := range s.cmds.open {
		if !p.failAt.IsZero() && now.After(p.failAt) {
			delete(s.cmds.open, id)
			restarted = append(restarted, p)
			continue
		}
		if p.accepted || now.Before(p.nextAt) {
			continue
		}
		if p.sends < 1+MaxResends {
			p.sends++
			p.nextAt = now.Add(AckTimeout)
			resend = append(resend, p)
		} else {
			delete(s.cmds.open, id)
			lost = append(lost, p)
		}
	}
	s.cmds.mu.Unlock()

	for _, p := range resend {
		slog.Debug("sending a command again", "device", string(p.device), "id", p.id, "attempt", p.sends)
		// Store the attempt before sending: an ack that comes back first would
		// close the command, and the attempt would then not be counted.
		if p.persist {
			if c, changed, err := s.update(ctx, p, func(c api.Command) (api.Command, bool) {
				if !isOpen(c) {
					return c, false
				}
				c.Attempts, c.UpdatedAt = p.sends, now
				return c, true
			}); err == nil && changed {
				s.send(api.MsgCommand{Command: c})
			} else if err != nil && ctx.Err() == nil {
				slog.Error("storing a resend failed", "id", p.id, "error", err)
			}
		}
		go s.transmit(p)
	}
	for _, p := range lost {
		slog.Warn("a command got no ack", "device", string(p.device), "cmd", p.cmd, "id", p.id)
		s.finishLost(ctx, p, now)
	}
	for _, p := range restarted {
		s.failRestarted(ctx, p.id, now)
	}
	s.monitorTick(ctx, now)
	s.crashTick(ctx, now)
	s.ntripTick(ctx, now)
}

func (s *Service) finishLost(ctx context.Context, p *pending, now time.Time) {
	if p.persist {
		c, changed, err := s.update(ctx, p, func(c api.Command) (api.Command, bool) { return markLost(c, now) })
		switch {
		case err != nil && ctx.Err() == nil:
			slog.Error("storing a lost command failed", "id", p.id, "error", err)
		case changed:
			s.send(api.MsgCommand{Command: c})
		}
	}
	if p.hook != nil {
		p.hook(Ack{ID: p.id, Cmd: p.cmd, State: "failed", Error: errNoAck, Message: "no ack"})
	}
}

// ---- Acks arriving ------------------------------------------------------------------------

// ackArrived looks at an ack at once: ingestAck can still wait behind messages
// that wait for the database.
func (s *Service) ackArrived(device core.DeviceID, payload []byte) {
	if a, err := ParseAck(payload); err == nil {
		s.changeDriver(device, a)
	}
}

// changeDriver gives the setpoints to who sent the command, once, when the mower did it.
func (s *Service) changeDriver(device core.DeviceID, a Ack) {
	s.cmds.mu.Lock()
	defer s.cmds.mu.Unlock()
	if p := s.cmds.open[a.ID]; p != nil && p.device == device && p.take != nil && a.State == "done" {
		p.take(a.ID)
		p.take = nil
	}
}

func (s *Service) ingestAck(ctx context.Context, device core.DeviceID, payload []byte) error {
	a, err := ParseAck(payload)
	if err != nil {
		return bad(err)
	}
	now := s.now()
	s.changeDriver(device, a)

	var p *pending
	s.cmds.mu.Lock()
	if q, ok := s.cmds.open[a.ID]; ok && q.device == device {
		p = q
		if a.Final() {
			delete(s.cmds.open, a.ID)
		} else {
			q.accepted = true
		}
	}
	s.cmds.mu.Unlock()

	changed := p != nil
	if p == nil || p.persist {
		// A persisted command, or one no longer open here (a late ack after
		// "unknown", or after a restart of the server).
		fn := func(c api.Command) (api.Command, bool) {
			if c.Device != string(device) {
				return c, false
			}
			return applyAck(c, a, now)
		}
		var c api.Command
		var ok bool
		var err error
		if p != nil {
			c, ok, err = s.update(ctx, p, fn)
		} else {
			c, ok, err = s.cmds.ledger.update(ctx, a.ID, fn)
		}
		if err != nil {
			return err
		}
		if ok {
			s.send(api.MsgCommand{Command: c})
		}
		changed = changed || ok
	}
	if !changed {
		slog.Debug("ignoring an ack for a command that is not open", "device", string(device), "id", a.ID)
		return nil
	}
	if p != nil && p.hook != nil {
		p.hook(a)
	}
	return nil
}

// mowerRestarted fails every open command of a mower whose boot value changed
// (§5). An update stays open: its final ack comes after the restart (§6).
func (s *Service) mowerRestarted(ctx context.Context, device core.DeviceID) {
	now := s.now()
	var gone []*pending
	updates := map[string]bool{}
	s.cmds.mu.Lock()
	for id, p := range s.cmds.open {
		switch {
		case p.device != device:
		case p.cmd == "ota":
			p.accepted, p.failAt = true, now.Add(updateWait) // it had it: no resends
			updates[id] = true
		default:
			delete(s.cmds.open, id)
			gone = append(gone, p)
			if p.storing {
				p.later = append(p.later, func(c api.Command) (api.Command, bool) { return markMowerRestarted(c, now) })
			}
		}
	}
	s.cmds.mu.Unlock()

	ids, err := s.cmds.ledger.openIDs(ctx, device)
	if err != nil {
		slog.Error("listing the open commands failed", "device", string(device), "error", err)
	}
	for _, id := range ids {
		if !updates[id] {
			s.failRestarted(ctx, id, now)
		}
	}
	for _, p := range gone {
		if p.hook != nil {
			p.hook(Ack{ID: p.id, Cmd: p.cmd, State: "failed", Error: errMowerRestarted, Message: "the mower restarted"})
		}
	}
}

func (s *Service) failRestarted(ctx context.Context, id string, now time.Time) {
	c, changed, err := s.cmds.ledger.update(ctx, id, func(c api.Command) (api.Command, bool) { return markMowerRestarted(c, now) })
	switch {
	case err != nil:
		slog.Error("failing an open command failed", "id", id, "error", err)
	case changed:
		s.send(api.MsgCommand{Command: c})
	}
}

// recoverOpen runs when the server starts: the commands that were open when it
// stopped are not waited for any more, and their outcome is unknown.
func (s *Service) recoverOpen(ctx context.Context) {
	now := s.now()
	ids, err := s.cmds.ledger.openIDs(ctx, "")
	if err != nil {
		slog.Error("listing the open commands failed", "error", err)
		return
	}
	for _, id := range ids {
		if _, _, err := s.cmds.ledger.update(ctx, id, func(c api.Command) (api.Command, bool) { return markServerRestarted(c, now) }); err != nil {
			slog.Error("closing an open command failed", "id", id, "error", err)
		}
	}
}

// ---- What a user may send --------------------------------------------------------------

// A parameter of a command: its name, its kind, and whether it is required.
type param struct {
	name     string
	kind     pkind
	required bool
}

type pkind int

const (
	pString   pkind = iota // 1 to 64 characters of [A-Za-z0-9._+-] (a version)
	pFile                  // a file name: 1 to 128 of [A-Za-z0-9._-], not a path
	pID                    // an id (§4)
	pBool                  //
	pPositive              // a number above 0 (a spacing in m)
	pCount                 // a whole number from 0 up to 2^32 - 1 (bytes, a point number)
	pSHA256                // 64 lower-case hex characters
	pPoints                // 1 to 100 points [lat, lon]
	pType                  // a segment type (§11)
	pRPM                   // a number from 0 to maxRPM (§7.1)
	pLimits                // speed limits (§8): one or more of limitNames, each a number of 0 or above or null
	pLogLevel              // a log level (§19.2)
	pSeconds               // a whole number from 1 to maxLogSeconds (§19.2)
)

// commandSpecs lists the commands a user may send (§8) and their
// parameters. Left out: monitor_start and monitor_stop (the monitor sends
// them), ntrip_set and ntrip_clear (the server sends them when its settings
// change), and cert (only over the direct link, §5.1).
var commandSpecs = map[string][]param{
	"stop":         nil,
	"manual_start": nil,
	"manual_stop":  nil,
	// rpm is required with on: true (ParseCommandParams).
	"blade": {{"on", pBool, true}, {"rpm", pRPM, false}},
	"follow": {
		{"points", pPoints, true}, {"reverse", pBool, false}, {"type", pType, false},
	},
	"speed_limit":  {{"limits", pLimits, true}},
	"record_start": {{"session", pID, true}, {"spacing", pPositive, false}},
	"record_stop":  nil,
	"path_start": {
		{"path", pID, true}, {"size", pCount, true}, {"sha256", pSHA256, true}, {"from_point", pCount, false},
	},
	"pause":       nil,
	"resume":      nil,
	"clear_fault": nil,
	"ota": {
		{"version", pString, true}, {"file", pFile, false}, {"size", pCount, false},
	},
	"restart":  nil,
	"geometry": nil,
	// The condition of the mower (§8.1).
	"status":    nil,
	"tasks":     nil,
	"memory":    nil,
	"network":   nil,
	"log_level": {{"level", pLogLevel, true}, {"seconds", pSeconds, false}},
}

var (
	versionRE = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	fileRE    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	sha256RE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// segmentTypes are the path segment types (§11); limitNames the speed limits (§7.1); logLevels the log levels (§19.2).
var (
	segmentTypes = []string{"transit", "edge", "fill"}
	limitNames   = []string{"max", "transit", "edge", "fill", "manual"}
	logLevels    = []string{"error", "warning", "info", "debug"}
)

const (
	// maxPoints is how many points a follow command takes (§8).
	maxPoints = 100
	// maxRPM is the highest blade speed (§8).
	maxRPM = 3000
	// maxLogSeconds is how long a log level can hold (§19.2).
	maxLogSeconds = 3600
)

// ParseCommandParams checks the parameters of a command a user asked for and
// returns them as they go on the wire. Unknown parameters are refused: the
// server sends only what the contract defines.
func ParseCommandParams(cmd string, raw *json.RawMessage) (map[string]json.RawMessage, error) {
	spec, ok := commandSpecs[cmd]
	if !ok {
		switch cmd {
		case "monitor_start", "monitor_stop":
			return nil, apperr.BadRequest("%s is sent by the monitor: use the monitor_watch request on the WebSocket", cmd)
		case "ntrip_set", "ntrip_clear":
			return nil, apperr.BadRequest("%s is sent by the server when its NTRIP settings change", cmd)
		case "cert":
			return nil, apperr.BadRequest("cert works only over the Wi-Fi of the mower: the app sends it there")
		}
		return nil, apperr.BadRequest("%q is not a command", truncate(cmd, 40))
	}
	given := map[string]json.RawMessage{}
	if raw != nil {
		b := bytes.TrimSpace(*raw)
		if len(b) > 0 && string(b) != "null" {
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.UseNumber()
			if err := dec.Decode(&given); err != nil || given == nil {
				return nil, apperr.BadRequest("params must be an object")
			}
		}
	}
	out := map[string]json.RawMessage{}
	for _, p := range spec {
		v, present := given[p.name]
		if present && string(bytes.TrimSpace(v)) == "null" {
			present = false
		}
		delete(given, p.name)
		if !present {
			if p.required {
				return nil, apperr.BadRequest("%s needs the parameter %s", cmd, p.name)
			}
			continue
		}
		clean, err := checkParam(p, v)
		if err != nil {
			return nil, apperr.BadRequest("%s: parameter %s %v", cmd, p.name, err)
		}
		out[p.name] = clean
	}
	for name := range given {
		return nil, apperr.BadRequest("%s has no parameter %s", cmd, name)
	}
	if cmd == "blade" && string(out["on"]) == "true" && out["rpm"] == nil {
		return nil, apperr.BadRequest("blade needs the parameter rpm to switch on")
	}
	return out, nil
}

func checkParam(p param, v json.RawMessage) (json.RawMessage, error) {
	v = bytes.TrimSpace(v)
	switch p.kind {
	case pString, pFile, pID, pSHA256:
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, errors.New("must be a string")
		}
		ok := false
		switch p.kind {
		case pString:
			ok = versionRE.MatchString(s)
		case pFile:
			ok = fileRE.MatchString(s) && s != "." && s != ".."
		case pID:
			ok = core.ValidID(s)
		case pSHA256:
			ok = sha256RE.MatchString(s)
		}
		if !ok {
			return nil, errors.New("is not valid")
		}
	case pBool:
		if string(v) != "true" && string(v) != "false" {
			return nil, errors.New("must be true or false")
		}
	case pPositive:
		f, err := strconv.ParseFloat(string(v), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || !numberLiteral(v) {
			return nil, errors.New("must be a number above 0")
		}
	case pRPM:
		f, err := strconv.ParseFloat(string(v), 64)
		if err != nil || math.IsNaN(f) || f < 0 || f > maxRPM || !numberLiteral(v) {
			return nil, fmt.Errorf("must be a number from 0 to %d", maxRPM)
		}
	case pCount:
		n, err := strconv.ParseUint(string(v), 10, 32)
		if err != nil || !numberLiteral(v) {
			return nil, errors.New("must be a whole number from 0 to 4294967295")
		}
		_ = n
	case pType:
		var t string
		if err := json.Unmarshal(v, &t); err != nil || !slices.Contains(segmentTypes, t) {
			return nil, fmt.Errorf("must be one of %s", strings.Join(segmentTypes, ", "))
		}
	case pLogLevel:
		var l string
		if err := json.Unmarshal(v, &l); err != nil || !slices.Contains(logLevels, l) {
			return nil, fmt.Errorf("must be one of %s", strings.Join(logLevels, ", "))
		}
	case pSeconds:
		if n, err := strconv.ParseUint(string(v), 10, 32); err != nil || n < 1 || n > maxLogSeconds {
			return nil, fmt.Errorf("must be a whole number from 1 to %d", maxLogSeconds)
		}
	case pLimits:
		var m map[string]json.RawMessage
		if err := json.Unmarshal(v, &m); err != nil || len(m) == 0 {
			return nil, errors.New("must be an object with one or more limits")
		}
		for name, lv := range m {
			lv = bytes.TrimSpace(lv)
			if !slices.Contains(limitNames, name) {
				return nil, fmt.Errorf("has no limit %q", truncate(name, 20))
			}
			if f, err := strconv.ParseFloat(string(lv), 64); string(lv) != "null" && (err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || !numberLiteral(lv)) {
				return nil, fmt.Errorf("limit %s must be a number of 0 or above, or null", name)
			}
		}
	case pPoints:
		var pts [][]float64
		if err := json.Unmarshal(v, &pts); err != nil {
			return nil, errors.New("must be an array of [lat, lon]")
		}
		if len(pts) < 1 || len(pts) > maxPoints {
			return nil, fmt.Errorf("takes 1 to %d points", maxPoints)
		}
		for _, pt := range pts {
			if len(pt) != 2 || math.Abs(pt[0]) > 90 || math.Abs(pt[1]) > 180 {
				return nil, errors.New("must be points [lat, lon] in degrees")
			}
		}
	}
	return v, nil
}

// numberLiteral reports whether v is a plain JSON number (not a string or a bool).
func numberLiteral(v json.RawMessage) bool {
	return len(v) > 0 && (v[0] == '-' || (v[0] >= '0' && v[0] <= '9'))
}

// ---- Rules before a command is sent ------------------------------------------------------

// checkAllowed applies the rules on what the server may send to a device in
// its current state: a mower whose protocol the server does not support gets
// nothing but ota (§2), and one that is offline gets nothing.
func checkAllowed(row deviceRow, cmd string) error {
	if st, err := ParseState(row.state); err == nil && cmd != "ota" && st.Protocol != "" && !ProtocolSupported(st.Protocol) {
		return apperr.Conflict("the mower reports protocol %s, which this server does not support; only ota is sent to it", st.Protocol)
	}
	if row.status != nil && *row.status == StatusOffline {
		return apperr.Conflict("the mower is offline")
	}
	return nil
}

// SendCommand sends a command a user asked for to a device. It returns at once with the command in state "sent"; the outcome follows as
// pushed MsgCommand messages and in GET /api/devices/{name}/commands.
func (s *Service) SendCommand(ctx context.Context, user core.CurrentUser, device string, req api.CommandRequest) (api.Command, error) {
	c, then, err := s.sendCommand(ctx, user, device, req)
	if then != nil {
		then()
	}
	return c, err
}

// sendCommand is SendCommand; then, if there is one, is for after the answer.
func (s *Service) sendCommand(ctx context.Context, user core.CurrentUser, device string, req api.CommandRequest) (c api.Command, then func(), err error) {
	id, ok := core.ParseDeviceID(device)
	if !ok {
		return api.Command{}, nil, apperr.NotFound("device not found")
	}
	params, err := ParseCommandParams(req.Cmd, req.Params)
	if err != nil {
		return api.Command{}, nil, err
	}
	ctx = core.Arrive(ctx)
	arrival := core.Arrival(ctx)
	if isStop(req.Cmd) {
		s.drv.stop(id, arrival) // does not wait for the database or the mower
	}
	expires := 0
	if req.ExpiresIn != nil {
		if *req.ExpiresIn < 1 || *req.ExpiresIn > maxExpiresIn {
			return api.Command{}, nil, apperr.BadRequest("expires_in must be 1 to %d seconds", maxExpiresIn)
		}
		expires = *req.ExpiresIn
	}
	by := user.Username
	o := outgoing{
		device: id, cmd: req.Cmd, params: params, expiresIn: expires,
		by: &by, persist: true,
	}
	if isStop(req.Cmd) {
		return s.dispatchStop(ctx, o)
	}
	row, err := getDevice(ctx, s.pool, id)
	if errors.Is(err, errNoDevice) {
		return api.Command{}, nil, apperr.NotFound("device not found")
	}
	if err != nil {
		return api.Command{}, nil, apperr.DB(err)
	}
	if err := checkAllowed(row, req.Cmd); err != nil {
		return api.Command{}, nil, err
	}
	// Recording that a script starts leaves the setpoints with the screen that drives.
	socket := core.SocketFrom(ctx)
	if req.Cmd == "manual_start" || (req.Cmd == "record_start" && socket != nil) {
		o.take = func(command string) { s.drv.take(id, socket, command, arrival) }
	}
	c, err = s.dispatch(ctx, o)
	return c, nil, err
}

// Commands lists a device's newest commands, newest first; only those with the name cmd, if it is set.
func (s *Service) Commands(ctx context.Context, name, cmd string, limit int) (api.CommandList, error) {
	id, ok := core.ParseDeviceID(name)
	if !ok {
		return api.CommandList{}, apperr.NotFound("device not found")
	}
	if limit == 0 {
		limit = defaultEvents
	}
	if limit < 1 || limit > maxEvents {
		return api.CommandList{}, apperr.BadRequest("limit must be 1 to %d", maxEvents)
	}
	if _, err := getDevice(ctx, s.pool, id); errors.Is(err, errNoDevice) {
		return api.CommandList{}, apperr.NotFound("device not found")
	} else if err != nil {
		return api.CommandList{}, apperr.DB(err)
	}
	cmds, err := listCommands(ctx, s.pool, id, cmd, limit)
	if err != nil {
		return api.CommandList{}, apperr.DB(err)
	}
	if cmds == nil {
		cmds = []api.Command{}
	}
	return api.CommandList{Commands: cmds}, nil
}

// Command returns one command of a device.
func (s *Service) Command(ctx context.Context, name, cmdID string) (api.Command, error) {
	id, ok := core.ParseDeviceID(name)
	if !ok || !core.ValidID(cmdID) {
		return api.Command{}, apperr.NotFound("command not found")
	}
	c, err := getCommand(ctx, s.pool, cmdID)
	if errors.Is(err, errNoCommand) || (err == nil && c.Device != string(id)) {
		return api.Command{}, apperr.NotFound("command not found")
	}
	if err != nil {
		return api.Command{}, apperr.DB(err)
	}
	return c, nil
}

// ---- The loop ----------------------------------------------------------------------------

type commander struct {
	mu   sync.Mutex
	open map[string]*pending
	// last is closed when the newest command of the device went out.
	last   map[core.DeviceID]chan struct{}
	ledger ledger
}
