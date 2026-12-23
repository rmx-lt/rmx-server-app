package api

import "time"

// Logs and crash reports of a mower (wiki Mower-Protocol §19). The server
// removes the passwords and keys it can recognize before it stores them.

// MowerLogLine is one stored line of a mower's log.
type MowerLogLine struct {
	Boot int64 `json:"boot"`
	// The number of the line since that start of the mower, from 0.
	Line int64 `json:"line"`
	// Seconds since that start.
	Uptime float64   `json:"uptime"`
	Time   time.Time `json:"time"`
	// True when the mower had no clock and the server worked Time out.
	TimeEstimated bool `json:"time_estimated"`
	// "error", "warning", "info" or "debug".
	Level string `json:"level"`
	// The part of the firmware that wrote the line.
	Part string `json:"part"`
	Text string `json:"text"`
	// How many lines directly before this one, in the same start, the server does not have.
	MissingBefore int64 `json:"missing_before"`
}

// MowerLog is the answer to GET /api/devices/{name}/logs.
type MowerLog struct {
	// Oldest first.
	Lines []MowerLogLine `json:"lines"`
	// True when more lines matched than the limit allows; the newest are returned.
	Truncated bool `json:"truncated"`
}

// CrashReport is one crash report of a mower, without its bytes.
type CrashReport struct {
	// SHA-256 of the report on the mower; also its name. The stored file has
	// another one when SecretsRemoved is not 0.
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// The start of the SHA-256 of the ELF file of the firmware that crashed.
	ELFSHA256 string  `json:"elf_sha256"`
	Task      *string `json:"task"`
	Reason    *string `json:"reason"`
	// The start of the mower that first reported it, after the crash.
	Boot       int64     `json:"boot"`
	ReportedAt time.Time `json:"reported_at"`
	// When the server had the whole report; null while only the mower has it.
	ReceivedAt *time.Time `json:"received_at"`
	// How many places held a password, a key or an identity, and were overwritten with "*".
	SecretsRemoved int `json:"secrets_removed"`
}

// CrashReportList is the answer to GET /api/devices/{name}/crash-reports.
type CrashReportList struct {
	// Newest first.
	Reports []CrashReport `json:"reports"`
}
