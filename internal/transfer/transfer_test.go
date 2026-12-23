package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/chunk"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// fakePaths is the paths table: path id -> file.
type fakePaths map[string][]byte

func (f fakePaths) get(_ context.Context, id string) ([]byte, [32]byte, error) {
	doc, ok := f[id]
	if !ok {
		return nil, [32]byte{}, ErrNotFound
	}
	return doc, sha256.Sum256(doc), nil
}

// chunk makes the same map the firmware table: version -> image.
func (f fakePaths) chunk(ctx context.Context, version string, index uint32) (Meta, []byte, error) {
	doc, sum, err := f.get(ctx, version)
	if err != nil {
		return Meta{}, nil, err
	}
	return sliceChunk(version, doc, sum, index)
}

func TestValidFileName(t *testing.T) {
	for _, name := range []string{"app.bin", "1.2.3.bin", "a_b-c.d.bin", "j-2031.json", "a", strings.Repeat("a", 128)} {
		if !ValidFileName(name) {
			t.Errorf("rejected %q", name)
		}
	}
	for _, name := range []string{
		"", ".", "..", "../app.bin", `..\app.bin`, "/app.bin", "dir/app.bin",
		"app bin.bin", "app+.bin", "app.bin\n", strings.Repeat("a", 129),
	} {
		if ValidFileName(name) {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestParseRequest(t *testing.T) {
	req, msg := ParseRequest([]byte(`{"request_id":"r1","file":"app.bin","chunk":2,"extra":true}`))
	if msg != "" || req.Chunk != 2 || req.File != "app.bin" || req.RequestID != "r1" {
		t.Fatalf("%+v %q", req, msg)
	}
	req, msg = ParseRequest([]byte(`{"request_id":"r1","file":"a.json","chunk":0}`))
	if msg != "" || req.Chunk != 0 {
		t.Fatalf("%+v %q", req, msg)
	}
	// An unusable request: the message says why, and the id is echoed only when it was valid.
	for body, wantID := range map[string]string{
		`not json`: "",
		`{"request_id":"r1","file":"app.bin","chunk":0} trailing`: "",
		`{"request_id":"","file":"app.bin","chunk":0}`:            "",
		`{"request_id":"has space","file":"app.bin","chunk":0}`:   "",
		`{"request_id":7,"file":"app.bin","chunk":0}`:             "",
		`{"request_id":"r1","file":"../a.bin","chunk":0}`:         "r1",
		`{"request_id":"r1","file":"app.bin"}`:                    "r1",
		`{"request_id":"r1","file":"app.bin","chunk":-1}`:         "r1",
		`{"request_id":"r1","file":"app.bin","chunk":1.5}`:        "r1",
		`{"request_id":"r1","file":"app.bin","chunk":"0"}`:        "r1",
		`{"request_id":"r1","file":7,"chunk":0}`:                  "r1",
		`null`:                                                    "",
	} {
		got, msg := ParseRequest([]byte(body))
		if msg == "" {
			t.Errorf("accepted %s", body)
		} else if got.RequestID != wantID {
			t.Errorf("%s: id %q, want %q", body, got.RequestID, wantID)
		}
	}
	if _, msg := ParseRequest(bytes.Repeat([]byte(" "), MaxRequestBytes+1)); msg == "" {
		t.Error("oversized request accepted")
	}
}

// ---- The handler ---------------------------------------------------------------

type sent struct {
	device  core.DeviceID
	suffix  string
	payload []byte
}

// fakePub records publishes; a publish blocks while hold is not nil.
type fakePub struct {
	mu   sync.Mutex
	out  []sent
	hold chan struct{}
	seen chan struct{}
}

func (p *fakePub) Publish(_ context.Context, device core.DeviceID, suffix string, payload []byte) error {
	if p.seen != nil {
		p.seen <- struct{}{}
	}
	if p.hold != nil {
		<-p.hold
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.out = append(p.out, sent{device, suffix, payload})
	return nil
}

func (p *fakePub) sent() []sent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sent(nil), p.out...)
}

// setup gives each set its own file under the same name, so a request that
// reached the wrong set would show in the bytes.
func setup(t *testing.T, pub *fakePub) (*mqttHandler, map[Set][]byte) {
	t.Helper()
	files := map[Set][]byte{
		Firmware: bytes.Repeat([]byte("g"), 5000),
		Path:     []byte(`{"path":"j-1"}`),
	}
	images := fakePaths{"x": files[Firmware]}
	return &mqttHandler{pub: pub, svc: &Service{firmware: images.chunk, path: fakePaths{"x": files[Path]}.get}}, files
}

func TestHandlerAnswersChunkOnItsOwnSetOnly(t *testing.T) {
	pub := &fakePub{}
	h, files := setup(t, pub)
	for _, set := range Sets {
		file := map[bool]string{true: "x.json", false: "x.bin"}[set == Path]
		h.handle(context.Background(), set, "m1", []byte(`{"request_id":"q","file":"`+file+`","chunk":0}`))
	}
	out := pub.sent()
	if len(out) != len(Sets) {
		t.Fatalf("%d answers", len(out))
	}
	for i, set := range Sets {
		if out[i].suffix != string(set)+"/chunk" || out[i].device != "m1" {
			t.Fatalf("answer %d went to %s %s", i, out[i].device, out[i].suffix)
		}
		f, err := chunk.Parse(out[i].payload)
		if err != nil {
			t.Fatal(err)
		}
		body := files[set]
		if f.FileSize != uint32(len(body)) || f.SHA256 != sha256.Sum256(body) || !bytes.Equal(f.Payload, body[:min(len(body), chunk.Bytes)]) {
			t.Fatalf("%s: wrong file served", set)
		}
		if f.IDHash != chunk.RequestIDHash("q") {
			t.Fatalf("%s: request id hash", set)
		}
	}
}

func TestHandlerErrors(t *testing.T) {
	pub := &fakePub{}
	h, _ := setup(t, pub)
	ask := func(set Set, body string) chunk.ErrorMessage {
		t.Helper()
		before := len(pub.sent())
		h.handle(context.Background(), set, "m1", []byte(body))
		out := pub.sent()
		if len(out) != before+1 || out[before].suffix != string(set)+"/res" {
			t.Fatalf("expected one answer on %s/res, got %v", set, out[before:])
		}
		var e chunk.ErrorMessage
		if err := json.Unmarshal(out[before].payload, &e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	for _, c := range []struct {
		name, body, code, id string
		set                  Set
	}{
		{"no such file", `{"request_id":"e1","file":"nope.bin","chunk":0}`, "not_found", "e1", Firmware},
		{"path as name", `{"request_id":"e2","file":"../x.bin","chunk":0}`, "bad_request", "e2", Firmware},
		{"chunk past the end", `{"request_id":"e3","file":"x.bin","chunk":2}`, "bad_request", "e3", Firmware},
		{"not json", `hello`, "bad_request", "", Path},
		{"bad request id", `{"request_id":"a b","file":"x.bin","chunk":0}`, "bad_request", "", Path},
	} {
		e := ask(c.set, c.body)
		if e.Error.Code != c.code || e.RequestID != c.id || e.Error.Message == "" {
			t.Errorf("%s: %+v", c.name, e)
		}
	}
	// A path id that is not in the table, or a name that is not "<id>.json", is not_found.
	for _, file := range []string{"nope.json", "x.bin", "x"} {
		if e := ask(Path, `{"request_id":"e4","file":"`+file+`","chunk":0}`); e.Error.Code != "not_found" {
			t.Errorf("path file %s: %+v", file, e)
		}
	}
	if e := ask(Path, `{"request_id":"e5","file":"x.json","chunk":1}`); e.Error.Code != "bad_request" {
		t.Errorf("path chunk past the end: %+v", e)
	}
	// A firmware file is "<version>.bin" only.
	for _, file := range []string{"x", "x.json"} {
		if e := ask(Firmware, `{"request_id":"e6","file":"`+file+`","chunk":0}`); e.Error.Code != "not_found" {
			t.Errorf("firmware file %s: %+v", file, e)
		}
	}
}

// One request is open per topic set: while the first is being answered, the
// newest one on the same set waits, and another set is answered side by side.
func TestOneRequestPerTopicSet(t *testing.T) {
	pub := &fakePub{hold: make(chan struct{}), seen: make(chan struct{}, 8)}
	h, _ := setup(t, pub)
	ctx := context.Background()
	body := []byte(`{"request_id":"q","file":"x.bin","chunk":0}`)

	var wg sync.WaitGroup
	run := func(set Set) {
		wg.Add(1)
		go func() { defer wg.Done(); h.handle(ctx, set, "m1", body) }()
	}
	run(Path)
	run(Firmware) // another set, same device: not blocked
	for range 2 {
		select {
		case <-pub.seen:
		case <-time.After(5 * time.Second):
			t.Fatal("the two sets were not answered side by side")
		}
	}
	// More requests on a busy set wait. The newest one replaces the others.
	for _, id := range []string{"old", "newest"} {
		h.handle(ctx, Path, "m1", []byte(`{"request_id":"`+id+`","file":"x.json","chunk":0}`))
	}
	select {
	case <-pub.seen:
		t.Fatal("a second request on the same set was answered")
	default:
	}
	// Another device is not blocked either.
	run2 := make(chan struct{})
	go func() { h.handle(ctx, Path, "m2", body); close(run2) }()
	select {
	case <-pub.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("another device was blocked")
	}
	close(pub.hold)
	wg.Wait()
	<-run2
	var chunks []chunk.Frame
	for _, m := range pub.sent() {
		if m.device == "m1" && m.suffix == Path.Chunk() {
			f, err := chunk.Parse(m.payload)
			if err != nil {
				t.Fatal(err)
			}
			chunks = append(chunks, f)
		}
	}
	if len(chunks) != 1 || chunks[0].IDHash != chunk.RequestIDHash("newest") {
		t.Fatalf("the request that waited: %d answers", len(chunks))
	}
	// Once answered, the set takes the next request.
	pub.hold = nil
	before := len(pub.sent())
	h.handle(ctx, Path, "m1", body)
	if len(pub.sent()) != before+1 {
		t.Fatal("the set did not take a request after the first was answered")
	}
}

func TestPathChunks(t *testing.T) {
	doc := bytes.Repeat([]byte("p"), 9000)
	svc := &Service{path: fakePaths{"j-1": doc}.get}
	var got []byte
	for i := uint32(0); i < 3; i++ {
		meta, chunk, err := svc.ReadChunk(context.Background(), Path, "j-1.json", i)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Size != 9000 || meta.Chunks != 3 || meta.Sum != sha256.Sum256(doc) {
			t.Fatalf("meta %+v", meta)
		}
		got = append(got, chunk...)
	}
	if !bytes.Equal(got, doc) {
		t.Fatal("chunks do not add up to the file")
	}
	if _, _, err := svc.ReadChunk(context.Background(), Path, "j-1.json", 3); err != ErrBadIndex {
		t.Fatalf("past the end: %v", err)
	}
}
