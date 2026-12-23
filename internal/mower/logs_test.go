package mower

import (
	"strings"
	"testing"
	"time"
)

func TestParseLog(t *testing.T) {
	m, err := ParseLog([]byte(`{"boot":57,"index":120,"lines":[
	  {"uptime":10.5,"time":1794650020.03,"level":"warning","part":"link","text":"a"},
	  {"uptime":10.6,"time":null,"level":"loud","part":"link","text":"bad level"},
	  {"uptime":"x","level":"error","part":"link","text":"bad uptime"},
	  {"uptime":10.7,"time":null,"level":"error","part":"link","text":""}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Boot != 57 || m.Skipped != 2 || len(m.Lines) != 2 || m.Lines[0].Number != 120 || m.Lines[1].Number != 123 || m.Lines[1].Time != nil {
		t.Fatalf("%+v", m)
	}
	for _, body := range []string{`{}`, `{"boot":1,"index":0}`, `{"boot":1,"index":0,"lines":[]}`, `{"boot":1,"index":-1,"lines":[{}]}`, `{"boot":1,"index":9223372036854775807,"lines":[{}]}`} {
		if _, err := ParseLog([]byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestLineTimes(t *testing.T) {
	now := time.Unix(1794650000, 0).UTC()
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	got := lineTimes([]LogLine{{Uptime: 5}, {Uptime: 8, Time: at(-time.Minute)}}, now)
	if !got[0].at.Equal(now.Add(-time.Minute-3*time.Second)) || !got[0].estimated || got[1].estimated {
		t.Errorf("from a line with a time: %+v", got)
	}
	got = lineTimes([]LogLine{{Uptime: 5}, {Uptime: 8}}, now)
	if !got[0].at.Equal(now.Add(-3*time.Second)) || !got[1].at.Equal(now) {
		t.Errorf("without any time: %+v", got)
	}
	// Times that can not be true, and an uptime that can not be true.
	got = lineTimes([]LogLine{{Uptime: 1e300}, {Uptime: 1, Time: at(48 * time.Hour)}, {Uptime: 2, Time: at(-2 * logKeep)}}, now)
	for _, l := range got {
		if !l.at.Equal(now) && !l.at.Equal(now.Add(-time.Second)) || !l.estimated {
			t.Errorf("%+v", l)
		}
	}
}

func TestCleanText(t *testing.T) {
	if got := cleanText("a\x00b\nc\xff", 100); got != "a b c\uFFFD" {
		t.Errorf("%q", got)
	}
	if got := cleanText(strings.Repeat("ą", 200), 5); got != "ąą" {
		t.Errorf("%q", got)
	}
}

func TestLogBudget(t *testing.T) {
	var l logLimits
	l.init()
	now := time.Unix(1794650000, 0)
	send := func() (taken int) {
		for l.bytes.TakeN("m1", 2048, now) == 0 {
			taken += 2048
		}
		return taken
	}
	if got := send(); got != logBurst {
		t.Errorf("%d bytes at once, want %d", got, logBurst)
	}
	if l.bytes.TakeN("m2", 2048, now) != 0 {
		t.Error("one mower uses the budget of another")
	}
	now = now.Add(time.Minute)
	if got := send(); got < logPerMinute-2048 || got > logPerMinute+2048 {
		t.Errorf("%d bytes after a minute, want about %d", got, logPerMinute)
	}
}
