package api

import (
	"log/slog"
	"time"
)

// The bodies of the app for a mower that asks for its certificates with a
// one-time code (wiki Server-App, "Certificates by one-time code"). The bodies
// of the mower itself are in internal/mower/enroll_http.go.

// MowerCodeLookup is the body of POST /api/mower-codes/lookup. The code is
// never in a path, because the proxy logs these.
type MowerCodeLookup struct {
	// Code is what the person typed: upper or lower case, with or without "-" and spaces.
	Code string `json:"code"`
}

// String and LogValue keep the code out of log lines.
func (MowerCodeLookup) String() string { return "MowerCodeLookup(..)" }

// GoString is what %#v prints.
func (r MowerCodeLookup) GoString() string { return r.String() }

// LogValue is what slog prints.
func (r MowerCodeLookup) LogValue() slog.Value { return slog.StringValue(r.String()) }

// MowerCodeApproval is the body of POST /api/mower-codes/approve.
type MowerCodeApproval struct {
	Code string `json:"code"`
	// Name of the mower: 1-32 characters of [a-z0-9-], not "-" at the ends.
	Name string `json:"name"`
}

// String and LogValue keep the code out of log lines.
func (r MowerCodeApproval) String() string { return "MowerCodeApproval(" + r.Name + ")" }

// GoString is what %#v prints.
func (r MowerCodeApproval) GoString() string { return r.String() }

// LogValue is what slog prints.
func (r MowerCodeApproval) LogValue() slog.Value { return slog.StringValue(r.String()) }

// MowerCodeState says how far a code is.
type MowerCodeState string

const (
	// CodeWaiting: nobody approved it yet.
	CodeWaiting MowerCodeState = "waiting"
	// CodeApproved: the mower did not collect its certificates yet.
	CodeApproved MowerCodeState = "approved"
	// CodeCollected: the mower has its certificates and did not log in with them yet.
	CodeCollected MowerCodeState = "collected"
	// CodeInUse: the mower logged in with the new certificate.
	CodeInUse MowerCodeState = "in_use"
)

// MowerCodeStatus is the answer to a look-up and to an approval.
type MowerCodeStatus struct {
	State MowerCodeState `json:"state"`
	// Until is when the code ends: for the approval, then for the mower to collect.
	Until time.Time `json:"until"`
	// Name is the name that a person chose, null while waiting.
	Name *string `json:"name"`
	// CertUntil is when the login certificate ends, null while waiting.
	CertUntil *time.Time `json:"cert_until"`
	// Names are the names the server can approve: those with a certificate of
	// the direct link.
	Names []MowerNameOption `json:"names"`
}

// MowerNameOption is a name that a person can choose for a mower.
type MowerNameOption struct {
	Name string `json:"name"`
	// CertUntil is when the login certificate that this server gave for the
	// name ends, null without one. Not null: an approval replaces it.
	CertUntil *time.Time `json:"cert_until"`
}

// DeviceCACertificate is the answer to PUT /api/device-ca/certificate: the
// signing certificate that the server uses now.
type DeviceCACertificate struct {
	Subject string `json:"subject"`
	// Until is when it ends. No login certificate is valid longer.
	Until time.Time `json:"until"`
}
