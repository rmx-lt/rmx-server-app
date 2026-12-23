package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/chunk"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/db"
	"github.com/rmx-lt/rmx-server-app/internal/mqtt"
)

// Set is one of the two topic sets of wiki Mower-Protocol §12: the topic
// prefix below <prefix>/<device>/. Requests come on "<set>/req", chunks go
// out on "<set>/chunk", errors on "<set>/res".
type Set string

const (
	Firmware Set = "fw"
	Path     Set = "path"
)

// Sets lists the sets.
var Sets = []Set{Firmware, Path}

// Request is the suffix of the topic the mower asks on.
func (s Set) Request() string { return string(s) + "/req" }

// Chunk is the suffix of the topic the chunks go out on.
func (s Set) Chunk() string { return string(s) + "/chunk" }

// Response is the suffix of the topic errors go out on.
func (s Set) Response() string { return string(s) + "/res" }

// MaxRequestBytes bounds a request: a JSON message is at most 4096 bytes (§4).
const MaxRequestBytes = 4096

// Request is a request after it has been checked (§12.1).
type Request struct {
	RequestID string
	File      string
	Chunk     uint32
}

// ParseRequest checks a request body. The string is a client-facing reason;
// it is empty when the request is usable. The returned Request carries the
// request id whenever that was valid, so the error can echo it.
func ParseRequest(body []byte) (Request, string) {
	if len(body) > MaxRequestBytes {
		return Request{}, "request is too large"
	}
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return Request{}, "request is not valid JSON"
	}
	if dec.More() {
		return Request{}, "request is not valid JSON"
	}
	var req Request
	if v, ok := raw["request_id"]; ok {
		if err := json.Unmarshal(v, &req.RequestID); err != nil {
			return Request{}, "request_id must be a string"
		}
	}
	if !core.ValidID(req.RequestID) {
		return Request{}, "request_id must be 1 to 64 characters of letters, digits, _ and -"
	}
	if v, ok := raw["file"]; ok {
		if err := json.Unmarshal(v, &req.File); err != nil {
			return Request{RequestID: req.RequestID}, "file must be a string"
		}
	}
	if !ValidFileName(req.File) {
		return Request{RequestID: req.RequestID}, "file must be 1 to 128 characters of letters, digits, . _ and -"
	}
	v, ok := raw["chunk"]
	if !ok {
		return Request{RequestID: req.RequestID}, "chunk is required"
	}
	n, msg := parseChunk(v)
	if msg != "" {
		return Request{RequestID: req.RequestID}, msg
	}
	req.Chunk = n
	return req, ""
}

func parseChunk(v json.RawMessage) (uint32, string) {
	s := bytes.TrimSpace(v)
	if len(s) == 0 || s[0] < '0' || s[0] > '9' {
		return 0, "chunk must be an integer from 0"
	}
	i, err := strconv.ParseUint(string(s), 10, 32)
	if err != nil {
		return 0, "chunk must be an integer from 0"
	}
	return uint32(i), ""
}

// ---- The service ---------------------------------------------------------------

// Service serves the two sets of files and keeps the firmware versions.
type Service struct {
	pool *db.Pool
	// key is the SHA-256 of the public key of the images; nil refuses every upload.
	key *[32]byte
	// inUse lists the versions that must stay: a mower runs them or updates to them.
	inUse     func(context.Context) ([]string, error)
	uploading sync.Mutex
	downloads downloads

	// path returns the stored file of a path id and its SHA-256, or ErrNotFound.
	path func(ctx context.Context, id string) ([]byte, [32]byte, error)
	// firmware returns one chunk of a version, or ErrNotFound.
	firmware func(ctx context.Context, version string, index uint32) (Meta, []byte, error)
}

// New returns a Service on the pool. key is the SHA-256 of the public key of
// the images, or nil; inUse lists the versions that must not be deleted.
func New(pool *db.Pool, key *[32]byte, inUse func(context.Context) ([]string, error)) *Service {
	return &Service{
		pool: pool, key: key, inUse: inUse,
		path: func(ctx context.Context, id string) ([]byte, [32]byte, error) { return getPath(ctx, pool, id) },
		firmware: func(ctx context.Context, version string, index uint32) (Meta, []byte, error) {
			return firmwareChunk(ctx, pool, version, index)
		},
	}
}

// ReadChunk returns chunk index of file in set, and the file's description.
// A path file is "<path id>.json", a firmware image "<version>.bin".
func (s *Service) ReadChunk(ctx context.Context, set Set, file string, index uint32) (Meta, []byte, error) {
	if !ValidFileName(file) {
		return Meta{}, nil, ErrBadName
	}
	if set == Path {
		id, ok := strings.CutSuffix(file, ".json")
		if !ok {
			return Meta{}, nil, ErrNotFound
		}
		doc, sum, err := s.path(ctx, id)
		if err != nil {
			return Meta{}, nil, err
		}
		return sliceChunk(file, doc, sum, index)
	}
	version, ok := strings.CutSuffix(file, ".bin")
	if !ok {
		return Meta{}, nil, ErrNotFound
	}
	return s.firmware(ctx, version, index)
}

// ---- The request handler --------------------------------------------------------

// publisher is the part of *mqtt.Client the handler uses.
type publisher interface {
	Publish(ctx context.Context, device core.DeviceID, suffix string, payload []byte) error
}

// RegisterMQTT routes the requests of the two sets (<set>/req) to svc. The
// sets are served side by side: each request runs on its own, so a path file
// and a firmware image download at the same time.
func RegisterMQTT(c *mqtt.Client, svc *Service) {
	h := &mqttHandler{pub: c, svc: svc}
	for _, set := range Sets {
		c.Handle(set.Request(), func(ctx context.Context, device core.DeviceID, payload []byte) {
			h.handle(ctx, set, device, payload)
		})
	}
}

type mqttHandler struct {
	pub  publisher
	svc  *Service
	gate gate
}

type gateKey struct {
	device core.DeviceID
	set    Set
}

// gate answers one request per device and topic set at a time (§12.4: a mower
// has one request open per set). The mower can ask for the next chunk before
// the broker confirmed the last one to us, so one request waits. A newer one
// replaces it: the mower gave the older one up.
type gate struct {
	mu   sync.Mutex
	busy map[gateKey][]byte // the waiting request, or nil
}

// downloads has the last firmware part that went to each mower. It is only in
// memory: after a restart of the server, the next part brings it back.
type downloads struct {
	mu   sync.Mutex
	last map[core.DeviceID]api.FirmwareDownload
}

func (d *downloads) sent(device core.DeviceID, part api.FirmwareDownload) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last == nil {
		d.last = map[core.DeviceID]api.FirmwareDownload{}
	}
	d.last[device] = part
}

func (d *downloads) get(device core.DeviceID) (api.FirmwareDownload, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	part, ok := d.last[device]
	part.Idle = int64(time.Since(part.SentAt).Seconds())
	return part, ok
}

// acquire reports whether the caller handles payload now. If not, payload waits
// for the one who does.
func (g *gate) acquire(k gateKey, payload []byte) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy == nil {
		g.busy = map[gateKey][]byte{}
	}
	if _, ok := g.busy[k]; ok {
		g.busy[k] = payload
		return false
	}
	g.busy[k] = nil
	return true
}

// next returns the request that waits. Without one it ends the turn of the caller.
func (g *gate) next(k gateKey) ([]byte, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	payload := g.busy[k]
	if payload == nil {
		delete(g.busy, k)
		return nil, false
	}
	g.busy[k] = nil
	return payload, true
}

func (h *mqttHandler) handle(ctx context.Context, set Set, device core.DeviceID, payload []byte) {
	k := gateKey{device, set}
	if !h.gate.acquire(k, payload) {
		return
	}
	for more := true; more; payload, more = h.gate.next(k) {
		h.answer(ctx, set, device, payload)
	}
}

func (h *mqttHandler) answer(ctx context.Context, set Set, device core.DeviceID, payload []byte) {
	req, msg := ParseRequest(payload)
	if msg != "" {
		h.publishError(ctx, set, device, req.RequestID, api.CodeBadRequest, msg)
		return
	}
	meta, data, err := h.svc.ReadChunk(ctx, set, req.File, req.Chunk)
	if err != nil {
		h.publishFailure(ctx, set, device, req.RequestID, err)
		return
	}
	frame, err := chunk.Encode(chunk.Frame{
		ChunkIndex: req.Chunk, ChunkCount: meta.Chunks, FileSize: uint32(meta.Size),
		RequestID: req.RequestID, SHA256: meta.Sum, Payload: data,
	})
	if err != nil {
		slog.Error("encoding a chunk failed", "set", string(set), "error", err)
		h.publishError(ctx, set, device, req.RequestID, api.CodeInternal, "internal error")
		return
	}
	if err := h.pub.Publish(ctx, device, set.Chunk(), frame); err != nil {
		slog.Warn("chunk publish failed", "set", string(set), "error", err)
		return
	}
	if set == Firmware {
		h.svc.downloads.sent(device, api.FirmwareDownload{
			Version: strings.TrimSuffix(req.File, ".bin"),
			Sent:    int64(req.Chunk)*chunk.Bytes + int64(len(data)), Size: meta.Size, SentAt: time.Now(),
		})
	}
}

func (h *mqttHandler) publishFailure(ctx context.Context, set Set, device core.DeviceID, requestID string, err error) {
	code, msg := api.CodeInternal, "internal error"
	switch {
	case errors.Is(err, ErrBadName):
		code, msg = api.CodeBadRequest, "file name is not allowed"
	case errors.Is(err, ErrNotFound):
		code, msg = api.CodeNotFound, "no such file"
	case errors.Is(err, ErrBadIndex):
		code, msg = api.CodeBadRequest, "chunk is past the end of the file"
	default:
		slog.Error("transfer request failed", "set", string(set), "error", err, "device", string(device))
	}
	h.publishError(ctx, set, device, requestID, code, msg)
}

func (h *mqttHandler) publishError(ctx context.Context, set Set, device core.DeviceID, requestID string, code api.ErrorCode, message string) {
	var body chunk.ErrorMessage
	body.RequestID = requestID
	body.Error.Code = string(code)
	body.Error.Message = message
	out, err := json.Marshal(body)
	if err != nil {
		slog.Error("encoding a transfer error failed", "error", err)
		return
	}
	if err := h.pub.Publish(ctx, device, set.Response(), out); err != nil {
		slog.Warn("transfer error publish failed", "set", string(set), "error", err)
	}
}
