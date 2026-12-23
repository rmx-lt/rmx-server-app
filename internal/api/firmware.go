package api

import "time"

// Firmware versions of the mower's autopilot (wiki Server-App, "Firmware versions").

// FirmwareVersion is one stored image, without its bytes.
type FirmwareVersion struct {
	Version string `json:"version"`
	// In bytes; the parameter size of the command ota.
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Notes  string `json:"notes"`

	UploadedAt time.Time `json:"uploaded_at"`
	// The user, or "<name> (token)" for a script.
	UploadedBy string `json:"uploaded_by"`
}

// FirmwareList is the answer to GET /api/firmware.
type FirmwareList struct {
	// Newest upload first.
	Versions []FirmwareVersion `json:"versions"`
}
