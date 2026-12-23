// Package transfer serves files to the mowers as MQTT chunks (wiki
// Mower-Protocol §12): firmware images and path files.
//
// The mower checks the image and the path file itself. This domain
// only reads a file, splits it into 4096-byte chunks and builds the binary
// frame. The firmware set (fw) is the firmware_images table, the path set
// (path) the paths table; a request on one set can only reach that set's files.
// The topic layout and the byte layout are the contract; the server's side is
// in wiki Server-App, "Chunk transfer".
//
// Files: service.go (names and chunks), store.go (all SQL), mqtt.go (the device
// payloads, the topic sets and the request handler), firmware.go (upload, list
// and delete of the versions), image.go (what an image must be), releases.go
// (the releases on GitHub), update.go (a script updates a mower).
package transfer

import (
	"errors"
	"regexp"

	"github.com/rmx-lt/rmx-server-app/internal/chunk"
)

const (
	// MaxPathBytes is the largest path file (1 MiB, §11).
	MaxPathBytes int64 = 1 << 20
	// MaxFileNameLen bounds a file name (§12).
	MaxFileNameLen = 128
)

// fileName is the only accepted file name: 1 to 128 characters of
// [A-Za-z0-9._-]. Slashes and backslashes cannot match, so it is never a path.
var fileName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

var (
	// ErrBadName is a file name that is not allowed.
	ErrBadName = errors.New("bad file name")
	// ErrNotFound is a name that is not a stored file of the set.
	ErrNotFound = errors.New("file not found")
	// ErrTooLarge is a file over the set's size limit.
	ErrTooLarge = errors.New("file is too large")
	// ErrBadIndex is a chunk number at or past the chunk count.
	ErrBadIndex = errors.New("chunk number is past the end")
)

// ValidFileName reports whether name is an allowed file name: 1 to 128
// characters of [A-Za-z0-9._-], and not "." or "..".
func ValidFileName(name string) bool {
	return len(name) <= MaxFileNameLen && name != "." && name != ".." && fileName.MatchString(name)
}

// Meta describes one file.
type Meta struct {
	Name   string
	Size   int64
	Chunks uint32
	Sum    [32]byte
}

// sliceChunk is chunk index of an in-memory file (a stored path).
func sliceChunk(name string, doc []byte, sum [32]byte, index uint32) (Meta, []byte, error) {
	meta := Meta{Name: name, Size: int64(len(doc)), Chunks: chunk.Count(int64(len(doc))), Sum: sum}
	if index >= meta.Chunks {
		return meta, nil, ErrBadIndex
	}
	start := min(int64(index)*chunk.Bytes, int64(len(doc)))
	end := min(start+chunk.Bytes, int64(len(doc)))
	return meta, doc[start:end:end], nil
}
