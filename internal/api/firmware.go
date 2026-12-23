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

// FirmwareDownload is how far a mower is with a firmware file: the answer to
// GET /api/firmware/downloads/{name}. The protocol has no message for it, so it
// is the last part that the server sent.
type FirmwareDownload struct {
	Version string `json:"version"`
	// The end of the last part, in bytes. A mower that starts again begins at 0.
	Sent int64 `json:"sent"`
	Size int64 `json:"size"`
	// When the server sent it. Before the command ota: it belongs to an earlier update.
	SentAt time.Time `json:"sent_at"`
	// Seconds since then, on the clock of the server.
	Idle int64 `json:"idle"`
}
