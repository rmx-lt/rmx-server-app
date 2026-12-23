package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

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

// Service serves the two sets of files. Without a firmware directory every
// firmware request is not_found. The path set is read from the paths table.
type Service struct {
	firmware *Dir // nil: no firmware is served
	// path returns the stored file of a path id and its SHA-256, or ErrNotFound.
	path func(ctx context.Context, id string) ([]byte, [32]byte, error)
}

// Config names the firmware directory: FIRMWARE_DIR holds the images in the
// subdirectory "autopilot". Empty means that no firmware is served.
type Config struct {
	FirmwareDir string
}

// Open opens the firmware directory. A missing subdirectory is logged and no
// firmware is served; FIRMWARE_DIR itself must exist. Paths are read through
// paths.
func Open(cfg Config, paths db.DBTX) (*Service, error) {
	s := &Service{path: func(ctx context.Context, id string) ([]byte, [32]byte, error) {
		return getPath(ctx, paths, id)
	}}
	if cfg.FirmwareDir == "" {
		return s, nil
	}
	if _, err := os.Stat(cfg.FirmwareDir); err != nil {
		return nil, fmt.Errorf("FIRMWARE_DIR: %w", err)
	}
	path := filepath.Join(cfg.FirmwareDir, "autopilot")
	d, err := OpenDir(path, MaxFirmwareBytes)
	switch {
	case err == nil:
		s.firmware = d
		slog.Info("firmware directory ready", "dir", path)
	case errors.Is(err, os.ErrNotExist):
		slog.Warn("firmware directory is missing; no firmware is served", "dir", path)
	default:
		return nil, fmt.Errorf("firmware directory: %w", err)
	}
	return s, nil
}

// Close closes the firmware directory.
func (s *Service) Close() {
	if s.firmware != nil {
		_ = s.firmware.Close()
	}
}

// ReadChunk returns chunk index of file in set, and the file's description.
// A path file is "<path id>.json" in the paths table.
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
	if s.firmware == nil {
		return Meta{}, nil, ErrNotFound
	}
	return s.firmware.ReadChunk(file, index)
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

// gate allows one request per device and topic set at a time (§12.4: a mower
// has one request open per set). A second request that arrives before the
// first answer is published is ignored; the mower asks again after its timeout.
type gate struct {
	mu   sync.Mutex
	busy map[gateKey]struct{}
}

func (g *gate) acquire(id core.DeviceID, set Set) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy == nil {
		g.busy = map[gateKey]struct{}{}
	}
	k := gateKey{id, set}
	if _, ok := g.busy[k]; ok {
		return false
	}
	g.busy[k] = struct{}{}
	return true
}

func (g *gate) release(id core.DeviceID, set Set) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.busy, gateKey{id, set})
}

func (h *mqttHandler) handle(ctx context.Context, set Set, device core.DeviceID, payload []byte) {
	if !h.gate.acquire(device, set) {
		slog.Debug("ignoring a request while one is in flight", "device", string(device), "set", string(set))
		return
	}
	defer h.gate.release(device, set)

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
	case errors.Is(err, ErrTooLarge):
		code, msg = api.CodeInternal, "file is too large"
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
