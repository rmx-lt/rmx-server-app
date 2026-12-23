package mower

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/db"
	"github.com/rmx-lt/rmx-server-app/internal/ratelimit"
)

// Log lines of the mowers (wiki Mower-Protocol §19.1). A line is stored once
// per boot counter and number, without the secrets redact.go can find.

const (
	// logKeep and logMaxLines limit what is kept of each mower.
	logKeep     = 14 * 24 * time.Hour
	logMaxLines = 100_000
	// A mower sends at most 16 KB per minute (§19.1). The server takes the
	// double, and one full buffer of the mower at once.
	logBurst     = 64 << 10
	logPerMinute = 32 << 10
	// Limits of a line (§19.1); the reason of a crash report is longer.
	maxLogPart = 32
	maxLogText = 200

	defaultLogLines = 500
	maxLogLines     = 5000
)

// logLimits stops a mower that sends too much. Only the ordered MQTT handler
// uses it, so it needs no lock.
type logLimits struct{ bytes, warnings *ratelimit.Budget }

func (l *logLimits) init() {
	l.bytes = ratelimit.NewBudget(logBurst, time.Minute/logPerMinute)
	l.warnings = ratelimit.NewBudget(1, time.Minute)
}

// LogLine is one line of a log message.
type LogLine struct {
	Uptime float64
	// Time is the mower's time, nil while its clock is not set.
	Time              *time.Time
	Level, Part, Text string
	// Number is the number of the line since the start.
	Number int64
}

// LogMessage is a parsed log message.
type LogMessage struct {
	Boot  int64
	Lines []LogLine
	// Skipped counts the lines that do not follow the contract.
	Skipped int
}

// ParseLog checks a log message. A line that does not follow the contract is
// left out; the others keep their numbers.
func ParseLog(payload []byte) (LogMessage, error) {
	var raw struct {
		Boot  json.RawMessage   `json:"boot"`
		Index json.RawMessage   `json:"index"`
		Lines []json.RawMessage `json:"lines"`
	}
	if err := decodeObject(payload, &raw); err != nil {
		return LogMessage{}, err
	}
	boot, err := wholeNumber(raw.Boot, "boot")
	if err != nil {
		return LogMessage{}, err
	}
	index, err := wholeNumber(raw.Index, "index")
	if err != nil {
		return LogMessage{}, err
	}
	if index > 1<<53 {
		return LogMessage{}, errors.New("index is too large")
	}
	if len(raw.Lines) == 0 {
		return LogMessage{}, errors.New("lines is missing or empty")
	}
	m := LogMessage{Boot: boot}
	for i, b := range raw.Lines {
		var l struct {
			Uptime *float64        `json:"uptime"`
			Time   json.RawMessage `json:"time"`
			Level  string          `json:"level"`
			Part   string          `json:"part"`
			Text   *string         `json:"text"`
		}
		if json.Unmarshal(b, &l) != nil || l.Uptime == nil || *l.Uptime < 0 || l.Text == nil || !slices.Contains(logLevels, l.Level) {
			m.Skipped++
			continue
		}
		at, err := parseTime(l.Time)
		if err != nil {
			m.Skipped++
			continue
		}
		m.Lines = append(m.Lines, LogLine{
			Uptime: *l.Uptime, Time: at, Level: l.Level, Part: l.Part, Text: *l.Text, Number: index + int64(i),
		})
	}
	return m, nil
}

// storedLine is a line as the database keeps it.
type storedLine struct {
	LogLine
	at        time.Time
	estimated bool
}

// lineTimes gives every line a time: the mower's when it is usable, otherwise
// one from the uptime and a line that has a time. When no line has one, the
// newest line counts as made on arrival.
func lineTimes(lines []LogLine, arrived time.Time) []storedLine {
	usable := func(t time.Time) bool { return t.After(arrived.Add(-logKeep)) && t.Before(arrived.Add(maxClockSkew)) }
	out := make([]storedLine, len(lines))
	var ref storedLine
	for i, l := range lines {
		out[i] = storedLine{LogLine: l, at: arrived, estimated: true}
		if l.Time != nil && usable(*l.Time) {
			out[i].at, out[i].estimated = *l.Time, false
			ref = out[i]
		}
	}
	if ref.at.IsZero() && len(out) > 0 {
		ref = out[len(out)-1]
	}
	for i := range out {
		if d := (out[i].Uptime - ref.Uptime) * float64(time.Second); out[i].estimated && math.Abs(d) < float64(logKeep) {
			if at := ref.at.Add(time.Duration(d)); usable(at) {
				out[i].at = at
			}
		}
	}
	return out
}

// cleanText makes a text of a mower safe to store and to show on one line, at
// most limit bytes long.
func cleanText(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	if len(s) > limit {
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		s = s[:limit]
	}
	return strings.TrimSpace(s)
}

func (s *Service) ingestLog(ctx context.Context, device core.DeviceID, payload []byte) error {
	now := s.now()
	if s.logs.bytes.TakeN(string(device), len(payload), now) > 0 {
		if s.logs.warnings.Take(string(device), now) == 0 {
			slog.Warn("a mower sends too many log lines; dropping them", "device", string(device))
		}
		return nil
	}
	m, err := ParseLog(payload)
	if err != nil {
		return bad(err)
	}
	if m.Skipped > 0 {
		slog.Warn("log lines left out: they do not follow the contract", "device", string(device), "count", m.Skipped)
	}
	known := s.knownSecrets(device)
	lines := lineTimes(m.Lines, now)
	for i := range lines {
		// Redact before the cut, so that no part of a secret stays at the end.
		lines[i].Part = cleanText(redactText(lines[i].Part, known), maxLogPart)
		lines[i].Text = cleanText(redactText(lines[i].Text, known), maxLogText)
	}
	var fresh bool
	err = db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		if err := touchDevice(ctx, tx, device, now); err != nil {
			return err
		}
		fresh, err = saveLog(ctx, tx, device, m.Boot, lines, now)
		return err
	})
	if err == nil && fresh {
		s.changed(device, "log")
	}
	return err
}

// maintainLogs deletes the lines over the limits.
func (s *Service) maintainLogs(ctx context.Context) {
	if err := deleteOldLogs(ctx, s.pool, s.now().Add(-logKeep), logMaxLines); err != nil && ctx.Err() == nil {
		slog.Error("deleting old log lines failed", "error", err)
	}
}

// logQuery is what a client asks for: level and more serious, "" for all.
type logQuery struct {
	from, to *time.Time
	level    string
	limit    int
}

// Logs returns the newest stored lines of a device that match, oldest first.
func (s *Service) Logs(ctx context.Context, name string, req logQuery) (api.MowerLog, error) {
	id, err := s.knownDevice(ctx, name)
	if err != nil {
		return api.MowerLog{}, err
	}
	levels := logLevels
	if req.level != "" {
		i := slices.Index(logLevels, req.level)
		if i < 0 {
			return api.MowerLog{}, apperr.BadRequest("level must be one of %s", strings.Join(logLevels, ", "))
		}
		levels = logLevels[:i+1]
	}
	if req.limit == 0 {
		req.limit = defaultLogLines
	}
	if req.limit < 1 || req.limit > maxLogLines {
		return api.MowerLog{}, apperr.BadRequest("limit must be 1 to %d", maxLogLines)
	}
	if req.from != nil && req.to != nil && req.from.After(*req.to) {
		return api.MowerLog{}, apperr.BadRequest("from must not be after to")
	}
	lines, err := listLog(ctx, s.pool, id, req.from, req.to, levels, req.limit+1)
	if err != nil {
		return api.MowerLog{}, apperr.DB(err)
	}
	out := api.MowerLog{Truncated: len(lines) > req.limit}
	out.Lines = lines[:min(len(lines), req.limit)]
	slices.Reverse(out.Lines)
	return out, nil
}

// knownDevice is the id of a device the server has heard from, or a 404.
func (s *Service) knownDevice(ctx context.Context, name string) (core.DeviceID, error) {
	id, ok := core.ParseDeviceID(name)
	if !ok {
		return "", apperr.NotFound("device not found")
	}
	if _, err := getDevice(ctx, s.pool, id); errors.Is(err, errNoDevice) {
		return "", apperr.NotFound("device not found")
	} else if err != nil {
		return "", apperr.DB(err)
	}
	return id, nil
}
