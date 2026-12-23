package mower

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/db"
	"github.com/rmx-lt/rmx-server-app/internal/deviceca"
)

// All SQL of the mower domain, which owns the devices,
// catalogue_parts, catalogues, device_events, metric_latest, telemetry,
// commands, ntrip_sent, mower_certs, mower_codes, mower_logs, crash_reports and mower_geometry tables. Each function runs on q: the pool, or a transaction from db.InTx.

var errNoDevice = errors.New("no such device")

// touchDevice creates the device on its first message and records that it was heard from.
func touchDevice(ctx context.Context, q db.DBTX, device core.DeviceID, at time.Time) error {
	_, err := q.Exec(ctx,
		`INSERT INTO devices (name, first_seen_at, last_seen_at) VALUES ($1, $2, $2)
		 ON CONFLICT (name) DO UPDATE SET last_seen_at = GREATEST(devices.last_seen_at, EXCLUDED.last_seen_at)`,
		string(device), at)
	return err
}

func setStatus(ctx context.Context, q db.DBTX, device core.DeviceID, status string, at time.Time) error {
	_, err := q.Exec(ctx,
		`UPDATE devices SET status = $2, status_at = $3 WHERE name = $1`,
		string(device), status, at)
	return err
}

// noteBoot records the boot counter a mower sent; touchDevice made its row. It
// reports whether the mower has restarted: it had a boot value and this one
// differs (wiki Mower-Protocol §4.1). The first value the server sees is not a
// restart, and neither is a lower one: the counter only grows, so a lower value
// is a message that was held up (an event sent again) from before the restart.
func noteBoot(ctx context.Context, q db.DBTX, device core.DeviceID, boot int64, at time.Time) (restarted bool, err error) {
	var prev *int64
	err = q.QueryRow(ctx, `SELECT boot FROM devices WHERE name = $1 FOR UPDATE`, string(device)).Scan(&prev)
	if err != nil {
		return false, err
	}
	if prev != nil && boot <= *prev {
		return false, nil
	}
	_, err = q.Exec(ctx, `UPDATE devices SET boot = $2, boot_seen_at = $3 WHERE name = $1`, string(device), boot, at)
	return prev != nil, err
}

// saveState keeps the state message as published.
func saveState(ctx context.Context, q db.DBTX, device core.DeviceID, state []byte, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE devices SET state = $2, state_received_at = $3 WHERE name = $1`, string(device), state, at)
	return err
}

// ---- Catalogues ---------------------------------------------------------------------------

func savePart(ctx context.Context, q db.DBTX, device core.DeviceID, part string, revision int64, doc []byte, at time.Time) error {
	_, err := q.Exec(ctx,
		`INSERT INTO catalogue_parts (device, part, revision, doc, received_at) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (device, part) DO UPDATE SET revision = EXCLUDED.revision, doc = EXCLUDED.doc, received_at = EXCLUDED.received_at`,
		string(device), part, revision, doc, at)
	return err
}

// loadParts returns every stored catalogue message of a mower by part name.
func loadParts(ctx context.Context, q db.DBTX, device core.DeviceID) (map[string][]byte, error) {
	rows, err := q.Query(ctx, `SELECT part, doc FROM catalogue_parts WHERE device = $1`, string(device))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var part string
		var doc []byte
		if err := rows.Scan(&part, &doc); err != nil {
			return nil, err
		}
		out[part] = doc
	}
	return out, rows.Err()
}

// saveCatalogue stores the catalogue in use and reports whether it differs from the one before.
func saveCatalogue(ctx context.Context, q db.DBTX, device core.DeviceID, cat api.Catalogue, at time.Time) (changed bool, err error) {
	doc, err := json.Marshal(cat)
	if err != nil {
		return false, err
	}
	var same bool
	err = q.QueryRow(ctx, `SELECT doc = $2::jsonb FROM catalogues WHERE device = $1`, string(device), doc).Scan(&same)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if same {
		return false, nil
	}
	_, err = q.Exec(ctx,
		`INSERT INTO catalogues (device, revision, doc, updated_at) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (device) DO UPDATE SET revision = EXCLUDED.revision, doc = EXCLUDED.doc, updated_at = EXCLUDED.updated_at`,
		string(device), *cat.Revision, doc, at)
	return err == nil, err
}

// loadCatalogue returns the catalogue in use of a mower, or an empty one (no revision).
func loadCatalogue(ctx context.Context, q db.DBTX, device core.DeviceID) (api.Catalogue, error) {
	c := api.Catalogue{Parts: []api.CataloguePart{}, MissingParts: []string{}}
	var doc []byte
	err := q.QueryRow(ctx, `SELECT doc FROM catalogues WHERE device = $1`, string(device)).Scan(&doc)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(doc, &c)
}

// ---- Events -------------------------------------------------------------------------------

// saveEvent stores an event unless its (boot, seq) is already stored;
// it reports whether the event was new.
func saveEvent(ctx context.Context, q db.DBTX, device core.DeviceID, e Event, at time.Time, arrived time.Time) (bool, error) {
	tag, err := q.Exec(ctx,
		`INSERT INTO device_events (device, boot, seq, time, event, data, received_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (device, boot, seq) DO NOTHING`,
		string(device), e.Boot, e.Seq, at, e.Name, []byte(e.Data), arrived)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func listEvents(ctx context.Context, q db.DBTX, device core.DeviceID, limit int) ([]api.DeviceEvent, error) {
	rows, err := q.Query(ctx,
		`SELECT boot, seq, time, event, data, received_at FROM device_events
		 WHERE device = $1 ORDER BY time DESC, boot DESC, seq DESC LIMIT $2`, string(device), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.DeviceEvent, error) {
		var e api.DeviceEvent
		var data []byte
		err := row.Scan(&e.Boot, &e.Seq, &e.Time, &e.Event, &data, &e.ReceivedAt)
		e.Data = json.RawMessage(data)
		return e, err
	})
}

// ---- Telemetry ----------------------------------------------------------------------------

// saveTelemetry stores one message: every known value into the time series,
// and every value (known or not) as the metric's latest.
func saveTelemetry(ctx context.Context, q db.DBTX, device core.DeviceID, boot int64, at time.Time, readings []Reading) error {
	names := make([]string, 0, len(readings))
	values := make([]*float64, 0, len(readings))
	for _, r := range readings {
		names = append(names, r.Metric)
		values = append(values, r.Value)
	}
	if len(names) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx,
		`INSERT INTO telemetry (time, device, metric, boot, value)
		 SELECT $1::timestamptz, $2::text, m.metric, $3::bigint, m.value FROM unnest($4::text[], $5::float8[]) AS m(metric, value)
		 WHERE m.value IS NOT NULL`,
		at, string(device), boot, names, values); err != nil {
		return err
	}
	_, err := q.Exec(ctx,
		`INSERT INTO metric_latest (device, metric, time, boot, value)
		 SELECT $2::text, m.metric, $1::timestamptz, $3::bigint, m.value FROM unnest($4::text[], $5::float8[]) AS m(metric, value)
		 ON CONFLICT (device, metric) DO UPDATE SET time = EXCLUDED.time, boot = EXCLUDED.boot, value = EXCLUDED.value
		 WHERE metric_latest.time <= EXCLUDED.time`,
		at, string(device), boot, names, values)
	return err
}

func listLatest(ctx context.Context, q db.DBTX, device core.DeviceID) ([]api.LatestValue, error) {
	rows, err := q.Query(ctx,
		`SELECT metric, time, boot, value FROM metric_latest WHERE device = $1 ORDER BY metric`, string(device))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.LatestValue, error) {
		var v api.LatestValue
		err := row.Scan(&v.Metric, &v.Time, &v.Boot, &v.Value)
		return v, err
	})
}

// history returns the newest limit samples of a metric in [from, to], oldest
// first, and whether more matched.
func history(ctx context.Context, q db.DBTX, device core.DeviceID, metric string, from, to time.Time, limit int) ([]Sample, bool, error) {
	rows, err := q.Query(ctx,
		`SELECT time, boot, value FROM telemetry
		 WHERE device = $1 AND metric = $2 AND time >= $3 AND time <= $4
		 ORDER BY time DESC LIMIT $5`,
		string(device), metric, from, to, limit+1)
	if err != nil {
		return nil, false, err
	}
	samples, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Sample, error) {
		var s Sample
		err := row.Scan(&s.Time, &s.Boot, &s.Value)
		return s, err
	})
	if err != nil {
		return nil, false, err
	}
	truncated := len(samples) > limit
	if truncated {
		samples = samples[:limit]
	}
	for i, j := 0, len(samples)-1; i < j; i, j = i+1, j-1 {
		samples[i], samples[j] = samples[j], samples[i]
	}
	return samples, truncated, nil
}

// ---- Devices ------------------------------------------------------------------------------

type deviceRow struct {
	name       string
	firstSeen  time.Time
	lastSeen   time.Time
	status     *string
	boot       *int64
	bootSeenAt *time.Time
	state      []byte
	receivedAt *time.Time
}

const deviceSelect = `SELECT name, first_seen_at, last_seen_at, status, boot, boot_seen_at, state, state_received_at FROM devices`

func scanDevice(row pgx.Row) (deviceRow, error) {
	var d deviceRow
	err := row.Scan(&d.name, &d.firstSeen, &d.lastSeen, &d.status, &d.boot, &d.bootSeenAt, &d.state, &d.receivedAt)
	return d, err
}

func listDevices(ctx context.Context, q db.DBTX) ([]deviceRow, error) {
	rows, err := q.Query(ctx, deviceSelect+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (deviceRow, error) { return scanDevice(row) })
}

// firmwareInUse lists the versions that the mowers report, and those of the open updates.
func firmwareInUse(ctx context.Context, q db.DBTX) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT v FROM (
		   SELECT state->>'firmware' AS v FROM devices
		   UNION SELECT params->>'version' FROM commands WHERE cmd = 'ota' AND state IN ('sent', 'accepted')
		 ) x WHERE v IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func getDevice(ctx context.Context, q db.DBTX, device core.DeviceID) (deviceRow, error) {
	d, err := scanDevice(q.QueryRow(ctx, deviceSelect+` WHERE name = $1`, string(device)))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, errNoDevice
	}
	return d, err
}

// ---- Commands -----------------------------------------------------------------------------

var errNoCommand = errors.New("no such command")

const commandColumns = `id, device, cmd, params, state, error, message, result, attempts, requested_by, created_at, updated_at, finished_at`

func scanCommand(row pgx.Row) (api.Command, error) {
	var c api.Command
	var state string
	var params, result []byte
	err := row.Scan(&c.ID, &c.Device, &c.Cmd, &params, &state, &c.Error, &c.Message, &result,
		&c.Attempts, &c.RequestedBy, &c.CreatedAt, &c.UpdatedAt, &c.FinishedAt)
	c.State = api.CommandState(state)
	c.Params, c.Result = json.RawMessage(params), json.RawMessage(result)
	return c, err
}

func getCommand(ctx context.Context, q db.DBTX, id string) (api.Command, error) {
	c, err := scanCommand(q.QueryRow(ctx, `SELECT `+commandColumns+` FROM commands WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, errNoCommand
	}
	return c, err
}

func listCommands(ctx context.Context, q db.DBTX, device core.DeviceID, cmd string, limit int) ([]api.Command, error) {
	rows, err := q.Query(ctx,
		`SELECT `+commandColumns+` FROM commands WHERE device = $1 AND ($2 = '' OR cmd = $2) ORDER BY created_at DESC, id LIMIT $3`, string(device), cmd, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.Command, error) { return scanCommand(row) })
}

// dbLedger keeps the commands in the commands table.
type dbLedger struct{ pool *db.Pool }

func (l dbLedger) insert(ctx context.Context, c api.Command) error {
	_, err := l.pool.Exec(ctx,
		`INSERT INTO commands (id, device, cmd, params, state, attempts, requested_by, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)`,
		c.ID, c.Device, c.Cmd, []byte(c.Params), string(c.State), c.Attempts, c.RequestedBy, c.CreatedAt)
	return err
}

func (l dbLedger) update(ctx context.Context, id string, fn func(api.Command) (api.Command, bool)) (api.Command, bool, error) {
	var out api.Command
	var changed bool
	err := db.InTx(ctx, l.pool, func(tx db.DBTX) error {
		cur, err := scanCommand(tx.QueryRow(ctx, `SELECT `+commandColumns+` FROM commands WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = cur
		next, ok := fn(cur)
		if !ok {
			return nil
		}
		var result []byte
		if next.Result != nil {
			result = []byte(next.Result)
		}
		_, err = tx.Exec(ctx,
			`UPDATE commands SET state = $2, error = $3, message = $4, result = $5, attempts = $6, updated_at = $7, finished_at = $8 WHERE id = $1`,
			id, string(next.State), next.Error, next.Message, result, next.Attempts, next.UpdatedAt, next.FinishedAt)
		out, changed = next, err == nil
		return err
	})
	return out, changed, err
}

func (l dbLedger) openIDs(ctx context.Context, device core.DeviceID) ([]string, error) {
	rows, err := l.pool.Query(ctx,
		`SELECT id FROM commands WHERE ($1 = '' OR device = $1) AND state IN ('sent', 'accepted')`, string(device))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ---- Corrections --------------------------------------------------------------------------

// ntripStore keeps what the mowers acknowledged of the caster settings (the ntrip_sent table).
type ntripStore interface {
	// fingerprint is that of the settings device last acknowledged; "" for none.
	fingerprint(ctx context.Context, device core.DeviceID) (string, error)
	save(ctx context.Context, device core.DeviceID, fp string, at time.Time) error
	forget(ctx context.Context, device core.DeviceID) error
	online(ctx context.Context, device core.DeviceID) (bool, error)
}

type dbNtrip struct{ pool *db.Pool }

func (d dbNtrip) fingerprint(ctx context.Context, device core.DeviceID) (string, error) {
	var fp string
	err := d.pool.QueryRow(ctx, `SELECT fingerprint FROM ntrip_sent WHERE device = $1`, string(device)).Scan(&fp)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return fp, err
}

func (d dbNtrip) save(ctx context.Context, device core.DeviceID, fp string, at time.Time) error {
	_, err := d.pool.Exec(ctx,
		`INSERT INTO ntrip_sent (device, fingerprint, sent_at) VALUES ($1, $2, $3)
		 ON CONFLICT (device) DO UPDATE SET fingerprint = EXCLUDED.fingerprint, sent_at = EXCLUDED.sent_at`,
		string(device), fp, at)
	return err
}

func (d dbNtrip) forget(ctx context.Context, device core.DeviceID) error {
	_, err := d.pool.Exec(ctx, `DELETE FROM ntrip_sent WHERE device = $1`, string(device))
	return err
}

func (d dbNtrip) online(ctx context.Context, device core.DeviceID) (bool, error) {
	row, err := getDevice(ctx, d.pool, device)
	return row.status != nil && *row.status == StatusOnline, err
}

// ---- Certificates by one-time code (enroll.go) ------------------------------------------

var errNoCode = errors.New("no such code")

// codeRow is a code that is not ended, with the certificate of its approval.
type codeRow struct {
	ends time.Time
	// cert is nil before the approval, and so are the fields below it.
	cert            *int64
	name, serial    string
	pem             string
	notAfter        time.Time
	collected, used bool
}

func deleteOldCodes(ctx context.Context, q db.DBTX, now time.Time) error {
	_, err := q.Exec(ctx, `DELETE FROM mower_codes WHERE ends_at <= $1`, now)
	return err
}

// saveCode stores a code for a public key in place of an older one. It reports
// false when limit codes are open.
func saveCode(ctx context.Context, q db.DBTX, publicKey, deviceHash []byte, userCode string, ends time.Time, limit int) (bool, error) {
	tag, err := q.Exec(ctx,
		`INSERT INTO mower_codes (public_key, device_hash, user_code, ends_at)
		 SELECT $1, $2, $3, $4 WHERE (SELECT count(*) FROM mower_codes) < $5
		 ON CONFLICT (public_key) DO UPDATE
		 SET device_hash = EXCLUDED.device_hash, user_code = EXCLUDED.user_code, ends_at = EXCLUDED.ends_at, cert = NULL`,
		publicKey, deviceHash, userCode, ends, limit)
	return tag.RowsAffected() > 0, err
}

// A certificate that is revoked in the meantime ends its code.
const selectCode = `SELECT k.ends_at, k.cert, COALESCE(c.name, ''), COALESCE(c.serial, ''), COALESCE(c.pem, ''),
	        COALESCE(c.not_after, k.ends_at), c.collected_at IS NOT NULL, c.used_at IS NOT NULL
	 FROM mower_codes k LEFT JOIN mower_certs c ON c.id = k.cert
	 WHERE k.ends_at > $2 AND c.revoked_at IS NULL AND `

func scanCode(row pgx.Row) (codeRow, error) {
	var c codeRow
	err := row.Scan(&c.ends, &c.cert, &c.name, &c.serial, &c.pem, &c.notAfter, &c.collected, &c.used)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNoCode
	}
	return c, err
}

func codeByDevice(ctx context.Context, q db.DBTX, deviceHash []byte, now time.Time) (codeRow, error) {
	return scanCode(q.QueryRow(ctx, selectCode+`k.device_hash = $1`, deviceHash, now))
}

func codeByUser(ctx context.Context, q db.DBTX, userCode string, now time.Time) (codeRow, error) {
	return scanCode(q.QueryRow(ctx, selectCode+`k.user_code = $1`, userCode, now))
}

// lockCode locks a code until the transaction ends and returns its key.
func lockCode(ctx context.Context, tx db.DBTX, userCode string, now time.Time) (publicKey []byte, used bool, err error) {
	err = tx.QueryRow(ctx,
		`SELECT public_key, cert IS NOT NULL FROM mower_codes WHERE user_code = $1 AND ends_at > $2 FOR UPDATE`,
		userCode, now).Scan(&publicKey, &used)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNoCode
	}
	return publicKey, used, err
}

// saveApproval stores the certificate of a locked code.
func saveApproval(ctx context.Context, tx db.DBTX, userCode, name string, c deviceca.Signed, by string, now, collectUntil time.Time) error {
	var id int64
	err := tx.QueryRow(ctx,
		`INSERT INTO mower_certs (serial, name, pem, not_before, not_after, approved_by, approved_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		c.Serial, name, c.PEM, c.NotBefore, c.NotAfter, by, now).Scan(&id)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE mower_codes SET cert = $2, ends_at = $3 WHERE user_code = $1`, userCode, id, collectUntil)
	return err
}

// markCollected records what the mower got. It reports whether this was the first time.
func markCollected(ctx context.Context, q db.DBTX, id int64, linkUntil, now time.Time) (first bool, err error) {
	err = q.QueryRow(ctx,
		`UPDATE mower_certs SET link_until = $2, collected_at = COALESCE(collected_at, $3)
		 WHERE id = $1 RETURNING collected_at = $3`, id, linkUntil, now).Scan(&first)
	return first, err
}

// certEnds returns the end of the newest valid login certificate of each name.
func certEnds(ctx context.Context, q db.DBTX, now time.Time) (map[string]time.Time, error) {
	rows, err := q.Query(ctx,
		`SELECT DISTINCT ON (name) name, not_after FROM mower_certs
		 WHERE revoked_at IS NULL AND not_after > $1 AND collected_at IS NOT NULL ORDER BY name, id DESC`, now)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	var name string
	var end time.Time
	_, err = pgx.ForEachRow(rows, []any{&name, &end}, func() error {
		out[name] = end
		return nil
	})
	return out, err
}

// newestCollected is the certificate that the mower $1 uses, or will use next.
const newestCollected = `(SELECT id FROM mower_certs WHERE name = $1 AND collected_at IS NOT NULL ORDER BY id DESC LIMIT 1)`

// markOnline records the first login of a mower after it collected a certificate.
func markOnline(ctx context.Context, q db.DBTX, device core.DeviceID, now time.Time) error {
	_, err := q.Exec(ctx,
		`UPDATE mower_certs SET online_at = $2 WHERE id = `+newestCollected+` AND online_at IS NULL`, string(device), now)
	return err
}

// markUsed records that the mower uses its newest certificate, if the link
// certificate it reports ends when the one from the same collection does. Then
// it revokes the older ones of the name.
func markUsed(ctx context.Context, tx db.DBTX, device core.DeviceID, linkUntil, now time.Time) (used bool, revoked int64, err error) {
	var id int64
	err = tx.QueryRow(ctx,
		`UPDATE mower_certs SET used_at = $3 WHERE id = `+newestCollected+`
		 AND used_at IS NULL AND online_at IS NOT NULL AND link_until = $2 RETURNING id`,
		string(device), linkUntil, now).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, nil
	} else if err != nil {
		return false, 0, err
	}
	tag, err := tx.Exec(ctx,
		`UPDATE mower_certs SET revoked_at = $3 WHERE name = $1 AND id < $2 AND revoked_at IS NULL AND not_after > $3`,
		string(device), id, now)
	return true, tag.RowsAffected(), err
}

func listRevoked(ctx context.Context, q db.DBTX) ([]deviceca.Revoked, error) {
	rows, err := q.Query(ctx, `SELECT serial, revoked_at, not_after FROM mower_certs WHERE revoked_at IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[deviceca.Revoked])
}

// ---- Logs and crash reports (logs.go, crash.go) --------------------------------------------

// saveLog stores the lines that are not stored yet and reports whether there were any.
func saveLog(ctx context.Context, q db.DBTX, device core.DeviceID, boot int64, lines []storedLine, arrived time.Time) (bool, error) {
	n := len(lines)
	if n == 0 {
		return false, nil
	}
	numbers, uptimes, times, estimated := make([]int64, n), make([]float64, n), make([]time.Time, n), make([]bool, n)
	levels, parts, texts := make([]string, n), make([]string, n), make([]string, n)
	for i, l := range lines {
		numbers[i], uptimes[i], times[i], estimated[i] = l.Number, l.Uptime, l.at, l.estimated
		levels[i], parts[i], texts[i] = l.Level, l.Part, l.Text
	}
	tag, err := q.Exec(ctx,
		`INSERT INTO mower_logs (device, boot, line, uptime, time, estimated, level, part, text, received_at)
		 SELECT $1::text, $2::bigint, l.*, $10::timestamptz
		 FROM unnest($3::bigint[], $4::float8[], $5::timestamptz[], $6::boolean[], $7::text[], $8::text[], $9::text[]) AS l
		 ON CONFLICT (device, boot, line) DO NOTHING`,
		string(device), boot, numbers, uptimes, times, estimated, levels, parts, texts, arrived)
	return tag.RowsAffected() > 0, err
}

// listLog returns the newest limit lines that match, newest first.
func listLog(ctx context.Context, q db.DBTX, device core.DeviceID, from, to *time.Time, levels []string, limit int) ([]api.MowerLogLine, error) {
	rows, err := q.Query(ctx,
		`SELECT l.boot, l.line, l.uptime, l.time, l.estimated, l.level, l.part, l.text,
		        l.line - 1 - COALESCE((SELECT p.line FROM mower_logs p
		          WHERE p.device = l.device AND p.boot = l.boot AND p.line < l.line ORDER BY p.line DESC LIMIT 1), -1)
		 FROM mower_logs l
		 WHERE l.device = $1 AND ($2::timestamptz IS NULL OR l.time >= $2) AND ($3::timestamptz IS NULL OR l.time <= $3)
		   AND l.level = ANY($4)
		 ORDER BY l.time DESC, l.boot DESC, l.line DESC LIMIT $5`,
		string(device), from, to, levels, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.MowerLogLine, error) {
		var l api.MowerLogLine
		err := row.Scan(&l.Boot, &l.Line, &l.Uptime, &l.Time, &l.TimeEstimated, &l.Level, &l.Part, &l.Text, &l.MissingBefore)
		return l, err
	})
}

// deleteOldLogs deletes the lines before a time, and per mower the oldest over about limit.
func deleteOldLogs(ctx context.Context, q db.DBTX, before time.Time, limit int) error {
	if _, err := q.Exec(ctx, `DELETE FROM mower_logs WHERE time < $1`, before); err != nil {
		return err
	}
	_, err := q.Exec(ctx,
		`DELETE FROM mower_logs l USING (
		   SELECT d.name, x.time FROM devices d CROSS JOIN LATERAL (
		     SELECT time FROM mower_logs WHERE device = d.name ORDER BY time DESC OFFSET $1 LIMIT 1) x) c
		 WHERE l.device = c.name AND l.time <= c.time`, limit)
	return err
}

// saveOffer records a report that a mower holds and reports whether the server has it already.
func saveOffer(ctx context.Context, q db.DBTX, device core.DeviceID, info CrashInfo, at time.Time) (stored bool, err error) {
	err = q.QueryRow(ctx,
		`INSERT INTO crash_reports (device, sha256, size, elf_sha256, task, reason, boot, reported_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 ON CONFLICT (device, sha256) DO UPDATE SET device = EXCLUDED.device
		 RETURNING received_at IS NOT NULL`,
		string(device), info.SHA256, info.Size, info.ELFSHA256, info.Task, info.Reason, info.Boot, at).Scan(&stored)
	return stored, err
}

// countDownload notes that a download begins, unless maxDownloads began in the last 24 hours.
func countDownload(ctx context.Context, q db.DBTX, device core.DeviceID, sha string, now time.Time) (bool, error) {
	since := now.Add(-downloadWindow)
	tag, err := q.Exec(ctx,
		`UPDATE crash_reports SET downloads = array_append(ARRAY(SELECT t FROM unnest(downloads) t WHERE t > $3), $4::timestamptz)
		 WHERE device = $1 AND sha256 = $2
		   AND (SELECT count(*) FROM crash_reports r, unnest(r.downloads) t WHERE r.device = $1 AND t > $3) < $5`,
		string(device), sha, since, now, maxDownloads)
	return tag.RowsAffected() == 1, err
}

func saveReport(ctx context.Context, q db.DBTX, device core.DeviceID, sha string, data []byte, removed int, at time.Time) error {
	tag, err := q.Exec(ctx,
		`UPDATE crash_reports SET data = $3, secrets_removed = $4, received_at = $5 WHERE device = $1 AND sha256 = $2`,
		string(device), sha, data, removed, at)
	if err == nil && tag.RowsAffected() == 0 {
		return errNoReport
	}
	return err
}

// deleteOldReports keeps the newest reports of a mower, and fewer of those that
// only the mower has. A row that counts for the limit of downloads stays.
func deleteOldReports(ctx context.Context, q db.DBTX, device core.DeviceID, now time.Time) error {
	_, err := q.Exec(ctx,
		`DELETE FROM crash_reports r USING (
		   SELECT sha256, row_number() OVER (PARTITION BY data IS NULL ORDER BY reported_at DESC, sha256) AS n
		   FROM crash_reports WHERE device = $1) k
		 WHERE r.device = $1 AND r.sha256 = k.sha256 AND k.n > CASE WHEN r.data IS NULL THEN $2::int ELSE $3::int END
		   AND NOT EXISTS (SELECT FROM unnest(r.downloads) t WHERE t > $4)`,
		string(device), keepOffers, keepReports, now.Add(-downloadWindow))
	return err
}

func listReports(ctx context.Context, q db.DBTX, device core.DeviceID) ([]api.CrashReport, error) {
	rows, err := q.Query(ctx,
		`SELECT sha256, size, elf_sha256, task, reason, boot, reported_at, received_at, secrets_removed
		 FROM crash_reports WHERE device = $1 ORDER BY reported_at DESC, sha256`, string(device))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.CrashReport, error) {
		var c api.CrashReport
		err := row.Scan(&c.SHA256, &c.Size, &c.ELFSHA256, &c.Task, &c.Reason, &c.Boot, &c.ReportedAt, &c.ReceivedAt, &c.SecretsRemoved)
		return c, err
	})
}

func reportData(ctx context.Context, q db.DBTX, device core.DeviceID, sha string) ([]byte, error) {
	var data []byte
	err := q.QueryRow(ctx, `SELECT data FROM crash_reports WHERE device = $1 AND sha256 = $2 AND data IS NOT NULL`, string(device), sha).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoReport
	}
	return data, err
}

// ---- Geometry (geometry.go) ----------------------------------------------------------------

var errNoGeometry = errors.New("no geometry of this mower")

func getGeometry(ctx context.Context, q db.DBTX, device core.DeviceID) (api.DeviceGeometry, error) {
	var g api.DeviceGeometry
	var doc []byte
	err := q.QueryRow(ctx,
		`SELECT source, doc, firmware, updated_at, edited_by FROM mower_geometry WHERE device = $1`, string(device)).
		Scan(&g.Source, &doc, &g.Firmware, &g.UpdatedAt, &g.EditedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, errNoGeometry
	}
	if err != nil {
		return g, err
	}
	return g, json.Unmarshal(doc, &g.Geometry)
}

func saveMowerGeometry(ctx context.Context, q db.DBTX, device core.DeviceID, g api.Geometry, firmware string, at time.Time) error {
	_, err := q.Exec(ctx,
		`INSERT INTO mower_geometry (device, source, doc, firmware, updated_at) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (device) DO UPDATE SET source = EXCLUDED.source, doc = EXCLUDED.doc, firmware = EXCLUDED.firmware,
		   updated_at = EXCLUDED.updated_at, edited_by = NULL`,
		string(device), fromMower, geometryDoc(g), firmware, at)
	return err
}

// saveDefaultGeometry gives a mower the default values. Values that it has
// already stay: edited ones, and its own from another firmware.
func saveDefaultGeometry(ctx context.Context, q db.DBTX, device core.DeviceID, g api.Geometry, firmware string, at time.Time) error {
	_, err := q.Exec(ctx,
		`INSERT INTO mower_geometry (device, source, doc, firmware, updated_at) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (device) DO UPDATE SET firmware = EXCLUDED.firmware`,
		string(device), fromDefault, geometryDoc(g), firmware, at)
	return err
}

// editGeometry replaces default values and reports whether it did.
func editGeometry(ctx context.Context, q db.DBTX, device core.DeviceID, g api.Geometry, by string, at time.Time) (bool, error) {
	tag, err := q.Exec(ctx,
		`UPDATE mower_geometry SET doc = $2, edited_by = $3, updated_at = $4 WHERE device = $1 AND source = $5`,
		string(device), geometryDoc(g), by, at, fromDefault)
	return tag.RowsAffected() == 1, err
}
