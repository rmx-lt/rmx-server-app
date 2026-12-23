package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"math/rand/v2"
	"time"
)

// Crash reports of the simulated mower (wiki Mower-Protocol §19.3). The switch
// crash makes one: random bytes in the form of an ESP-IDF core dump (a header,
// a SHA-256 at the end), with made-up secrets such as a stack can hold.

const (
	minCrash = 1024
	maxCrash = 256 * 1024
	crashELF = "5de00e1f5de00e1f"
)

// crashSecrets are not real. The server must remove them.
var crashSecrets = []string{
	"password=sim-wifi-password",
	"Authorization: Basic c2ltLXVzZXI6c2ltLXBhc3M=",
	"-----BEGIN PRIVATE KEY-----\nc2ltdWxhdGVkIGtleSwgbm90IHJlYWw=\n-----END PRIVATE KEY-----",
	"\x00490154203237518\x00",
}

// savedCrash is the one report in the flash of the mower.
type savedCrash struct {
	Data   []byte `json:"data"`
	Task   string `json:"task"`
	Reason string `json:"reason"`
}

func (c *savedCrash) sha() string {
	s := sha256.Sum256(c.Data)
	return hex.EncodeToString(s[:])
}

// fakeDump makes a core dump of size bytes.
func fakeDump(size int) []byte {
	b := make([]byte, size)
	for i := 24; i < size; i++ {
		b[i] = byte(rand.Uint32())
	}
	binary.LittleEndian.PutUint32(b, uint32(size))
	binary.LittleEndian.PutUint32(b[4:], 0x00120103)
	at := 64
	copy(b[at:], "\x00"+crashELF+"\x00")
	for _, s := range crashSecrets {
		at += 128
		copy(b[at:], "\x00"+s+"\x00")
	}
	sum := sha256.Sum256(b[:size-32])
	copy(b[size-32:], sum[:])
	return b
}

// crash is a crash of the firmware: the report replaces the older one, and the mower restarts.
func (a *autopilot) crash(size int, now time.Time) {
	a.st.Crash = &savedCrash{Data: fakeDump(size), Task: "link", Reason: "Store access fault"}
	a.sv.save()
	a.beginRestart(now, "crash")
}

// offerCrash tells the server that the mower holds a report.
func (a *autopilot) offerCrash() {
	c := a.st.Crash
	if c == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"boot": a.st.Boot, "sha256": c.sha(), "size": len(c.Data), "elf_sha256": crashELF, "task": c.Task, "reason": c.Reason,
	})
	a.out("crash/info", 1, false, payload)
}

func (a *autopilot) onCrashRequest(payload []byte) {
	var req struct {
		RequestID string `json:"request_id"`
		SHA256    string `json:"sha256"`
		Chunk     *int   `json:"chunk"`
	}
	fail := func(code, message string) {
		b, _ := json.Marshal(map[string]any{"request_id": req.RequestID, "error": map[string]string{"code": code, "message": message}})
		a.out("crash/res", 1, false, b)
	}
	if json.Unmarshal(payload, &req) != nil || !validID(req.RequestID) || req.Chunk == nil || *req.Chunk < 0 {
		req.RequestID = ""
		fail("bad_request", "not a request")
		return
	}
	c := a.st.Crash
	if c == nil || c.sha() != req.SHA256 {
		fail("not_found", "no such report")
		return
	}
	frames := buildFrames(req.RequestID, c.Data)
	if *req.Chunk >= len(frames) {
		fail("bad_request", "chunk is past the end")
		return
	}
	f := frames[*req.Chunk]
	switch {
	case a.sw.dropChunks > 0:
		a.sw.dropChunks--
		slog.Info("a crash report chunk is lost (simulated)", "chunk", *req.Chunk)
		return
	case a.sw.cutChunks > 0:
		a.sw.cutChunks--
		f = f[:len(f)/2]
	case a.sw.damageChunks > 0:
		a.sw.damageChunks--
		f[len(f)-1] ^= 0xFF
	}
	a.out("crash/chunk", 1, false, f)
	if a.sw.repeatChunks > 0 {
		a.sw.repeatChunks--
		a.out("crash/chunk", 1, false, f)
	}
}

// onCrashDone deletes the report that the server has. Deleting stops the
// processor for a moment, so the mower does it only when it does not drive.
func (a *autopilot) onCrashDone(payload []byte) {
	var done struct {
		SHA256 string `json:"sha256"`
	}
	c := a.st.Crash
	if json.Unmarshal(payload, &done) != nil || c == nil || c.sha() != done.SHA256 || (a.mode != "idle" && a.mode != "fault") {
		return
	}
	a.st.Crash = nil
	a.sv.save()
	slog.Info("the server has the crash report; deleted it")
}
