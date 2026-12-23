package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type logMsg struct {
	Boot, Index int
	Lines       []logLine
}

func (r *rig) takeLogs() []logMsg {
	r.t.Helper()
	var out []logMsg
	for _, m := range r.take("log") {
		var l logMsg
		if err := json.Unmarshal(m.payload, &l); err != nil {
			r.t.Fatal(err)
		}
		if len(m.payload) > logMessageMax || m.qos != 1 || m.retain {
			r.t.Errorf("a log message of %d bytes, qos %d, retain %v", len(m.payload), m.qos, m.retain)
		}
		out = append(out, l)
	}
	return out
}

func (r *rig) set(name, value string) {
	r.t.Helper()
	if err := r.m.set(name, value); err != nil {
		r.t.Fatal(err)
	}
}

func TestLogLinesAreNumberedAndLimited(t *testing.T) {
	r := newRig(t).online()
	r.advance(3 * time.Second)
	first := r.takeLogs()
	if len(first) != 1 || first[0].Index != 0 || first[0].Boot != 1 || !strings.Contains(first[0].Lines[0].Text, "started") || first[0].Lines[0].Time != nil {
		t.Fatalf("%+v", first)
	}
	for i := range 300 { // about 60 KB
		r.set("log", fmt.Sprintf("%03d %s", i, strings.Repeat("y", 120)))
	}
	next := 1
	collect := func() (size int) {
		for _, m := range r.takeLogs() {
			if m.Index != next {
				t.Fatalf("index %d, want %d", m.Index, next)
			}
			next += len(m.Lines)
			b, _ := json.Marshal(m)
			size += len(b)
		}
		return size
	}
	r.advance(3 * time.Second)
	if n := collect(); n > logPerMinute+200 || n < logPerMinute-2*logMessageMax {
		t.Errorf("%d bytes in the first minute", n)
	}
	r.advance(50 * time.Second)
	if n := collect(); n != 0 {
		t.Errorf("%d bytes over the limit", n)
	}
	r.advance(5 * time.Minute)
	collect()
	if next != 301 {
		t.Errorf("sent %d lines, want 301", next)
	}
}

func TestLogBufferKeepsTheNewestLinesWhileOffline(t *testing.T) {
	r := newRig(t).online()
	r.advance(3 * time.Second)
	r.takeLogs()
	r.set("link", "down")
	for range 1000 {
		r.set("log", strings.Repeat("z", 150))
	}
	r.set("link", "up")
	r.advance(10 * time.Minute)
	msgs := r.takeLogs()
	end := msgs[len(msgs)-1]
	if msgs[0].Index < 500 || end.Index+len(end.Lines) != 1001 {
		t.Errorf("lines %d to %d", msgs[0].Index, end.Index+len(end.Lines))
	}
}

func TestLogLevelAndLostMessages(t *testing.T) {
	r := newRig(t).online()
	r.advance(3 * time.Second)
	r.takeLogs()
	r.cmd("c1", "log_level", `"level":"debug","seconds":5`)
	r.set("drop-logs", "1")
	r.advance(3 * time.Second) // the line of log_level is lost
	r.cmd("c2", "status")
	r.advance(3 * time.Second)
	m := r.takeLogs()
	if len(m) != 1 || m[0].Index != 2 || m[0].Lines[0].Level != "debug" {
		t.Fatalf("%+v", m)
	}
	r.cmd("c3", "status") // the level is warning again
	r.advance(3 * time.Second)
	if m := r.takeLogs(); len(m) != 0 {
		t.Errorf("%+v", m)
	}
}

func TestCrashReportOfTheMower(t *testing.T) {
	r := newRig(t).online()
	r.set("crash", strconv.Itoa(2*chunkSize+100))
	r.advance(5 * time.Second)
	if evs := r.events(); evs[len(evs)-1]["reason"] != "crash" {
		t.Errorf("%v", evs)
	}
	info := r.takeJSON("crash/info")
	if len(info) != 1 || info[0]["boot"] != 2.0 || info[0]["size"] != float64(2*chunkSize+100) {
		t.Fatalf("%v", info)
	}
	sha := info[0]["sha256"].(string)
	ask := func(id, sum string, chunk int) {
		r.toMower("crash/req", []byte(fmt.Sprintf(`{"request_id":%q,"sha256":%q,"chunk":%d}`, id, sum, chunk)))
	}
	var got []byte
	for i := range 3 {
		ask(fmt.Sprintf("k%d", i), sha, i)
		f, err := parseFrame(r.take("crash/chunk")[0].payload)
		if err != nil || int(f.index) != i || f.ridHash != ridHash(fmt.Sprintf("k%d", i)) {
			t.Fatalf("%v %+v", err, f)
		}
		got = append(got, f.data...)
	}
	if shaHex(got) != sha {
		t.Fatal("the parts do not make the report")
	}
	end := len(got) - 32
	if sum := sha256.Sum256(got[:end]); !bytes.Equal(sum[:], got[end:]) {
		t.Error("the checksum of the core dump is wrong")
	}
	for _, s := range crashSecrets {
		if !bytes.Contains(got, []byte(s)) {
			t.Errorf("%q is not in the report", s)
		}
	}

	ask("k8", sha, 3)
	ask("k9", shaHex([]byte("other")), 0)
	r.toMower("crash/req", []byte(`{}`))
	var codes []string
	for _, e := range r.takeJSON("crash/res") {
		codes = append(codes, e["error"].(map[string]any)["code"].(string))
	}
	if !slices.Equal(codes, []string{"bad_request", "not_found", "bad_request"}) {
		t.Errorf("%v", codes)
	}

	r.set("drop-chunks", "1")
	ask("k10", sha, 0)
	r.set("cut-chunks", "1")
	ask("k11", sha, 0)
	r.set("damage-chunks", "1")
	ask("k12", sha, 0)
	r.set("repeat-chunks", "1")
	ask("k13", sha, 0)
	if m := r.take("crash/chunk"); len(m) != 4 || len(m[0].payload) >= len(m[1].payload) || !bytes.Equal(m[2].payload, m[3].payload) {
		t.Errorf("%d messages", len(m))
	}

	// A server that restarts between two steps gets the offer again.
	r.serverStatus("offline")
	r.serverStatus("online")
	if n := len(r.takeJSON("crash/info")); n != 1 {
		t.Errorf("offered %d times to the new server", n)
	}

	// It is offered again after each start until the server has it.
	r.toMower("crash/done", []byte(`{"sha256":"other"}`))
	r.cmd("rs", "restart")
	r.advance(5 * time.Second)
	if n := len(r.takeJSON("crash/info")); n != 1 {
		t.Errorf("offered %d times", n)
	}
	r.toMower("crash/done", []byte(fmt.Sprintf(`{"sha256":%q}`, sha)))
	r.cmd("rs2", "restart")
	r.advance(5 * time.Second)
	if n := len(r.takeJSON("crash/info")); n != 0 {
		t.Errorf("offered %d times after crash/done", n)
	}
}
