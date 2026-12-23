package mower

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/chunk"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// memReports is the crash_reports table of one mower in memory.
type memReports struct {
	mu       sync.Mutex
	data     map[string][]byte
	begun    []time.Time
	notReady bool
	saveErr  error
	saves    int
}

func (m *memReports) offer(_ context.Context, _ core.DeviceID, info CrashInfo, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[info.SHA256] != nil, nil
}

func (m *memReports) ready(context.Context, core.DeviceID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.notReady, nil
}

func (m *memReports) begin(_ context.Context, _ core.DeviceID, _ string, now time.Time) (bool, error) {
	n := 0
	for _, t := range m.begun {
		if t.After(now.Add(-downloadWindow)) {
			n++
		}
	}
	if n >= maxDownloads {
		return false, nil
	}
	m.begun = append(m.begun, now)
	return true, nil
}

func (m *memReports) save(_ context.Context, _ core.DeviceID, sha string, data []byte, _ int, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saves++
	if m.saveErr != nil {
		return m.saveErr
	}
	m.data[sha] = data
	return nil
}

// crashRig is a mower that holds a report, against the service.
type crashRig struct {
	*rig
	t      *testing.T
	store  *memReports
	report []byte
	seen   int // the requests read so far
}

func newCrashRig(t *testing.T, size int) *crashRig {
	r := &crashRig{rig: newRig(t), t: t, store: &memReports{data: map[string][]byte{}}}
	r.crash.store = r.store
	r.newReport(size, 1)
	return r
}

func (r *crashRig) newReport(size int, seed byte) {
	r.report = make([]byte, size)
	for i := range r.report {
		r.report[i] = byte(i*7) ^ byte(i>>8) ^ seed
	}
}

func shaOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (r *crashRig) info() {
	r.t.Helper()
	body := fmt.Sprintf(`{"boot":2,"sha256":%q,"size":%d,"elf_sha256":"14d02ee5a","task":"link","reason":null}`, shaOf(r.report), len(r.report))
	if err := r.ingestCrashInfo(context.Background(), "m1", []byte(body)); err != nil {
		r.t.Fatal(err)
	}
}

type crashReq struct {
	RequestID string `json:"request_id"`
	SHA256    string `json:"sha256"`
	Chunk     int    `json:"chunk"`
}

func (r *crashRig) requests() int {
	n := 0
	for _, p := range r.pub.all() {
		if p.suffix == CrashRequestTopic {
			n++
		}
	}
	return n
}

// next waits for the next request.
func (r *crashRig) next() crashReq {
	r.t.Helper()
	r.seen++
	var q crashReq
	if err := json.Unmarshal(r.pub.waitFor(r.t, CrashRequestTopic, r.seen)[r.seen-1].payload, &q); err != nil {
		r.t.Fatal(err)
	}
	return q
}

func (r *crashRig) frame(q crashReq) []byte {
	part := r.report[q.Chunk*chunk.Bytes : min((q.Chunk+1)*chunk.Bytes, len(r.report))]
	b, err := chunk.Encode(chunk.Frame{
		ChunkIndex: uint32(q.Chunk), ChunkCount: chunk.Count(int64(len(r.report))), FileSize: uint32(len(r.report)),
		RequestID: q.RequestID, SHA256: sha256.Sum256(r.report), Payload: part,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return b
}

func (r *crashRig) answer(q crashReq) {
	r.t.Helper()
	if err := r.ingestCrashChunk("m1", r.frame(q)); err != nil {
		r.t.Fatal(err)
	}
}

// quiet checks that no request goes out in d.
func (r *crashRig) quiet(d time.Duration) {
	r.t.Helper()
	for ; d > 0; d -= time.Second {
		r.advance(time.Second)
	}
	time.Sleep(20 * time.Millisecond) // the publish runs on its own
	if n := r.requests(); n != r.seen {
		r.t.Fatalf("%d requests, want %d", n, r.seen)
	}
}

func (r *crashRig) dones() int {
	n := 0
	for _, p := range r.pub.all() {
		if p.suffix == CrashDoneTopic {
			n++
		}
	}
	return n
}

func TestCrashReportIsFetchedAndDoneOnlyAfterTheStore(t *testing.T) {
	r := newCrashRig(t, 2*chunk.Bytes+100)
	r.store.saveErr = errors.New("database is down")
	r.info()
	for i := range 3 {
		r.advance(chunkEvery)
		q := r.next()
		if q.Chunk != i || q.SHA256 != shaOf(r.report) {
			t.Fatalf("request %+v, want chunk %d", q, i)
		}
		r.answer(q)
		r.answer(q) // a repeated part changes nothing
		r.advance(chunkEvery / 2)
		if n := r.requests(); n != r.seen {
			t.Fatal("two chunks in one second")
		}
	}
	r.quiet(2 * saveRetry)
	if r.store.saves < 2 || r.dones() != 0 {
		t.Fatalf("%d tries to store, %d done", r.store.saves, r.dones())
	}
	r.store.saveErr = nil
	r.advance(saveRetry)
	r.pub.waitFor(t, CrashDoneTopic, 1)
	if !bytes.Equal(r.store.data[shaOf(r.report)], r.report) {
		t.Fatal("the stored report differs")
	}
	// The mower did not get crash/done and offers the report again.
	r.info()
	r.pub.waitFor(t, CrashDoneTopic, 2)
	r.quiet(20 * time.Second)
}

func TestCrashReportLostParts(t *testing.T) {
	r := newCrashRig(t, 2*chunk.Bytes)
	r.info()
	r.advance(chunkEvery)
	r.answer(r.next())
	ids := map[string]bool{}
	for range 1 + chunkRetries {
		r.advance(chunkTimeout)
		q := r.next()
		if q.Chunk != 1 || ids[q.RequestID] {
			t.Fatalf("%+v: want chunk 1 with a new id", q)
		}
		ids[q.RequestID] = true
	}
	r.quiet(time.Minute)
	r.info()
	r.advance(chunkEvery)
	q := r.next()
	if q.Chunk != 1 {
		t.Fatalf("went on with chunk %d, want 1", q.Chunk)
	}
	r.answer(q)
	r.advance(chunkEvery)
	r.pub.waitFor(t, CrashDoneTopic, 1)
	if len(r.store.begun) != 1 {
		t.Errorf("counted %d downloads, want 1", len(r.store.begun))
	}
}

func TestCrashReportDamagedPartsAreNoAnswer(t *testing.T) {
	r := newCrashRig(t, chunk.Bytes+10)
	r.info()
	r.advance(chunkEvery)
	q := r.next()
	good := r.frame(q)
	for name, damage := range map[string]func(b []byte) []byte{
		"magic":       func(b []byte) []byte { b[0]++; return b },
		"chunk":       func(b []byte) []byte { b[8] = 1; return b },
		"count":       func(b []byte) []byte { b[12] = 9; return b },
		"size":        func(b []byte) []byte { b[17]++; return b },
		"request id":  func(b []byte) []byte { b[24]++; return b },
		"file hash":   func(b []byte) []byte { b[40]++; return b },
		"cut":         func(b []byte) []byte { return b[:len(b)-1] },
		"short chunk": func(b []byte) []byte { b[20]--; return b[:len(b)-1] },
		"no header":   func(b []byte) []byte { return b[:20] },
	} {
		_ = r.ingestCrashChunk("m1", damage(bytes.Clone(good)))
		if n := len(r.crash.fetches["m1"].data); n != 0 {
			t.Fatalf("%s: took a damaged chunk", name)
		}
	}
	r.quiet(chunkTimeout - 2*time.Second)
	r.advance(2 * time.Second)
	if q2 := r.next(); q2.Chunk != 0 || q2.RequestID == q.RequestID {
		t.Fatalf("%+v: want chunk 0 with a new id", q2)
	}
}

func TestCrashReportWithAWrongHashStartsAgainOnce(t *testing.T) {
	r := newCrashRig(t, 100)
	r.info()
	wrong := func() {
		r.advance(chunkEvery)
		b := r.frame(r.next())
		b[chunk.HeaderSize]++ // the header still names the right hash
		if err := r.ingestCrashChunk("m1", b); err != nil {
			t.Fatal(err)
		}
		r.advance(chunkEvery) // sees the wrong hash
	}
	wrong()
	wrong()
	r.quiet(time.Minute)
	if len(r.store.data) != 0 || r.dones() != 0 {
		t.Fatal("stored a damaged report")
	}
	r.info()
	r.advance(chunkEvery)
	r.answer(r.next())
	r.advance(chunkEvery)
	r.pub.waitFor(t, CrashDoneTopic, 1)
}

func TestCrashReportWaitsWhileTheMowerDrives(t *testing.T) {
	r := newCrashRig(t, 2*chunk.Bytes)
	r.info()
	r.advance(chunkEvery)
	r.answer(r.next())
	r.store.notReady = true
	r.quiet(5 * time.Minute)
	r.store.notReady = false
	r.advance(chunkEvery)
	if q := r.next(); q.Chunk != 1 {
		t.Fatalf("went on with chunk %d", q.Chunk)
	}
}

func TestCrashReportLimits(t *testing.T) {
	r := newCrashRig(t, maxReport+1)
	r.info()
	r.quiet(5 * time.Second) // over the size limit
	if r.dones() != 0 {
		t.Fatal("done for a report that is not stored")
	}
	for i := range maxDownloads {
		r.newReport(50, byte(i+2))
		r.info()
		r.advance(chunkEvery)
		r.answer(r.next())
		r.advance(chunkEvery)
		r.pub.waitFor(t, CrashDoneTopic, i+1)
	}
	r.newReport(50, 100)
	r.info()
	r.quiet(5 * time.Second)
	r.info()
	r.quiet(5 * time.Second)
	r.advance(downloadWindow)
	r.info()
	r.advance(chunkEvery)
	r.answer(r.next())
	r.advance(chunkEvery)
	r.pub.waitFor(t, CrashDoneTopic, maxDownloads+1)
}

func TestNewerCrashReportReplacesTheOlder(t *testing.T) {
	r := newCrashRig(t, 2*chunk.Bytes)
	r.info()
	r.advance(chunkEvery)
	old := r.next()
	stale := r.frame(old)
	r.newReport(100, 9)
	r.info()
	if err := r.ingestCrashChunk("m1", stale); err != nil {
		t.Fatal(err)
	}
	r.advance(chunkEvery / 2)
	if r.requests() != r.seen {
		t.Fatal("a new report broke the pace of one chunk per second")
	}
	r.advance(chunkEvery / 2)
	q := r.next()
	if q.Chunk != 0 || q.SHA256 != shaOf(r.report) {
		t.Fatalf("%+v", q)
	}
	r.answer(q)
	r.advance(chunkEvery)
	r.pub.waitFor(t, CrashDoneTopic, 1)
}

func TestCrashErrors(t *testing.T) {
	r := newCrashRig(t, 2*chunk.Bytes)
	fail := func(id, code string) {
		t.Helper()
		if err := r.ingestCrashError("m1", []byte(fmt.Sprintf(`{"request_id":%q,"error":{"code":%q,"message":"x"}}`, id, code))); err != nil {
			t.Fatal(err)
		}
	}
	r.info()
	r.advance(chunkEvery)
	r.answer(r.next())
	r.advance(chunkEvery)
	q := r.next()
	fail("other", "not_found")
	fail(q.RequestID, "internal")
	r.advance(chunkTimeout)
	q = r.next()
	if q.Chunk != 1 {
		t.Fatalf("after internal: chunk %d", q.Chunk)
	}
	fail(q.RequestID, "not_found")
	r.quiet(time.Minute)
	r.info()
	r.advance(chunkEvery)
	if q := r.next(); q.Chunk != 0 {
		t.Fatalf("not_found did not drop the chunks: chunk %d", q.Chunk)
	}
}

func TestParseCrashInfo(t *testing.T) {
	sum := shaOf([]byte("x"))
	good := fmt.Sprintf(`{"boot":58,"sha256":%q,"size":22848,"elf_sha256":"14d02ee5a","task":null,"reason":"Store access fault","new":1}`, sum)
	if i, err := ParseCrashInfo([]byte(good)); err != nil || i.Boot != 58 || i.Size != 22848 || i.Task != nil || *i.Reason != "Store access fault" {
		t.Fatalf("%+v %v", i, err)
	}
	for _, body := range []string{
		`[]`, `{}`, `{"boot":1,"sha256":"AB","size":1,"elf_sha256":"14d02ee5a"}`,
		fmt.Sprintf(`{"boot":1,"sha256":%q,"size":0,"elf_sha256":"14d02ee5a"}`, sum),
		fmt.Sprintf(`{"boot":1,"sha256":%q,"size":-1,"elf_sha256":"14d02ee5a"}`, sum),
		fmt.Sprintf(`{"boot":1,"sha256":%q,"size":1,"elf_sha256":"14d0"}`, sum),
		fmt.Sprintf(`{"boot":1,"sha256":%q,"size":1,"elf_sha256":"<script>x"}`, sum),
	} {
		if _, err := ParseCrashInfo([]byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestReportAllowed(t *testing.T) {
	online, offline := StatusOnline, StatusOffline
	for _, c := range []struct {
		status *string
		state  string
		want   bool
	}{
		{&online, `{"protocol":"0.7","mode":"idle"}`, true},
		{&online, `{"protocol":"0.7","mode":"fault"}`, true},
		{&online, `{"protocol":"0.7","mode":"path"}`, false},
		{&online, `{"protocol":"9.0","mode":"idle"}`, false},
		{&offline, `{"protocol":"0.7","mode":"idle"}`, false},
		{&online, ``, false},
	} {
		if got := reportAllowed(deviceRow{status: c.status, state: []byte(c.state)}); got != c.want {
			t.Errorf("%s %s: %v", *c.status, c.state, got)
		}
	}
}
