package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// The log of the simulated mower (wiki Mower-Protocol §19.1): lines with a
// number since the start, a buffer in memory, and groups of lines on the topic
// log while the server link is up.

const (
	logBufferMax  = 64 * 1024
	logMessageMax = 2048
	logPerMinute  = 16 * 1024
	logWait       = 2 * time.Second
)

type logLine struct {
	Uptime float64  `json:"uptime"`
	Time   *float64 `json:"time"`
	Level  string   `json:"level"`
	Part   string   `json:"part"`
	Text   string   `json:"text"`
}

type waitingLine struct {
	number int
	at     time.Time
	json   []byte
}

type sentLog struct {
	at   time.Time
	size int
}

// logBuffer is empty after every start.
type logBuffer struct {
	next  int // number of the next line
	lines []waitingLine
	size  int
	sent  []sentLog // of the last minute
}

// logf writes a line when the level now allows it.
func (a *autopilot) logf(level, part, format string, args ...any) {
	now := a.cfg.clock()
	order := []string{"error", "warning", "info", "debug"}
	if slices.Index(order, level) > slices.Index(order, a.logLevelAt(now)) {
		return
	}
	text := fmt.Sprintf(format, args...)
	if len(text) > 200 {
		text = strings.ToValidUTF8(text[:200], "")
	}
	b, _ := json.Marshal(logLine{Uptime: roundTo(a.uptime(), 3), Time: a.timeOrNil(now), Level: level, Part: part, Text: text})
	l := &a.logs
	l.lines = append(l.lines, waitingLine{l.next, now, b})
	l.next++
	l.size += len(b)
	for l.size > logBufferMax {
		l.size -= len(l.lines[0].json)
		l.lines = l.lines[1:]
	}
}

// stepLogs sends the lines that wait, within the limit per minute.
func (a *autopilot) stepLogs(now time.Time) {
	l := &a.logs
	for len(l.sent) > 0 && now.Sub(l.sent[0].at) >= time.Minute {
		l.sent = l.sent[1:]
	}
	if !a.rawUp || len(l.lines) == 0 || now.Sub(l.lines[0].at) < logWait {
		return
	}
	used := 0
	for _, s := range l.sent {
		used += s.size
	}
	for len(l.lines) > 0 {
		payload, n := a.logMessage(l.lines)
		if used+len(payload) > logPerMinute {
			return
		}
		used += len(payload)
		l.sent = append(l.sent, sentLog{now, len(payload)})
		for _, w := range l.lines[:n] {
			l.size -= len(w.json)
		}
		l.lines = l.lines[n:]
		if a.sw.dropLogs > 0 {
			a.sw.dropLogs--
			slog.Info("a log message is lost (simulated)", "lines", n)
			continue
		}
		a.out("log", 1, false, payload)
	}
}

// logMessage makes a message of the first lines, and says how many it holds.
func (a *autopilot) logMessage(lines []waitingLine) ([]byte, int) {
	head := fmt.Sprintf(`{"boot":%d,"index":%d,"lines":[`, a.st.Boot, lines[0].number)
	body, n := []byte(head), 0
	for i, w := range lines {
		if n > 0 && (len(body)+1+len(w.json)+2 > logMessageMax || w.number != lines[i-1].number+1) {
			break
		}
		if n > 0 {
			body = append(body, ',')
		}
		body = append(body, w.json...)
		n++
	}
	return append(body, "]}"...), n
}

// floodLogs sends n full messages at once, against every limit: a mower with a fault.
func (a *autopilot) floodLogs(n int) {
	for range n {
		lines := []waitingLine{}
		for range 9 {
			b, _ := json.Marshal(logLine{Uptime: roundTo(a.uptime(), 3), Level: "error", Part: "flood", Text: strings.Repeat("x", 150)})
			lines = append(lines, waitingLine{number: a.logs.next, json: b})
			a.logs.next++
		}
		for len(lines) > 0 {
			payload, k := a.logMessage(lines)
			a.out("log", 1, false, payload)
			lines = lines[k:]
		}
	}
}
