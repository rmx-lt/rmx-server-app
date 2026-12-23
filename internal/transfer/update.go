package transfer

import (
	"context"
	"errors"
	"net/http"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/httpx"
)

// A script with an upload token updates a mower and follows the update (wiki
// Server-App, "Update from a script").

// Mowers is what this domain needs from the mowers.
type Mowers interface {
	// FirmwareInUse lists the versions that must stay: a mower runs them or updates to them.
	FirmwareInUse(ctx context.Context) ([]string, error)
	// StartUpdate sends the command ota, if the mower can update now.
	StartUpdate(ctx context.Context, user core.CurrentUser, mower, version string, size int64) error
	// NewestUpdate is what a mower runs, and its newest update; nil for none.
	NewestUpdate(ctx context.Context, mower string) (online bool, running *string, newest *core.Update, err error)
}

func (s *Service) handleStartUpdate(w http.ResponseWriter, r *http.Request) {
	var body api.FirmwareUpdateRequest
	if e := httpx.ReadJSON(w, r, &body); e != nil {
		httpx.WriteError(w, e)
		return
	}
	size, err := firmwareSize(r.Context(), s.pool, body.Version)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, apperr.NotFound("no version %s", body.Version))
		return
	}
	if err != nil {
		httpx.WriteError(w, apperr.DB(err))
		return
	}
	user, _ := core.UserFrom(r.Context())
	if err := s.mowers.StartUpdate(r.Context(), user, body.Mower, body.Version, size); err != nil {
		httpx.WriteError(w, err)
		return
	}
	s.writeUpdate(w, r, body.Mower)
}

func (s *Service) handleUpdate(w http.ResponseWriter, r *http.Request) {
	s.writeUpdate(w, r, r.PathValue("mower"))
}

func (s *Service) writeUpdate(w http.ResponseWriter, r *http.Request, mower string) {
	online, running, newest, err := s.mowers.NewestUpdate(r.Context(), mower)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	answer := api.MowerUpdate{Online: online, Running: running}
	if newest != nil {
		part, _ := s.downloads.get(core.DeviceID(mower))
		u := updateOf(*newest, part)
		answer.Update = &u
	}
	httpx.WriteJSON(w, http.StatusOK, answer)
}

// updateOf is how an update stands. part is the last part of a file that went to the mower.
func updateOf(newest core.Update, part api.FirmwareDownload) api.FirmwareUpdate {
	u := api.FirmwareUpdate{Version: newest.Version, State: "waiting", Error: newest.Error, Message: newest.Message}
	// The last part can be from an earlier update.
	if part.Version == u.Version && part.Size > 0 && !part.SentAt.Before(newest.StartedAt) {
		u.State, u.Percent = "downloading", part.Sent*100/part.Size
		if part.Sent == part.Size {
			u.State = "restarting"
		}
	}
	if newest.Done {
		u.State, u.Percent = "done", 100
	} else if !newest.Open {
		u.State = "failed"
	}
	return u
}
