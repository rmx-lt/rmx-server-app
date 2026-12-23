package mower

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/mqtt"
)

// Device payloads (wiki Mower-Protocol §3, §4, §7, §16): what the mower
// publishes and how the server reads it. The domain handles status, state,
// telemetry, events, catalogues, command acks and monitor samples; the chunk
// transfer topics belong to the transfer domain.

// The suffixes the domain publishes on.
const (
	// CommandTopic carries the commands (§5).
	CommandTopic = "cmd"
	// DriveTopic carries the live-driving setpoints (§9).
	DriveTopic = "drive"
	// CrashRequestTopic asks for one chunk of a crash report, CrashDoneTopic
	// says that the server has the whole report (§19.3).
	CrashRequestTopic = "crash/req"
	CrashDoneTopic    = "crash/done"
)

// MaxPayloadBytes is the size limit of a JSON message on MQTT (§4).
const MaxPayloadBytes = 4096

// ProtocolMajor and ProtocolMinor are the lowest contract version the server
// accepts (wiki Mower-Protocol §2).
const (
	ProtocolMajor = 0
	ProtocolMinor = 5
)

// maxClockSkew is how far a mower's time may be from the server's before the
// server stores a message under its own time of arrival instead. A mower that
// reports an absurd time must not make the database chunk the data into the
// distant past or future.
const maxClockSkew = 24 * time.Hour

// Register routes the topics of the mower domain to svc. Call it before the
// client starts. The messages are handled in arrival order over all of them.
func Register(c *mqtt.Client, svc *Service) {
	for _, suffix := range []string{"status", "state", "telemetry", "event", "cmd/ack", "monitor", "metrics/#",
		"log", "crash/info", "crash/chunk", "crash/res"} {
		c.HandleOrdered(suffix, svc.HandleMessage)
	}
	c.OnArrival("cmd/ack", svc.ackArrived)
}

// ---- State ----------------------------------------------------------------------------

// State is the part of a state message the server reads itself; the message
// is kept whole and shown as it came.
type State struct {
	Boot     *int64
	Protocol string
	Mode     string
	Firmware string
	// CertUntil is the end of the certificate of the direct link on the mower
	// (Unix time), nil without one.
	CertUntil *int64
}

// ParseState checks a state message: one JSON object. Fields the server does
// not read are ignored (§2); the ones it does read are optional here, because
// a message with a field missing is still the mower's state.
func ParseState(payload []byte) (State, error) {
	var raw struct {
		Boot      json.RawMessage `json:"boot"`
		Protocol  *string         `json:"protocol"`
		Mode      *string         `json:"mode"`
		Firmware  json.RawMessage `json:"firmware"`
		CertUntil json.RawMessage `json:"cert_until"`
	}
	if err := decodeObject(payload, &raw); err != nil {
		return State{}, err
	}
	var s State
	if len(raw.Boot) > 0 {
		boot, err := wholeNumber(raw.Boot, "boot")
		if err != nil {
			return State{}, err
		}
		s.Boot = &boot
	}
	// Null without a certificate. Another value is no reason to drop the state.
	if len(raw.CertUntil) > 0 {
		if until, err := wholeNumber(raw.CertUntil, "cert_until"); err == nil {
			s.CertUntil = &until
		}
	}
	if raw.Protocol != nil {
		s.Protocol = *raw.Protocol
	}
	// Another type is no reason to drop the state.
	_ = json.Unmarshal(raw.Firmware, &s.Firmware)
	if raw.Mode != nil {
		s.Mode = *raw.Mode
	}
	return s, nil
}

// ProtocolSupported reports whether the server supports a mower that reports
// protocol (wiki §2): the same major version, and ProtocolMinor or a later minor
// version, because those only add to it.
func ProtocolSupported(protocol string) bool {
	maj, min, ok := strings.Cut(protocol, ".")
	if !ok {
		return false
	}
	major, err1 := strconv.Atoi(maj)
	minor, err2 := strconv.Atoi(min)
	if err1 != nil || err2 != nil || major < 0 || minor < 0 {
		return false
	}
	return major == ProtocolMajor && minor >= ProtocolMinor
}

// Status values (§7.1).
const (
	StatusOnline  = "online"
	StatusOffline = "offline"
)

// ParseStatus reads the plain-text status.
func ParseStatus(payload []byte) (string, error) {
	switch s := string(bytes.TrimSpace(payload)); s {
	case StatusOnline, StatusOffline:
		return s, nil
	default:
		return "", fmt.Errorf("status %q is not online or offline", truncate(s, 20))
	}
}

// ---- Telemetry (§7.2, §16.3) -----------------------------------------------------

// Reading is one metric value of a telemetry message; Value is nil when the
// mower said the value is not known (null).
type Reading struct {
	Metric string
	Value  *float64
}

// Telemetry is a parsed telemetry message.
type Telemetry struct {
	// Time is the mower's time, nil while its clock is not set.
	Time     *time.Time
	Boot     int64
	Readings []Reading
	// Skipped counts values that were neither a number, a bool nor null, or had an invalid name.
	Skipped int
}

// ParseTelemetry checks a telemetry message. A number is stored as it is, a
// bool as 1 or 0 and an enum as its index (the mower sends the index). null
// stays null: the value is not known.
func ParseTelemetry(payload []byte) (Telemetry, error) {
	var raw struct {
		Time    json.RawMessage            `json:"time"`
		Boot    json.RawMessage            `json:"boot"`
		Metrics map[string]json.RawMessage `json:"metrics"`
	}
	if err := decodeObject(payload, &raw); err != nil {
		return Telemetry{}, err
	}
	boot, err := wholeNumber(raw.Boot, "boot")
	if err != nil {
		return Telemetry{}, err
	}
	if raw.Metrics == nil {
		return Telemetry{}, errors.New("metrics is missing")
	}
	t, err := parseTime(raw.Time)
	if err != nil {
		return Telemetry{}, err
	}
	out := Telemetry{Time: t, Boot: boot}
	names := make([]string, 0, len(raw.Metrics))
	for name := range raw.Metrics {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !ValidMetricName(name) {
			out.Skipped++
			continue
		}
		v, ok := parseValue(raw.Metrics[name])
		if !ok {
			out.Skipped++
			continue
		}
		out.Readings = append(out.Readings, Reading{Metric: name, Value: v})
	}
	return out, nil
}

// parseValue reads a metric value: number, bool or null.
func parseValue(b json.RawMessage) (*float64, bool) {
	s := string(bytes.TrimSpace(b))
	switch s {
	case "null":
		return nil, true
	case "true":
		one := 1.0
		return &one, true
	case "false":
		zero := 0.0
		return &zero, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || s == "" || (s[0] != '-' && (s[0] < '0' || s[0] > '9')) {
		return nil, false
	}
	return &f, true
}

// parseTime reads a "time" field: absent or null (clock not set) gives nil.
func parseTime(b json.RawMessage) (*time.Time, error) {
	s := string(bytes.TrimSpace(b))
	if s == "" || s == "null" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1e11 {
		return nil, errors.New("time must be Unix time in seconds")
	}
	sec, frac := math.Modf(f)
	// A double holds the time of today to about 0.2 µs, so round to whole ones.
	t := time.Unix(int64(sec), int64(math.Round(frac*1e6))*1e3).UTC()
	return &t, nil
}

// StoredTime is the time a message is stored under: the mower's time, or the
// time of arrival when the mower has no clock yet or its clock is off by more
// than maxClockSkew.
func StoredTime(mowerTime *time.Time, arrived time.Time) time.Time {
	if mowerTime == nil {
		return arrived
	}
	if d := mowerTime.Sub(arrived); d > maxClockSkew || d < -maxClockSkew {
		return arrived
	}
	return *mowerTime
}

// ---- Events (§7.3) -------------------------------------------------------------------------

// Event is a parsed event. Data holds its other fields.
type Event struct {
	Time *time.Time
	Boot int64
	Seq  int64
	Name string
	Data json.RawMessage
}

// ParseEvent checks an event: time, boot, seq and event are required (time
// may be null while the clock is not set). Everything else is kept as Data.
func ParseEvent(payload []byte) (Event, error) {
	var raw map[string]json.RawMessage
	if err := decodeObject(payload, &raw); err != nil {
		return Event{}, err
	}
	for _, f := range []string{"time", "boot", "seq", "event"} {
		if _, ok := raw[f]; !ok {
			return Event{}, fmt.Errorf("%s is missing", f)
		}
	}
	t, err := parseTime(raw["time"])
	if err != nil {
		return Event{}, err
	}
	boot, err := wholeNumber(raw["boot"], "boot")
	if err != nil {
		return Event{}, err
	}
	seq, err := wholeNumber(raw["seq"], "seq")
	if err != nil {
		return Event{}, err
	}
	var name string
	if err := json.Unmarshal(raw["event"], &name); err != nil || name == "" || len(name) > 64 {
		return Event{}, errors.New("event must be a name")
	}
	for _, f := range []string{"time", "boot", "seq", "event"} {
		delete(raw, f)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return Event{}, err
	}
	return Event{Time: t, Boot: boot, Seq: seq, Name: name, Data: data}, nil
}

// ---- Counters (§16.3) ----------------------------------------------------------------------

// Sample is one stored value of a metric.
type Sample struct {
	Time  time.Time
	Boot  int64
	Value float64
}

// CounterRates turns the samples of a counter, oldest first, into rates: the
// growth since the previous sample divided by the seconds between them.
// A counter counts since the mower started, so the first sample of each boot
// has no rate (a new boot value means the counter started again from 0, §4.1)
// and is left out; so is a pair of samples with the same time or a count that
// went down within one boot.
func CounterRates(samples []Sample) []Sample {
	out := make([]Sample, 0, len(samples))
	for i := 1; i < len(samples); i++ {
		prev, cur := samples[i-1], samples[i]
		dt := cur.Time.Sub(prev.Time).Seconds()
		if cur.Boot != prev.Boot || dt <= 0 || cur.Value < prev.Value {
			continue
		}
		out = append(out, Sample{Time: cur.Time, Boot: cur.Boot, Value: (cur.Value - prev.Value) / dt})
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
