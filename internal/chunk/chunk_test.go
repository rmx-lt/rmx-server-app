package chunk

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"
)

// The header is the one of wiki Mower-Protocol §12.2, byte for byte.
func TestFrameLayout(t *testing.T) {
	sum := sha256.Sum256([]byte("image"))
	frame, err := Encode(Frame{
		ChunkIndex: 1, ChunkCount: 3, FileSize: 9000,
		RequestID: "req-1", SHA256: sum, Payload: []byte("abc"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) != 64+3 {
		t.Fatalf("len %d", len(frame))
	}
	if !bytes.Equal(frame[0:4], []byte{0x52, 0x4D, 0x46, 0x57}) {
		t.Fatalf("magic %x", frame[0:4])
	}
	if frame[4] != 1 || frame[5] != 1 {
		t.Fatalf("version %d flags %d", frame[4], frame[5])
	}
	le := binary.LittleEndian
	for _, c := range []struct {
		name      string
		got, want uint64
	}{
		{"header length", uint64(le.Uint16(frame[6:8])), 64},
		{"chunk number", uint64(le.Uint32(frame[8:12])), 1},
		{"chunk count", uint64(le.Uint32(frame[12:16])), 3},
		{"file size", uint64(le.Uint32(frame[16:20])), 9000},
		{"chunk length", uint64(le.Uint16(frame[20:22])), 3},
		{"reserved", uint64(le.Uint16(frame[22:24])), 0},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	id := sha256.Sum256([]byte("req-1"))
	if !bytes.Equal(frame[24:32], id[:8]) {
		t.Error("request id hash is not the first 8 bytes of SHA-256 over the request id")
	}
	if !bytes.Equal(frame[32:64], sum[:]) {
		t.Error("file hash")
	}
	if string(frame[64:]) != "abc" {
		t.Error("chunk bytes")
	}

	got, err := Parse(frame)
	if err != nil || got.ChunkIndex != 1 || got.ChunkCount != 3 || got.FileSize != 9000 || got.SHA256 != sum || string(got.Payload) != "abc" {
		t.Fatalf("%v %+v", err, got)
	}
	for name, mutate := range map[string]func([]byte){
		"magic":    func(b []byte) { b[0] = 'X' },
		"version":  func(b []byte) { b[4] = 2 },
		"flags":    func(b []byte) { b[5] = 0 },
		"header":   func(b []byte) { b[6] = 65 },
		"length":   func(b []byte) { b[20] = 4 },
		"reserved": func(b []byte) { b[22] = 1 },
	} {
		bad := bytes.Clone(frame)
		mutate(bad)
		if _, err := Parse(bad); err == nil {
			t.Errorf("a frame with a wrong %s was accepted", name)
		}
	}
}
