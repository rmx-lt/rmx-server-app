package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/db"
	"github.com/rmx-lt/rmx-server-app/internal/httpx"
)

// The stored firmware versions: upload, list and delete.

const (
	// keepVersions is how many of the newest releases stay, and how many of the
	// newest builds of a developer.
	keepVersions = 10
	// uploadTime is how long one upload may take.
	uploadTime = 5 * time.Minute
	// maxNotes bounds the notes of a version, in characters.
	maxNotes = 2000
)

// Routes registers the firmware routes. requireToken lets a script in with an
// upload token.
func (s *Service) Routes(r *httpx.Router, requireToken func(http.Handler) http.Handler) {
	p := r.Protected()
	p.HandleFunc("GET /api/firmware", s.handleList)
	p.HandleFunc("GET /api/firmware/downloads/{name}", s.handleDownload)
	p.HandleFunc("POST /api/firmware", s.handleUpload)
	p.HandleFunc("DELETE /api/firmware/{version}", s.handleDelete)
	r.Public().Handle("POST /api/firmware/upload", requireToken(http.HandlerFunc(s.handleUpload)))
	r.Public().Handle("POST /api/firmware/update", requireToken(http.HandlerFunc(s.handleStartUpdate)))
	r.Public().Handle("GET /api/firmware/update/{mower}", requireToken(http.HandlerFunc(s.handleUpdate)))
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	list, err := listFirmware(r.Context(), s.pool)
	if err != nil {
		httpx.WriteError(w, apperr.DB(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, api.FirmwareList{Versions: list})
}

// handleDownload says how far a mower is with a firmware file; 204 if it fetched none.
func (s *Service) handleDownload(w http.ResponseWriter, r *http.Request) {
	device, ok := core.ParseDeviceID(r.PathValue("name"))
	if !ok {
		httpx.WriteError(w, apperr.NotFound("device not found"))
		return
	}
	d, ok := s.downloads.get(device)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, d)
}

// handleUpload stores the image in the body, with the notes in ?notes=.
func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request) {
	v, err := s.upload(w, r)
	if err != nil {
		slog.Warn("firmware upload refused", "error", err)
		httpx.WriteError(w, err)
		return
	}
	slog.Info("firmware uploaded", "version", v.Version, "size", v.Size, "by", v.UploadedBy)
	httpx.WriteJSON(w, http.StatusCreated, v)
}

func (s *Service) upload(w http.ResponseWriter, r *http.Request) (api.FirmwareVersion, error) {
	var none api.FirmwareVersion
	notes := strings.TrimSpace(r.URL.Query().Get("notes"))
	if !utf8.ValidString(notes) || strings.ContainsRune(notes, 0) || utf8.RuneCountInString(notes) > maxNotes {
		return none, apperr.BadRequest("notes must be a text of at most %d characters", maxNotes)
	}
	if r.ContentLength > MaxFirmwareBytes {
		return none, errTooBig()
	}
	// One at a time: an image is in memory two times while it is stored, and
	// the container has 64 MB.
	if !s.uploading.TryLock() {
		return none, &apperr.Error{Code: api.CodeTooManyRequests, Message: "another upload is running, try again", RetryAfter: 10}
	}
	defer s.uploading.Unlock()
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadTime)); err != nil {
		return none, apperr.Internal(err)
	}
	var buf bytes.Buffer
	buf.Grow(int(max(r.ContentLength, 0)) + bytes.MinRead)
	if _, err := buf.ReadFrom(http.MaxBytesReader(w, r.Body, MaxFirmwareBytes)); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return none, errTooBig()
		}
		return none, apperr.BadRequest("the upload broke off")
	}
	image := buf.Bytes()
	version, err := checkImage(image)
	if err != nil {
		return none, apperr.BadRequest("%v", err)
	}
	user, _ := core.UserFrom(r.Context())
	return s.store(r.Context(), version, image, notes, user.Username)
}

// store keeps a checked image, and deletes the versions that are too many. The
// caller holds s.uploading.
func (s *Service) store(ctx context.Context, version string, image []byte, notes, by string) (api.FirmwareVersion, error) {
	var none api.FirmwareVersion
	sum := sha256.Sum256(image)
	v := api.FirmwareVersion{
		Version: version, Size: int64(len(image)), SHA256: hex.EncodeToString(sum[:]), Notes: notes, UploadedBy: by,
	}
	used, err := s.mowers.FirmwareInUse(ctx)
	if err != nil {
		return none, apperr.DB(err)
	}
	err = db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		if err := insertFirmware(ctx, tx, &v, image, sum); err != nil {
			return err
		}
		return pruneFirmware(ctx, tx, keepVersions, used)
	})
	if errors.Is(err, errVersionExists) {
		return none, apperr.Conflict("the version %s exists already", version)
	}
	if err != nil {
		return none, apperr.DB(err)
	}
	return v, nil
}

func errTooBig() error {
	return apperr.BadRequest("the file is too large: the mower has room for %d bytes", MaxFirmwareBytes)
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.delete(r.Context(), r.PathValue("version")); err != nil {
		httpx.WriteError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) delete(ctx context.Context, version string) error {
	used, err := s.mowers.FirmwareInUse(ctx)
	if err != nil {
		return apperr.DB(err)
	}
	if slices.Contains(used, version) {
		return apperr.Conflict("a mower runs the version %s or updates to it", version)
	}
	found, err := deleteFirmware(ctx, s.pool, version)
	if err != nil {
		return apperr.DB(err)
	}
	if !found {
		return apperr.NotFound("no version %s", version)
	}
	return nil
}
