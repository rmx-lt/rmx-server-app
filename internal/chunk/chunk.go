// Package chunk is the format of a file that crosses MQTT in chunks (wiki
// Mower-Protocol §12.2, §12.3): the binary frame of one chunk and the error
// answer. The server sends files to the mowers (transfer) and gets crash
// reports from them (mower) in the same format.
package chunk

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// Bytes is the size of every chunk but the last (§12.2).
	Bytes = 4096
	// maxBytes is what the uint16 chunk length of the header can hold.
	maxBytes = math.MaxUint16
	// Magic is the first four bytes of every chunk frame ("RMFW").
	Magic = "RMFW"
	// HeaderVersion is the only header version this server writes.
	HeaderVersion byte = 1
	// HeaderSize is the fixed header length, in bytes. The chunk starts here.
	HeaderSize = 64
	// FlagSHA256 means bytes 32:64 of the header are the whole-file SHA-256.
	FlagSHA256 byte = 1
)

// Count is how many chunks a file of size bytes splits into. An empty
// file is one chunk of length 0, so the mower still gets the header (and the
// SHA-256 of empty input).
func Count(size int64) uint32 {
	if size <= 0 {
		return 1
	}
	n := (size + Bytes - 1) / Bytes
	if n > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(n)
}

// RequestIDHash is the first 8 bytes of SHA-256 over the raw UTF-8 request id.
// The chunk header echoes it, so a mower can match a chunk to its request.
func RequestIDHash(requestID string) [8]byte {
	sum := sha256.Sum256([]byte(requestID))
	var out [8]byte
	copy(out[:], sum[:8])
	return out
}

// Frame is the fixed header in front of one chunk's raw bytes.
type Frame struct {
	ChunkIndex uint32
	ChunkCount uint32
	FileSize   uint32
	RequestID  string
	// IDHash is filled by Parse: the 8-byte request id hash from the header.
	IDHash  [8]byte
	SHA256  [32]byte
	Payload []byte
}

// Encode writes the version-1 header and the chunk (§12.2). A chunk
// longer than the uint16 length field holds is refused.
func Encode(f Frame) ([]byte, error) {
	if len(f.Payload) > maxBytes {
		return nil, fmt.Errorf("chunk is %d bytes, the header holds at most %d", len(f.Payload), maxBytes)
	}
	buf := make([]byte, HeaderSize+len(f.Payload))
	copy(buf[0:4], Magic)
	buf[4] = HeaderVersion
	buf[5] = FlagSHA256
	binary.LittleEndian.PutUint16(buf[6:8], HeaderSize)
	binary.LittleEndian.PutUint32(buf[8:12], f.ChunkIndex)
	binary.LittleEndian.PutUint32(buf[12:16], f.ChunkCount)
	binary.LittleEndian.PutUint32(buf[16:20], f.FileSize)
	binary.LittleEndian.PutUint16(buf[20:22], uint16(len(f.Payload)))
	// buf[22:24] stays 0 (reserved).
	hash := RequestIDHash(f.RequestID)
	copy(buf[24:32], hash[:])
	copy(buf[32:64], f.SHA256[:])
	copy(buf[HeaderSize:], f.Payload)
	return buf, nil
}

// Parse reads a frame this server would write, the way a mower does: it
// drops a frame whose fixed fields are wrong or whose length does not fit.
func Parse(b []byte) (Frame, error) {
	if len(b) < HeaderSize {
		return Frame{}, errors.New("frame is shorter than the header")
	}
	if string(b[0:4]) != Magic {
		return Frame{}, errors.New("frame magic is not RMFW")
	}
	if b[4] != HeaderVersion {
		return Frame{}, fmt.Errorf("frame version %d is not %d", b[4], HeaderVersion)
	}
	if b[5] != FlagSHA256 {
		return Frame{}, errors.New("frame flags are not the SHA-256 flag")
	}
	if binary.LittleEndian.Uint16(b[6:8]) != HeaderSize {
		return Frame{}, errors.New("frame header length is not 64")
	}
	n := binary.LittleEndian.Uint16(b[20:22])
	if len(b) != HeaderSize+int(n) {
		return Frame{}, errors.New("frame length does not match the chunk length")
	}
	if binary.LittleEndian.Uint16(b[22:24]) != 0 {
		return Frame{}, errors.New("frame reserved field is not 0")
	}
	var sum [32]byte
	copy(sum[:], b[32:64])
	var idHash [8]byte
	copy(idHash[:], b[24:32])
	return Frame{
		ChunkIndex: binary.LittleEndian.Uint32(b[8:12]),
		ChunkCount: binary.LittleEndian.Uint32(b[12:16]),
		FileSize:   binary.LittleEndian.Uint32(b[16:20]),
		IDHash:     idHash,
		SHA256:     sum,
		Payload:    append([]byte(nil), b[HeaderSize:]...),
	}, nil
}

// ErrorMessage is the JSON answer published on a set's res topic (§12.3).
type ErrorMessage struct {
	RequestID string `json:"request_id"`
	Error     struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}
