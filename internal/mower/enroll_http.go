package mower

import (
	"net/http"
	"strings"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/clientip"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/httpx"
)

// maxEnrollBody is enough for every body here: a certificate request has at
// most 2048 characters.
const maxEnrollBody = 16 << 10

// enrollRoutes registers the one-time codes. The two public routes are for a mower that has no certificate yet.
func (s *Service) enrollRoutes(r *httpx.Router) {
	r.Public().HandleFunc("POST /api/mower-codes", s.handleAskCode)
	r.Public().HandleFunc("POST /api/mower-codes/collect", s.handleCollect)
	p := r.Protected()
	p.HandleFunc("POST /api/mower-codes/lookup", s.handleLookup)
	p.HandleFunc("POST /api/mower-codes/approve", s.handleApprove)
}

// The bodies of the mower (wiki Mower-Protocol §18.3, §18.4). They are not in
// internal/api, because the app does not use them.
type (
	askRequest struct {
		CSR string `json:"csr"`
	}
	askAnswer struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		Link       string `json:"link"`
		ExpiresIn  int    `json:"expires_in"`
		Interval   int    `json:"interval"`
	}
	collectRequest struct {
		DeviceCode string `json:"device_code"`
	}
	collectWaiting struct {
		State string `json:"state"`
	}
	// mowerCertificates has a private key in LinkCert. Never log it.
	mowerCertificates struct {
		Name      string `json:"name"`
		LoginCert string `json:"login_cert"`
		LinkCert  string `json:"link_cert"`
	}
)

func (s *Service) handleAskCode(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := s.budget(s.enroll.asks, clientip.Of(r)); err != nil {
		httpx.WriteError(w, err)
		return
	}
	var body askRequest
	if e := httpx.ReadJSONLimit(w, r, &body, maxEnrollBody); e != nil {
		httpx.WriteError(w, e)
		return
	}
	device, user, err := s.askCode(r.Context(), body.CSR)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	user = user[:codeLength/2] + "-" + user[codeLength/2:]
	httpx.WriteJSON(w, http.StatusOK, askAnswer{
		DeviceCode: device, UserCode: user,
		// CheckOrigin let only our own address through.
		Link:      strings.ToLower(r.Header.Get("Origin")) + "/approve#" + user,
		ExpiresIn: int(codeValidity.Seconds()), Interval: int(collectInterval.Seconds()),
	})
}

func (s *Service) handleCollect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := s.budget(s.enroll.collects, clientip.Of(r)); err != nil {
		httpx.WriteError(w, err)
		return
	}
	var body collectRequest
	if e := httpx.ReadJSONLimit(w, r, &body, maxEnrollBody); e != nil {
		httpx.WriteError(w, e)
		return
	}
	certs, ok, err := s.collect(r.Context(), body.DeviceCode)
	switch {
	case err != nil:
		httpx.WriteError(w, err)
	case !ok:
		httpx.WriteJSON(w, http.StatusAccepted, collectWaiting{State: "waiting"})
	default:
		httpx.WriteJSON(w, http.StatusOK, certs)
	}
}

func (s *Service) handleLookup(w http.ResponseWriter, r *http.Request) {
	var body api.MowerCodeLookup
	if e := httpx.ReadJSONLimit(w, r, &body, maxEnrollBody); e != nil {
		httpx.WriteError(w, e)
		return
	}
	user, _ := core.UserFrom(r.Context())
	_, c, err := s.findTyped(r.Context(), body.Code, user, clientip.Of(r))
	var out api.MowerCodeStatus
	if err == nil {
		out, err = s.codeStatus(r.Context(), c)
	}
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (s *Service) handleApprove(w http.ResponseWriter, r *http.Request) {
	var body api.MowerCodeApproval
	if e := httpx.ReadJSONLimit(w, r, &body, maxEnrollBody); e != nil {
		httpx.WriteError(w, e)
		return
	}
	user, _ := core.UserFrom(r.Context())
	out, err := s.approve(r.Context(), body, user, clientip.Of(r))
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
