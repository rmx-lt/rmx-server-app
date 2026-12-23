package api

import (
	"encoding/json"
	"time"
)

// What the browser sends to a mower and what it sees back: commands (wiki
// Mower-Protocol §5, §8), live driving (§9), monitor streams (§15) and
// the correction caster (§13). Only the server publishes to the mower; these
// are the requests the server accepts for that.

// CommandState says where a command is. "sent": published, no ack yet (the
// server sends it again after 5 s, up to 3 times). "accepted": a
// long-running command is running. "done" and "failed" are the mower's final
// ack. "unknown": no ack came after the last resend, or the server restarted
// while the command was open; the outcome is read from the mower's state.
type CommandState string

const (
	CommandSent     CommandState = "sent"
	CommandAccepted CommandState = "accepted"
	CommandDone     CommandState = "done"
	CommandFailed   CommandState = "failed"
	CommandUnknown  CommandState = "unknown"
)

// CommandRequest is the body of POST /api/devices/{name}/commands.
type CommandRequest struct {
	// The command name of wiki Mower-Protocol §8, except the monitor
	// commands (WebSocket monitor_watch), ntrip_set / ntrip_clear (the
	// server sends those itself) and cert (only over the mower's Wi-Fi).
	Cmd string `json:"cmd"`
	// The command's parameters as one JSON object; null for none.
	Params *json.RawMessage `json:"params"`
	// The mower refuses the command with "expired" this many seconds after the
	// server made it (and with "no_clock" when its clock is not set). Null for
	// no limit; at most 3600.
	ExpiresIn *int `json:"expires_in"`
}

// Command is one command the server sent, and what became of it.
type Command struct {
	// The command id (wiki Mower-Protocol §4).
	ID     string `json:"id"`
	Device string `json:"device"`
	Cmd    string `json:"cmd"`
	// The parameters as sent. A secret is left out (ntrip_set's password).
	Params json.RawMessage `json:"params"`
	State  CommandState    `json:"state"`
	// The error code of a failed command: the mower's (wiki Mower-Protocol §5,
	// for example "not_in_control", or "unknown_cmd" when its firmware is too old
	// for the command) or "mower_restarted" (its boot value changed while the
	// command was open).
	Error *string `json:"error"`
	// The mower's text for people, or the server's.
	Message *string `json:"message"`
	// The result of the last ack that carried one; null for none.
	Result json.RawMessage `json:"result"`
	// How many times the command has been sent: 1 at first, up to 4.
	Attempts int `json:"attempts"`
	// The user who sent it; null for the server itself.
	RequestedBy *string    `json:"requested_by"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	FinishedAt  *time.Time `json:"finished_at"`
}

// CommandList is the answer to GET /api/devices/{name}/commands, newest first.
type CommandList struct {
	Commands []Command `json:"commands"`
}

// MsgCommand is pushed whenever a command is created or changes.
type MsgCommand struct {
	Command Command `json:"command"`
}

// ---- Live driving -------------------------------------------------------------------

// RequestDrive is one live-driving setpoint of a device (wiki Mower-Protocol
// §9). The server publishes it once on the topic drive: send one every 100 ms
// while driving. Only the socket whose manual_start (or record_start) the
// mower did can drive, until somebody sends stop; the setpoints of others are
// dropped. A setpoint is not answered unless it failed; then the driving is
// over. Stop sending to stop: the autopilot stops the motors by itself after
// 0.4 s without one.
type RequestDrive struct {
	Device string `json:"device"`
	// Forward speed, m/s; negative is backwards.
	V float64 `json:"v"`
	// Turn rate, rad/s; positive turns left.
	W float64 `json:"w"`
	// When the client made it, in ms on any steady clock of its own. The server
	// drops a setpoint that needed much longer than the others.
	At float64 `json:"at"`
}

// RequestCommand sends a command like POST /api/devices/{name}/commands, and
// is answered with an RpcCommand in state "sent". The commands of one socket
// reach the mower in their order.
type RequestCommand struct {
	Device string `json:"device"`
	Cmd    string `json:"cmd"`
	// As in CommandRequest.
	Params *json.RawMessage `json:"params"`
}

// RpcCommand is the answer to RequestCommand; MsgCommand tells what follows.
type RpcCommand struct {
	Command Command `json:"command"`
}

// RequestMowerLink asks for the MowerLink of a device. The driving screen
// asks every second, which also shows it that the server is there.
type RequestMowerLink struct {
	Device string `json:"device"`
}

// MowerLink says whether the server can reach a mower.
type MowerLink struct {
	// The mower is online, and the server is connected to the broker.
	Reachable bool `json:"reachable"`
	// The id of the manual_start or record_start that began the driving through
	// the server; null after a stop, and when the server does not know it.
	Driver *string `json:"driver"`
}

// MsgMowerState is pushed for every state message of a mower, in their order.
type MsgMowerState struct {
	Device string `json:"device"`
	// As the mower published it (wiki Mower-Protocol §7.1).
	State json.RawMessage `json:"state"`
}

// MsgMowerEvent is pushed for every new event of a mower.
type MsgMowerEvent struct {
	Device string      `json:"device"`
	Event  DeviceEvent `json:"event"`
}

// ---- Monitor ------------------------------------------------------------------------

// MonitorState says where a monitor stream is: "starting" (monitor_start sent),
// "running" (the mower accepted it), "failed" (the mower refused it, or it was
// never acknowledged) or "stopped" (it ended: unwatched, the mower restarted,
// or the watcher went away).
type MonitorState string

const (
	MonitorStarting MonitorState = "starting"
	MonitorRunning  MonitorState = "running"
	MonitorFailed   MonitorState = "failed"
	MonitorStopped  MonitorState = "stopped"
)

// RequestMonitorWatch asks for a fast stream of chosen metrics of one
// mower (wiki Mower-Protocol §15) and keeps it alive: the server sends monitor_start
// again every few seconds while the last watch request is less than 15 s old,
// and stops the stream after that. Send it again every 5 to 10 s while the
// chart is open; the same metrics at the same rate share one stream. The
// samples arrive as MsgMonitorSamples, the state as MsgMonitor.
type RequestMonitorWatch struct {
	Device string `json:"device"`
	// Metric names from the mower's catalogue, one or more.
	Metrics []string `json:"metrics"`
	// Samples per second; one of the rates of every metric asked for.
	Rate float64 `json:"rate"`
}

// RequestMonitorUnwatch ends a stream at once.
type RequestMonitorUnwatch struct {
	Device string `json:"device"`
	// The session of a MonitorWatching.
	Session string `json:"session"`
}

// MonitorWatching is the answer to a watch: the stream the request is part of.
type MonitorWatching struct {
	Device  string       `json:"device"`
	Session string       `json:"session"`
	State   MonitorState `json:"state"`
	Metrics []string     `json:"metrics"`
	Rate    float64      `json:"rate"`
	// The mower's budget for the sum of metrics x rate over all its streams,
	// and how much of it is used, from its last monitor_start ack; null before the first.
	Budget *float64 `json:"budget"`
	Used   *float64 `json:"used"`
}

// RpcDone answers a request that has nothing to return.
type RpcDone struct{}

// MonitorStreams is the answer to GET /api/devices/{name}/monitor: the streams
// the server keeps alive for this device.
type MonitorStreams struct {
	Streams []MonitorWatching `json:"streams"`
}

// MsgMonitor is pushed when a stream changes state (or the mower's budget changes).
type MsgMonitor struct {
	Stream MonitorWatching `json:"stream"`
	// The error code and text of a failed stream (the mower's: over_budget,
	// bad_request, ...), or "no_ack"; null otherwise.
	Error   *string `json:"error"`
	Message *string `json:"message"`
}

// MsgMonitorSamples is pushed for every samples message of a stream someone watches.
type MsgMonitorSamples struct {
	Device  string `json:"device"`
	Session string `json:"session"`
	// Number of the first sample, from 0 within the session; a jump is a lost message.
	Index int64 `json:"index"`
	// When the first sample was taken; sample k was taken at time + k / rate.
	Time    time.Time `json:"time"`
	Rate    float64   `json:"rate"`
	Metrics []string  `json:"metrics"`
	// One array per sample, one value per metric in the order of Metrics.
	Samples [][]*float64 `json:"samples"`
}

// ---- Corrections --------------------------------------------------------------------

// NtripSettings is the caster the server tells the mowers to use (wiki
// Mower-Protocol §13), without the password, which is never returned.
type NtripSettings struct {
	Configured bool   `json:"configured"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Mountpoint string `json:"mountpoint"`
	User       string `json:"user"`
	// True when a password is set.
	PasswordSet bool `json:"password_set"`
}
