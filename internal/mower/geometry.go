package mower

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sync"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/httpx"
)

// The geometry of each mower (wiki Mower-Protocol §8). The values are constants
// of the firmware, so the server asks once per firmware version, as a state
// arrives. Firmware that does not know the command gives default values, which
// a user can edit.

// Where the geometry of a mower comes from.
const (
	fromMower   = "mower"
	fromDefault = "default"
)

const (
	// maxMetres is the limit of every number: no mower is larger.
	maxMetres = 5
	maxBlades = 16
)

// defaultGeometry holds the values of the only mower that exists (wiki
// Mower-Hardware, "Geometry").
var defaultGeometry = api.Geometry{
	Outline: [][]float64{{-0.15, 0.1375}, {-0.15, -0.1375}, {0.205, -0.1375}, {0.2675, -0.2}, {0.3675, -0.2},
		{0.43, -0.1375}, {0.43, 0.1375}, {0.3675, 0.2}, {0.2675, 0.2}, {0.205, 0.1375}},
	Wheels:   api.GeometryWheels{TrackWidth: 0.375, Diameter: 0.3, Width: 0.05},
	Antenna:  []float64{0.18, 0},
	Blades:   []api.GeometryBlade{{Centre: []float64{0.18, 0}, Diameter: 0.22}},
	CutWidth: 0.22,
}

// checkGeometry says what is wrong with a geometry.
func checkGeometry(g api.Geometry) error {
	point := func(p []float64) bool {
		return len(p) == 2 && math.Abs(p[0]) <= maxMetres && math.Abs(p[1]) <= maxMetres
	}
	size := func(v float64) bool { return v > 0 && v <= maxMetres }
	switch {
	case len(g.Outline) < 3 || len(g.Outline) > 32 || slices.ContainsFunc(g.Outline, func(p []float64) bool { return !point(p) }):
		return errors.New("outline must have 3 to 32 points [x, y] in metres, each number from -5 to 5")
	case !size(g.Wheels.TrackWidth) || !size(g.Wheels.Diameter) || !size(g.Wheels.Width):
		return errors.New("wheels needs track_width, diameter and width in metres, above 0 and at most 5")
	case !point(g.Antenna):
		return errors.New("antenna must be a point [x, y] in metres, each number from -5 to 5")
	case len(g.Blades) < 1 || len(g.Blades) > maxBlades ||
		slices.ContainsFunc(g.Blades, func(b api.GeometryBlade) bool { return !point(b.Centre) || !size(b.Diameter) }):
		return errors.New("blades needs 1 to 16 blades, each with a centre [x, y] and a diameter above 0, in metres")
	case !size(g.CutWidth):
		return errors.New("cut_width must be above 0 and at most 5 metres")
	}
	return nil
}

// ParseGeometry checks the result of the command geometry.
func ParseGeometry(result []byte) (api.Geometry, error) {
	var g api.Geometry
	if err := decodeObject(result, &g); err != nil {
		return g, err
	}
	return g, checkGeometry(g)
}

// syncGeometry asks a mower whose state st just arrived for its geometry, when
// the server does not have the one of its firmware.
func (s *Service) syncGeometry(ctx context.Context, device core.DeviceID, st State) {
	if s.pub == nil || (st.Protocol != "" && !ProtocolSupported(st.Protocol)) {
		return
	}
	have, err := getGeometry(ctx, s.pool, device)
	if err != nil && !errors.Is(err, errNoGeometry) {
		slog.Error("reading the geometry failed", "device", string(device), "error", err)
		return
	}
	if err == nil && (st.Firmware == "" || have.Firmware == st.Firmware) || !s.geometry.open(device, st.Firmware) {
		return
	}
	hook := func(a Ack) {
		if a.Final() {
			defer s.geometry.close(device, st.Firmware)
		}
		var err error
		switch {
		case a.State == "accepted":
			return
		case a.State == "done":
			var g api.Geometry
			if g, err = ParseGeometry(a.Result); err != nil {
				slog.Warn("a mower gave a geometry that does not follow the contract", "device", string(device), "reason", err)
				return
			}
			err = saveMowerGeometry(s.runCtx(), s.pool, device, g, st.Firmware, s.now())
		case a.Error == errUnknownCmd:
			err = saveDefaultGeometry(s.runCtx(), s.pool, device, defaultGeometry, st.Firmware, s.now())
		default:
			return // asked again at the next state
		}
		if err != nil {
			slog.Error("storing the geometry failed", "device", string(device), "error", err)
			return
		}
		s.changed(device, "geometry")
	}
	if _, err := s.dispatch(ctx, outgoing{device: device, cmd: "geometry", persist: true, hook: hook}); err != nil {
		slog.Error("asking for the geometry failed", "device", string(device), "error", err)
		s.geometry.close(device, st.Firmware)
	}
}

// questions holds the firmware of each mower that is asked for its geometry
// now. A command always ends, also without an answer, so an entry never stays.
type questions struct {
	mu   sync.Mutex
	asks map[core.DeviceID]string
}

// open notes a question, or reports false when it is open already.
func (q *questions) open(device core.DeviceID, firmware string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if f, ok := q.asks[device]; ok && f == firmware {
		return false
	}
	if q.asks == nil {
		q.asks = map[core.DeviceID]string{}
	}
	q.asks[device] = firmware
	return true
}

func (q *questions) close(device core.DeviceID, firmware string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.asks[device] == firmware {
		delete(q.asks, device)
	}
}

// Geometry returns the geometry of a device.
func (s *Service) Geometry(ctx context.Context, name string) (api.DeviceGeometry, error) {
	id, err := s.knownDevice(ctx, name)
	if err != nil {
		return api.DeviceGeometry{}, err
	}
	g, err := getGeometry(ctx, s.pool, id)
	if errors.Is(err, errNoGeometry) {
		return g, apperr.NotFound("the mower did not give its geometry yet")
	}
	if err != nil {
		return g, apperr.DB(err)
	}
	return g, nil
}

// EditGeometry replaces the default values of a device.
func (s *Service) EditGeometry(ctx context.Context, user core.CurrentUser, name string, g api.Geometry) (api.DeviceGeometry, error) {
	if err := checkGeometry(g); err != nil {
		return api.DeviceGeometry{}, apperr.BadRequest("%v", err)
	}
	if _, err := s.Geometry(ctx, name); err != nil {
		return api.DeviceGeometry{}, err
	}
	id := core.DeviceID(name) // Geometry checked it
	edited, err := editGeometry(ctx, s.pool, id, g, user.Username, s.now())
	if err != nil {
		return api.DeviceGeometry{}, apperr.DB(err)
	}
	if !edited {
		return api.DeviceGeometry{}, apperr.Conflict("the values come from the mower, so they can not be edited")
	}
	s.changed(id, "geometry")
	return s.Geometry(ctx, name)
}

func (s *Service) handleGeometry(w http.ResponseWriter, r *http.Request) {
	g, err := s.Geometry(r.Context(), r.PathValue("name"))
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, g)
}

func (s *Service) handleEditGeometry(w http.ResponseWriter, r *http.Request) {
	var req api.Geometry
	if err := httpx.ReadJSON(w, r, &req); err != nil {
		httpx.WriteError(w, err)
		return
	}
	user, _ := core.UserFrom(r.Context())
	g, err := s.EditGeometry(r.Context(), user, r.PathValue("name"), req)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, g)
}

func geometryDoc(g api.Geometry) []byte {
	b, _ := json.Marshal(g)
	return b
}
