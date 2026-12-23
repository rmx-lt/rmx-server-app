// Package mower is the server's view of the mowers (wiki Mower-Protocol and
// wiki Server-App, "Mower ingest"): the devices it learns from the topics
// under mower/<name>/, their state and metric catalogue, the telemetry as time
// series by metric name, the events, and the API and WebSocket that show it.
//
// The server holds no formulas or hardware constants here: it stores and
// shows what the mower sends. The only things it knows about a mower are the
// keys of wiki Mower-Protocol §16.4 (Keys in catalogue.go).
package mower

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/chunk"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/db"
	"github.com/rmx-lt/rmx-server-app/internal/mqtt"
)

// Limits of the history and events queries.
const (
	defaultHistoryPoints = 2000
	maxHistoryPoints     = 10000
	defaultHistoryWindow = time.Hour
	defaultEvents        = 100
	maxEvents            = 1000
)

// Pusher sends a message to every open WebSocket (ws.Server).
type Pusher interface {
	Push(api.ServerMessage)
}

// Service ingests what the mowers publish, answers questions about it, and
// sends the mowers their commands.
type Service struct {
	pool *db.Pool
	push Pusher
	// now is the clock; tests replace it.
	now func() time.Time

	// pub publishes commands and setpoints; set by Connect.
	pub Publisher
	// cmds holds the commands waiting for an ack, mon the monitor streams,
	// drv the live-driving setpoints, ntrip the caster settings (all in memory;
	// the commands themselves are in the database).
	cmds  commander
	mon   monitors
	drv   driving
	ntrip *ntripSync
	// certDir holds the certificates of the direct links (cert.go).
	certDir string
	// enroll gives mowers their certificates (enroll.go).
	enroll enrolling
	// logs limits what a mower can store, crash fetches the reports (logs.go, crash.go).
	logs  logLimits
	crash crashes
	// geometry holds the open questions for it (geometry.go).
	geometry questions
	// base is the context of Run, for work that outlives a request.
	base atomic.Pointer[context.Context]
}

// New returns the service. pool may be nil in tests that never reach the
// database; push may be nil (nothing is pushed).
func New(pool *db.Pool, push Pusher) *Service {
	s := &Service{pool: pool, push: push, now: func() time.Time { return time.Now().UTC() }}
	s.cmds.open = map[string]*pending{}
	s.cmds.last = map[core.DeviceID]chan struct{}{}
	if pool != nil {
		s.cmds.ledger = dbLedger{pool}
	}
	s.mon.init()
	s.drv.init()
	s.enroll.init()
	s.logs.init()
	s.crash.fetches = map[core.DeviceID]*fetch{}
	if pool != nil {
		s.crash.store = dbReports{pool}
	}
	return s
}

// Connect gives the service the connection it publishes commands on. Call it
// before Run.
func (s *Service) Connect(pub Publisher) { s.pub = pub }

// Run sends again the commands that get no ack, keeps the monitor streams
// alive, fetches crash reports, renews the revocation list, deletes old log
// lines, and returns when ctx ends. Commands that were open when the server
// last stopped are closed with an unknown outcome first.
func (s *Service) Run(ctx context.Context) {
	s.base.Store(&ctx)
	s.recoverOpen(ctx)
	s.maintainEnroll(ctx)
	s.maintainLogs(ctx)
	tick := time.NewTicker(tickInterval)
	defer tick.Stop()
	maintain := time.NewTicker(maintainEvery)
	defer maintain.Stop()
	for {
		select {
		case <-tick.C:
			s.tick(ctx, s.now())
		case <-maintain.C:
			s.maintainEnroll(ctx)
			s.maintainLogs(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// runCtx is the context of Run, or a background one when Run has not started.
func (s *Service) runCtx() context.Context {
	if c := s.base.Load(); c != nil {
		return *c
	}
	return context.Background()
}

// send pushes a message to every open WebSocket.
func (s *Service) send(msg any) {
	if s.push == nil {
		return
	}
	switch m := msg.(type) {
	case api.MsgDeviceChanged, api.MsgMowerState, api.MsgMowerEvent, api.MsgTelemetry, api.MsgCommand, api.MsgMonitor, api.MsgMonitorSamples:
		s.push.Push(api.ServerMessage{V: m})
	}
}

func (s *Service) changed(device core.DeviceID, change string) {
	s.send(api.MsgDeviceChanged{Device: string(device), Change: change})
}

// ---- Ingest -------------------------------------------------------------------------------

// HandleMessage handles one message on a topic of Register. suffix is the topic
// below the device ("metrics/battery").
// A message that does not follow the contract is logged and dropped: nothing a
// device sends may stop the server or damage what it holds.
func (s *Service) HandleMessage(ctx context.Context, device core.DeviceID, suffix string, payload []byte) {
	if len(payload) == 0 {
		return // an emptied retained topic
	}
	log := slog.With("device", string(device), "topic", suffix)
	limit := MaxPayloadBytes
	if suffix == "crash/chunk" {
		limit = chunk.HeaderSize + chunk.Bytes
	}
	if len(payload) > limit {
		log.Warn("dropping a message over the size limit", "bytes", len(payload))
		return
	}
	var err error
	switch suffix {
	case "status":
		err = s.ingestStatus(ctx, device, payload)
	case "state":
		err = s.ingestState(ctx, device, payload)
	case "telemetry":
		err = s.ingestTelemetry(ctx, device, payload)
	case "event":
		err = s.ingestEvent(ctx, device, payload)
	case "cmd/ack":
		err = s.ingestAck(ctx, device, payload)
	case "monitor":
		err = s.ingestSamples(device, payload)
	case "log":
		err = s.ingestLog(ctx, device, payload)
	case "crash/info":
		err = s.ingestCrashInfo(ctx, device, payload)
	case "crash/chunk":
		err = s.ingestCrashChunk(device, payload)
	case "crash/res":
		err = s.ingestCrashError(device, payload)
	default:
		part, _ := strings.CutPrefix(suffix, "metrics/")
		if !ValidPartName(part) {
			err = bad(errors.New("not a catalogue part name"))
			break
		}
		err = s.ingestCatalogue(ctx, device, part, payload)
	}
	var badMsg badMessage
	switch {
	case err == nil:
	case errors.As(err, &badMsg):
		log.Warn("dropping a message that does not follow the contract", "reason", badMsg.Error())
	case ctx.Err() == nil:
		log.Error("storing a message failed", "error", err)
	}
}

// badMessage is a message that does not follow the contract.
type badMessage struct{ error }

func (b badMessage) Unwrap() error { return b.error }

func bad(err error) error { return badMessage{err} }

func (s *Service) ingestStatus(ctx context.Context, device core.DeviceID, payload []byte) error {
	status, err := ParseStatus(payload)
	if err != nil {
		return bad(err)
	}
	now := s.now()
	err = db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		if err := touchDevice(ctx, tx, device, now); err != nil {
			return err
		}
		return setStatus(ctx, tx, device, status, now)
	})
	if err == nil {
		if status == StatusOnline && !mqtt.Retained(ctx) {
			s.noteOnline(ctx, device)
		}
		s.changed(device, "status")
	}
	return err
}

func (s *Service) ingestState(ctx context.Context, device core.DeviceID, payload []byte) error {
	st, err := ParseState(payload)
	if err != nil {
		return bad(err)
	}
	now := s.now()
	var restarted bool
	err = db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		if err := touchDevice(ctx, tx, device, now); err != nil {
			return err
		}
		if st.Boot != nil {
			var err error
			if restarted, err = noteBoot(ctx, tx, device, *st.Boot, now); err != nil {
				return err
			}
		}
		return saveState(ctx, tx, device, payload, now)
	})
	if err == nil {
		if restarted {
			s.mowerRestarted(ctx, device)
			s.changed(device, "boot")
		}
		s.changed(device, "state")
		s.send(api.MsgMowerState{Device: string(device), State: json.RawMessage(payload)})
		s.syncNTRIP(ctx, device, st)
		s.syncGeometry(ctx, device, st)
		if st.CertUntil != nil {
			s.noteCertUntil(ctx, device, *st.CertUntil)
		}
	}
	return err
}

func (s *Service) ingestTelemetry(ctx context.Context, device core.DeviceID, payload []byte) error {
	t, err := ParseTelemetry(payload)
	if err != nil {
		return bad(err)
	}
	if t.Skipped > 0 {
		slog.Warn("telemetry values left out: not a number, bool or null, or an invalid name",
			"device", string(device), "count", t.Skipped)
	}
	now := s.now()
	at := StoredTime(t.Time, now)
	var restarted bool
	err = db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		if err := touchDevice(ctx, tx, device, now); err != nil {
			return err
		}
		var err error
		if restarted, err = noteBoot(ctx, tx, device, t.Boot, now); err != nil {
			return err
		}
		return saveTelemetry(ctx, tx, device, t.Boot, at, t.Readings)
	})
	if err != nil {
		return err
	}
	if restarted {
		s.mowerRestarted(ctx, device)
		s.changed(device, "boot")
	}
	values := make([]api.MetricValue, len(t.Readings))
	for i, r := range t.Readings {
		values[i] = api.MetricValue{Metric: r.Metric, Value: r.Value}
	}
	s.send(api.MsgTelemetry{Device: string(device), Time: at, Boot: t.Boot, Values: values})
	return nil
}

func (s *Service) ingestEvent(ctx context.Context, device core.DeviceID, payload []byte) error {
	e, err := ParseEvent(payload)
	if err != nil {
		return bad(err)
	}
	now := s.now()
	at := StoredTime(e.Time, now)
	var fresh, restarted bool
	err = db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		if err := touchDevice(ctx, tx, device, now); err != nil {
			return err
		}
		var err error
		if restarted, err = noteBoot(ctx, tx, device, e.Boot, now); err != nil {
			return err
		}
		fresh, err = saveEvent(ctx, tx, device, e, at, now)
		return err
	})
	if err != nil {
		return err
	}
	if restarted {
		s.mowerRestarted(ctx, device)
		s.changed(device, "boot")
	}
	if fresh {
		s.changed(device, "event")
		s.send(api.MsgMowerEvent{Device: string(device), Event: api.DeviceEvent{
			Boot: e.Boot, Seq: e.Seq, Time: at, Event: e.Name, Data: e.Data, ReceivedAt: now,
		}})
	} else {
		slog.Debug("dropping an event already seen", "device", string(device), "boot", e.Boot, "seq", e.Seq)
	}
	return nil
}

func (s *Service) ingestCatalogue(ctx context.Context, device core.DeviceID, part string, payload []byte) error {
	var revision int64
	if part == IndexPart {
		idx, err := ParseIndex(payload)
		if err != nil {
			return bad(err)
		}
		revision = idx.Revision
	} else {
		p, err := ParsePart(payload)
		if err != nil {
			return bad(err)
		}
		revision = p.Revision
		if len(p.Skipped) > 0 {
			slog.Warn("catalogue entries left out", "device", string(device), "part", part, "reasons", p.Skipped)
		}
	}
	now := s.now()
	var changed bool
	err := db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		if err := touchDevice(ctx, tx, device, now); err != nil {
			return err
		}
		if err := savePart(ctx, tx, device, part, revision, payload, now); err != nil {
			return err
		}
		stored, err := loadParts(ctx, tx, device)
		if err != nil {
			return err
		}
		cat, ok := assembleStored(stored)
		if !ok {
			return nil
		}
		changed, err = saveCatalogue(ctx, tx, device, cat, now)
		return err
	})
	if err == nil && changed {
		s.changed(device, "catalogue")
	}
	return err
}

// assembleStored builds the catalogue the stored messages of a mower
// describe, if they are complete (see Assemble).
func assembleStored(stored map[string][]byte) (api.Catalogue, bool) {
	idx, parts, ok := parseStored(stored)
	if !ok {
		return api.Catalogue{}, false
	}
	cat, missing := Assemble(idx, parts)
	return cat, len(missing) == 0
}

// parseStored reads the index and the parts it lists from stored messages.
// Messages are checked before they are stored, so one that no longer parses
// counts as absent.
func parseStored(stored map[string][]byte) (Index, map[string]Part, bool) {
	raw, ok := stored[IndexPart]
	if !ok {
		return Index{}, nil, false
	}
	idx, err := ParseIndex(raw)
	if err != nil {
		return Index{}, nil, false
	}
	parts := map[string]Part{}
	for _, name := range idx.Parts {
		if doc, ok := stored[name]; ok {
			if p, err := ParsePart(doc); err == nil {
				parts[name] = p
			}
		}
	}
	return idx, parts, true
}

// ---- Queries --------------------------------------------------------------------------------

// Devices lists every device the server has heard from.
func (s *Service) Devices(ctx context.Context) (api.DeviceList, error) {
	rows, err := listDevices(ctx, s.pool)
	if err != nil {
		return api.DeviceList{}, apperr.DB(err)
	}
	out := api.DeviceList{Devices: make([]api.DeviceSummary, 0, len(rows))}
	for _, r := range rows {
		sum := api.DeviceSummary{Name: r.name, FirstSeen: r.firstSeen, LastSeen: r.lastSeen, Status: r.status}
		if st, err := ParseState(r.state); err == nil && st.Mode != "" {
			sum.Mode = &st.Mode
		}
		out.Devices = append(out.Devices, sum)
	}
	return out, nil
}

// Device returns everything the server knows about one device except the metric history and the events.
func (s *Service) Device(ctx context.Context, name string) (api.DeviceDetail, error) {
	id, ok := core.ParseDeviceID(name)
	if !ok {
		return api.DeviceDetail{}, apperr.NotFound("device not found")
	}
	row, err := getDevice(ctx, s.pool, id)
	if errors.Is(err, errNoDevice) {
		return api.DeviceDetail{}, apperr.NotFound("device not found")
	}
	if err != nil {
		return api.DeviceDetail{}, apperr.DB(err)
	}
	cat, err := loadCatalogue(ctx, s.pool, id)
	if err != nil {
		return api.DeviceDetail{}, apperr.DB(err)
	}
	keys := ResolveKeys(cat)
	if err := s.pending(ctx, id, &cat); err != nil {
		return api.DeviceDetail{}, apperr.DB(err)
	}
	latest, err := listLatest(ctx, s.pool, id)
	if err != nil {
		return api.DeviceDetail{}, apperr.DB(err)
	}
	d := api.DeviceDetail{
		Name: row.name, FirstSeen: row.firstSeen, LastSeen: row.lastSeen,
		Status: row.status, Boot: row.boot, BootSeenAt: row.bootSeenAt,
		State: json.RawMessage(row.state), StateReceivedAt: row.receivedAt,
		Catalogue: cat, Keys: keys, Latest: latest,
	}
	if st, err := ParseState(row.state); err == nil && st.Protocol != "" {
		ok := ProtocolSupported(st.Protocol)
		d.ProtocolSupported = &ok
	}
	if d.Latest == nil {
		d.Latest = []api.LatestValue{}
	}
	return d, nil
}

// pending fills in a newer revision the index announces and the parts of it still missing.
func (s *Service) pending(ctx context.Context, id core.DeviceID, cat *api.Catalogue) error {
	stored, err := loadParts(ctx, s.pool, id)
	if err != nil {
		return err
	}
	idx, parts, ok := parseStored(stored)
	if !ok || (cat.Revision != nil && *cat.Revision == idx.Revision) {
		return nil
	}
	_, missing := Assemble(idx, parts)
	if len(missing) == 0 {
		return nil // complete: saveCatalogue has it, or is about to
	}
	rev := idx.Revision
	cat.PendingRevision, cat.MissingParts = &rev, missing
	return nil
}

// History returns the stored values of one metric. A counter is returned as
// its rate (per second) unless the request says otherwise (wiki
// Mower-Protocol §16.3).
func (s *Service) History(ctx context.Context, req api.RequestMetricHistory) (api.MetricHistory, error) {
	id, ok := core.ParseDeviceID(req.Device)
	if !ok {
		return api.MetricHistory{}, apperr.NotFound("device not found")
	}
	if !ValidMetricName(req.Metric) {
		return api.MetricHistory{}, apperr.BadRequest("metric is not a valid metric name")
	}
	to := s.now()
	if req.To != nil {
		to = *req.To
	}
	from := to.Add(-defaultHistoryWindow)
	if req.From != nil {
		from = *req.From
	}
	if from.After(to) {
		return api.MetricHistory{}, apperr.BadRequest("from must not be after to")
	}
	limit := defaultHistoryPoints
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 || limit > maxHistoryPoints {
		return api.MetricHistory{}, apperr.BadRequest("limit must be 1 to %d", maxHistoryPoints)
	}
	if _, err := getDevice(ctx, s.pool, id); errors.Is(err, errNoDevice) {
		return api.MetricHistory{}, apperr.NotFound("device not found")
	} else if err != nil {
		return api.MetricHistory{}, apperr.DB(err)
	}
	kind := ""
	cat, err := loadCatalogue(ctx, s.pool, id)
	if err != nil {
		return api.MetricHistory{}, apperr.DB(err)
	}
	if m, ok := FindMetric(cat, req.Metric); ok {
		kind = m.Kind
	}
	rate := kind == "counter"
	if req.Rate != nil {
		rate = *req.Rate
	}
	samples, truncated, err := history(ctx, s.pool, id, req.Metric, from, to, limit)
	if err != nil {
		return api.MetricHistory{}, apperr.DB(err)
	}
	if rate {
		samples = CounterRates(samples)
	}
	out := api.MetricHistory{
		Device: req.Device, Metric: req.Metric, MetricKind: kind, Rate: rate,
		Points: make([]api.MetricPoint, len(samples)), Truncated: truncated,
	}
	for i, p := range samples {
		out.Points[i] = api.MetricPoint{Time: p.Time, Boot: p.Boot, Value: p.Value}
	}
	return out, nil
}

// FindMetric looks a metric name up in a catalogue: an exact name, or a
// member of a family ("usage.mqtt.up.*" covers "usage.mqtt.up.cmd/ack").
func FindMetric(cat api.Catalogue, name string) (api.CatalogueMetric, bool) {
	for _, p := range cat.Parts {
		for _, m := range p.Metrics {
			if m.Name == name {
				return m, true
			}
		}
	}
	for _, p := range cat.Parts {
		for _, m := range p.Metrics {
			if prefix, ok := strings.CutSuffix(m.Name, "*"); ok && strings.HasSuffix(prefix, ".") {
				if rest, ok := strings.CutPrefix(name, prefix); ok && rest != "" && !strings.Contains(rest, ".") {
					return m, true
				}
			}
		}
	}
	return api.CatalogueMetric{}, false
}

// Events lists a device's newest events, newest first.
func (s *Service) Events(ctx context.Context, name string, limit int) (api.DeviceEventList, error) {
	id, ok := core.ParseDeviceID(name)
	if !ok {
		return api.DeviceEventList{}, apperr.NotFound("device not found")
	}
	if limit == 0 {
		limit = defaultEvents
	}
	if limit < 1 || limit > maxEvents {
		return api.DeviceEventList{}, apperr.BadRequest("limit must be 1 to %d", maxEvents)
	}
	if _, err := getDevice(ctx, s.pool, id); errors.Is(err, errNoDevice) {
		return api.DeviceEventList{}, apperr.NotFound("device not found")
	} else if err != nil {
		return api.DeviceEventList{}, apperr.DB(err)
	}
	events, err := listEvents(ctx, s.pool, id, limit)
	if err != nil {
		return api.DeviceEventList{}, apperr.DB(err)
	}
	if events == nil {
		events = []api.DeviceEvent{}
	}
	return api.DeviceEventList{Events: events}, nil
}

// FirmwareInUse lists the firmware versions that a mower runs or updates to:
// the server must not delete them.
func (s *Service) FirmwareInUse(ctx context.Context) ([]string, error) {
	return firmwareInUse(ctx, s.pool)
}

// NewestUpdate is what a mower runs, and its newest update; nil for none.
func (s *Service) NewestUpdate(ctx context.Context, name string) (online bool, running *string, newest *core.Update, err error) {
	online, st, newest, err := s.newestUpdate(ctx, name)
	if st.Firmware != "" {
		running = &st.Firmware
	}
	return online, running, newest, err
}

func (s *Service) newestUpdate(ctx context.Context, name string) (online bool, st State, newest *core.Update, err error) {
	id, ok := core.ParseDeviceID(name)
	if !ok {
		return false, st, nil, apperr.NotFound("device not found")
	}
	row, err := getDevice(ctx, s.pool, id)
	if errors.Is(err, errNoDevice) {
		return false, st, nil, apperr.NotFound("device not found")
	}
	if err != nil {
		return false, st, nil, apperr.DB(err)
	}
	updates, err := listCommands(ctx, s.pool, id, "ota", 1)
	if err != nil {
		return false, st, nil, apperr.DB(err)
	}
	for _, c := range updates { // one or none
		var p struct{ Version string }
		_ = json.Unmarshal(c.Params, &p) // checked when it was sent
		newest = &core.Update{Version: p.Version, StartedAt: c.CreatedAt, Error: c.Error, Message: c.Message,
			Open: c.State == api.CommandSent || c.State == api.CommandAccepted, Done: c.State == api.CommandDone}
		if c.State == api.CommandUnknown && c.Message == nil {
			text := "the server does not know how the update ended; look at the version that the mower runs"
			newest.Message = &text
		}
	}
	st, _ = ParseState(row.state) // empty before the first state
	return row.status != nil && *row.status == StatusOnline, st, newest, nil
}

// StartUpdate sends the command ota under the rules of the button "Update" of
// the app (web/src/features/update).
func (s *Service) StartUpdate(ctx context.Context, user core.CurrentUser, name, version string, size int64) error {
	online, st, newest, err := s.newestUpdate(ctx, name)
	switch {
	case err != nil:
		return err
	case newest != nil && newest.Open:
		return apperr.Conflict("an update of the mower runs already")
	case !online:
		return apperr.Conflict("the mower is not connected")
	case st.Mode != "" && st.Mode != "idle":
		return apperr.Conflict("the mower is in the mode %s, and an update needs the mode idle", st.Mode)
	case st.Firmware == version:
		return apperr.Conflict("the mower runs the version %s already", version)
	}
	params, err := json.Marshal(map[string]any{"version": version, "size": size})
	if err != nil {
		return apperr.Internal(err)
	}
	raw := json.RawMessage(params)
	_, err = s.SendCommand(ctx, user, name, api.CommandRequest{Cmd: "ota", Params: &raw})
	return err
}
