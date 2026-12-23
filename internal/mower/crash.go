package mower

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/chunk"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

// Crash reports (wiki Mower-Protocol §19.3). A mower that holds a report says
// so on crash/info, and the server fetches it in chunks. The mower deletes its
// copy on crash/done, so that goes out only after the database has committed
// the report.
//
// The chunks stay in memory until the report is complete and its secrets are
// removed (redact.go): the raw bytes never reach the disk. A server that
// restarts in the middle starts again at the next crash/info.

const (
	// maxReport is the largest report (the partition of the mower).
	maxReport = 256 << 10
	// The server asks for at most one chunk per second, waits 10 s for the
	// answer and asks 5 more times.
	chunkEvery   = time.Second
	chunkTimeout = 10 * time.Second
	chunkRetries = 5
	// maxDownloads is how many downloads of one mower can begin in downloadWindow.
	maxDownloads   = 10
	downloadWindow = 24 * time.Hour
	// saveRetry is the wait after the database did not take a report.
	saveRetry = 5 * time.Second
	// What is kept of each mower: reports, and reports that only the mower has.
	keepReports = 100
	keepOffers  = 20

	maxReason = 800 // 200 characters
)

// CrashInfo is a parsed crash/info message.
type CrashInfo struct {
	Boot         int64
	SHA256       string
	Size         int64
	ELFSHA256    string
	Task, Reason *string
}

var elfRE = regexp.MustCompile(`^[0-9a-f]{9,64}$`)

// ParseCrashInfo checks a crash/info message.
func ParseCrashInfo(payload []byte) (CrashInfo, error) {
	var raw struct {
		Boot      json.RawMessage `json:"boot"`
		SHA256    string          `json:"sha256"`
		Size      json.RawMessage `json:"size"`
		ELFSHA256 string          `json:"elf_sha256"`
		Task      *string         `json:"task"`
		Reason    *string         `json:"reason"`
	}
	if err := decodeObject(payload, &raw); err != nil {
		return CrashInfo{}, err
	}
	boot, err := wholeNumber(raw.Boot, "boot")
	if err != nil {
		return CrashInfo{}, err
	}
	size, err := wholeNumber(raw.Size, "size")
	if err != nil {
		return CrashInfo{}, err
	}
	switch {
	case !sha256RE.MatchString(raw.SHA256):
		return CrashInfo{}, errors.New("sha256 must be 64 lower-case hex characters")
	case size == 0:
		return CrashInfo{}, errors.New("size must be above 0")
	case !elfRE.MatchString(raw.ELFSHA256):
		return CrashInfo{}, errors.New("elf_sha256 must be 9 to 64 lower-case hex characters")
	}
	return CrashInfo{Boot: boot, SHA256: raw.SHA256, Size: size, ELFSHA256: raw.ELFSHA256, Task: raw.Task, Reason: raw.Reason}, nil
}

// errNoReport: the row of the report is gone.
var errNoReport = errors.New("no such crash report")

// reportStore keeps the reports (the crash_reports table).
type reportStore interface {
	// offer records what the mower holds and reports whether the server has it already.
	offer(ctx context.Context, device core.DeviceID, info CrashInfo, now time.Time) (stored bool, err error)
	// ready reports whether the mower is online in a mode in which it may be asked.
	ready(ctx context.Context, device core.DeviceID) (bool, error)
	// begin counts a download, or reports false when the limit is reached.
	begin(ctx context.Context, device core.DeviceID, sha string, now time.Time) (bool, error)
	// save returns after the report is committed.
	save(ctx context.Context, device core.DeviceID, sha string, data []byte, removed int, now time.Time) error
}

// fetch is the download of one report.
type fetch struct {
	sha  string
	size int
	// data holds the chunks so far, in order.
	data []byte
	// active: the server asks for chunks. False after too many tries; the
	// chunks stay for the next crash/info.
	active bool
	// begun: the download is counted.
	begun bool
	// rid is the open request, "" for none; tries counts the requests for this chunk.
	rid    string
	sentAt time.Time
	tries  int
	// nextAt is the earliest time of the next step.
	nextAt time.Time
	// again: the SHA-256 was wrong once since the last crash/info.
	again bool
}

// crashes holds one download per mower. Only crashTick takes the steps; the
// MQTT handler adds chunks and starts downloads.
//
// shortcut: a stopped download keeps up to 256 KB until its mower comes back;
// give it an end when there are thousands of mowers.
type crashes struct {
	store   reportStore
	mu      sync.Mutex
	fetches map[core.DeviceID]*fetch
}

func (s *Service) ingestCrashInfo(ctx context.Context, device core.DeviceID, payload []byte) error {
	info, err := ParseCrashInfo(payload)
	if err != nil {
		return bad(err)
	}
	known := s.knownSecrets(device)
	clean := func(p *string, limit int) *string {
		if p == nil {
			return nil
		}
		t := cleanText(redactText(*p, known), limit)
		return &t
	}
	info.Task, info.Reason = clean(info.Task, maxLogPart), clean(info.Reason, maxReason)
	now := s.now()
	stored, err := s.crash.store.offer(ctx, device, info, now)
	if err != nil {
		return err
	}
	s.changed(device, "crash_report")
	switch {
	case stored:
		s.crash.mu.Lock()
		delete(s.crash.fetches, device)
		s.crash.mu.Unlock()
		go s.crashDone(device, info.SHA256)
	case info.Size > maxReport:
		slog.Warn("a crash report is over the size limit; it stays on the mower", "device", string(device), "bytes", info.Size)
	default:
		s.crash.mu.Lock()
		defer s.crash.mu.Unlock()
		f := s.crash.fetches[device]
		if f == nil || f.sha != info.SHA256 || f.size != int(info.Size) {
			next := &fetch{sha: info.SHA256, size: int(info.Size)}
			if f != nil {
				next.nextAt = f.nextAt // the pace holds over all reports of a mower
			}
			f = next
			s.crash.fetches[device] = f
		}
		f.active, f.again, f.tries = true, false, 0
	}
	return nil
}

func (s *Service) ingestCrashChunk(device core.DeviceID, payload []byte) error {
	c, err := chunk.Parse(payload)
	if err != nil {
		return bad(err)
	}
	s.crash.mu.Lock()
	defer s.crash.mu.Unlock()
	f := s.crash.fetches[device]
	if f == nil || f.rid == "" || c.IDHash != chunk.RequestIDHash(f.rid) {
		slog.Debug("ignoring a crash report chunk that nobody waits for", "device", string(device))
		return nil
	}
	// A wrong chunk counts as no answer: the server asks again after the timeout.
	switch {
	case hex.EncodeToString(c.SHA256[:]) != f.sha, int(c.FileSize) != f.size,
		int(c.ChunkIndex) != len(f.data)/chunk.Bytes, c.ChunkCount != chunk.Count(int64(f.size)):
		return bad(errors.New("the chunk is not the one that the server asked for"))
	case len(c.Payload) != min(chunk.Bytes, f.size-len(f.data)):
		return bad(errors.New("the chunk has the wrong length"))
	}
	f.data = append(f.data, c.Payload...)
	f.rid, f.tries = "", 0
	return nil
}

func (s *Service) ingestCrashError(device core.DeviceID, payload []byte) error {
	var e chunk.ErrorMessage
	if err := decodeObject(payload, &e); err != nil {
		return bad(err)
	}
	s.crash.mu.Lock()
	defer s.crash.mu.Unlock()
	f := s.crash.fetches[device]
	if f == nil || f.rid == "" || e.RequestID != f.rid {
		return nil
	}
	slog.Warn("a mower can not send a crash report chunk", "device", string(device), "error", truncate(e.Error.Code, 32))
	if e.Error.Code == string(api.CodeNotFound) {
		delete(s.crash.fetches, device)
	}
	// After another error the request stays open, so the timeout sets the pace of the next try.
	return nil
}

// crashTick takes the next step of every download that is due.
func (s *Service) crashTick(ctx context.Context, now time.Time) {
	type dueFetch struct {
		f *fetch
		// now is a copy to read without the lock; rid is empty, so no chunk
		// changes the data in the meantime.
		now fetch
	}
	due := map[core.DeviceID]dueFetch{}
	s.crash.mu.Lock()
	for device, f := range s.crash.fetches {
		if f.active && !now.Before(f.nextAt) && (f.rid == "" || now.Sub(f.sentAt) >= chunkTimeout) {
			f.rid = ""
			due[device] = dueFetch{f, *f}
		}
	}
	s.crash.mu.Unlock()
	for device, d := range due {
		if len(d.now.data) == d.now.size {
			s.finishReport(ctx, device, d.f, d.now, now)
		} else {
			s.askChunk(ctx, device, d.f, d.now, now)
		}
	}
}

// step changes a download, unless the mower has another report by now.
func (s *Service) step(device core.DeviceID, f *fetch, change func()) bool {
	s.crash.mu.Lock()
	defer s.crash.mu.Unlock()
	if s.crash.fetches[device] != f {
		return false
	}
	change()
	return true
}

func (s *Service) askChunk(ctx context.Context, device core.DeviceID, f *fetch, cur fetch, now time.Time) {
	if cur.tries > chunkRetries {
		slog.Warn("a mower does not send its crash report; waiting for its next offer", "device", string(device), "have", len(cur.data), "bytes", cur.size)
		s.step(device, f, func() { f.active = f.tries <= chunkRetries })
		return
	}
	ready, err := s.crash.store.ready(ctx, device)
	if err == nil && ready && !cur.begun {
		var allowed bool
		if allowed, err = s.crash.store.begin(ctx, device, cur.sha, now); err == nil && !allowed {
			slog.Warn("too many crash reports in 24 hours; this one stays on the mower", "device", string(device))
			s.step(device, f, func() { delete(s.crash.fetches, device) })
			return
		}
	}
	if err != nil || !ready {
		if err != nil && ctx.Err() == nil {
			slog.Error("reading the state of a crash report failed", "device", string(device), "error", err)
		}
		s.step(device, f, func() { f.nextAt = now.Add(chunkEvery) })
		return
	}
	rid := newID("k-")
	index := len(cur.data) / chunk.Bytes
	if !s.step(device, f, func() {
		f.begun, f.rid, f.sentAt, f.nextAt = true, rid, now, now.Add(chunkEvery)
		f.tries++
	}) {
		return
	}
	body, _ := json.Marshal(map[string]any{"request_id": rid, "sha256": cur.sha, "chunk": index})
	go func() {
		ctx, cancel := context.WithTimeout(s.runCtx(), chunkTimeout)
		defer cancel()
		if err := s.pub.Publish(ctx, device, CrashRequestTopic, body); err != nil && ctx.Err() == nil {
			slog.Warn("asking for a crash report chunk failed", "device", string(device), "error", err)
		}
	}()
}

// finishReport stores a complete report and tells the mower.
func (s *Service) finishReport(ctx context.Context, device core.DeviceID, f *fetch, cur fetch, now time.Time) {
	if sum := sha256.Sum256(cur.data); hex.EncodeToString(sum[:]) != cur.sha {
		slog.Warn("a crash report has the wrong SHA-256", "device", string(device), "again", !cur.again)
		s.step(device, f, func() { f.data, f.begun, f.active, f.again = nil, false, !f.again, true })
		return
	}
	clean, removed := redactReport(cur.data, s.knownSecrets(device))
	err := s.crash.store.save(ctx, device, cur.sha, clean, removed, now)
	if err != nil && !errors.Is(err, errNoReport) {
		if ctx.Err() == nil {
			slog.Error("storing a crash report failed; trying again", "device", string(device), "error", err)
		}
		s.step(device, f, func() { f.nextAt = now.Add(saveRetry) })
		return
	}
	s.step(device, f, func() { delete(s.crash.fetches, device) })
	if err != nil {
		slog.Error("storing a crash report failed", "device", string(device), "error", err)
		return
	}
	slog.Info("stored a crash report", "device", string(device), "bytes", cur.size, "secrets_removed", removed)
	s.changed(device, "crash_report")
	go s.crashDone(device, cur.sha)
}

// crashDone lets the mower delete its report. A lost message does no harm: the
// mower offers the report again.
func (s *Service) crashDone(device core.DeviceID, sha string) {
	ctx, cancel := context.WithTimeout(s.runCtx(), 15*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"sha256": sha})
	if err := s.pub.Publish(ctx, device, CrashDoneTopic, body); err != nil && ctx.Err() == nil {
		slog.Warn("publishing crash/done failed", "device", string(device), "error", err)
	}
}

// ---- Queries ---------------------------------------------------------------------

// CrashReports lists the reports of a device, newest first.
func (s *Service) CrashReports(ctx context.Context, name string) (api.CrashReportList, error) {
	id, err := s.knownDevice(ctx, name)
	if err != nil {
		return api.CrashReportList{}, err
	}
	list, err := listReports(ctx, s.pool, id)
	if err != nil {
		return api.CrashReportList{}, apperr.DB(err)
	}
	return api.CrashReportList{Reports: list}, nil
}

// CrashReport returns the bytes of a stored report.
func (s *Service) CrashReport(ctx context.Context, name, sha string) ([]byte, error) {
	id, ok := core.ParseDeviceID(name)
	if !ok || !sha256RE.MatchString(sha) {
		return nil, apperr.NotFound("crash report not found")
	}
	data, err := reportData(ctx, s.pool, id, sha)
	if errors.Is(err, errNoReport) {
		return nil, apperr.NotFound("crash report not found")
	}
	if err != nil {
		return nil, apperr.DB(err)
	}
	return data, nil
}

// dbReports keeps the reports in the crash_reports table.
type dbReports struct{ pool *db.Pool }

func (d dbReports) offer(ctx context.Context, device core.DeviceID, info CrashInfo, now time.Time) (stored bool, err error) {
	err = db.InTx(ctx, d.pool, func(tx db.DBTX) error {
		if err := touchDevice(ctx, tx, device, now); err != nil {
			return err
		}
		if stored, err = saveOffer(ctx, tx, device, info, now); err != nil {
			return err
		}
		return deleteOldReports(ctx, tx, device, now)
	})
	return stored, err
}

func (d dbReports) ready(ctx context.Context, device core.DeviceID) (bool, error) {
	row, err := getDevice(ctx, d.pool, device)
	if errors.Is(err, errNoDevice) {
		return false, nil
	}
	return err == nil && reportAllowed(row), err
}

// reportAllowed: a report must never slow down driving (§19.3).
func reportAllowed(row deviceRow) bool {
	st, err := ParseState(bytes.TrimSpace(row.state))
	return err == nil && checkAllowed(row, "crash/req") == nil && (st.Mode == "idle" || st.Mode == "fault")
}

func (d dbReports) begin(ctx context.Context, device core.DeviceID, sha string, now time.Time) (allowed bool, err error) {
	err = db.InTx(ctx, d.pool, func(tx db.DBTX) error {
		allowed, err = countDownload(ctx, tx, device, sha, now)
		return err
	})
	return allowed, err
}

func (d dbReports) save(ctx context.Context, device core.DeviceID, sha string, data []byte, removed int, now time.Time) error {
	return db.InTx(ctx, d.pool, func(tx db.DBTX) error {
		if err := saveReport(ctx, tx, device, sha, data, removed, now); err != nil {
			return err
		}
		return deleteOldReports(ctx, tx, device, now)
	})
}
