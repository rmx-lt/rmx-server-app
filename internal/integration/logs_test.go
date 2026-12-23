//go:build integration

// Logs and crash reports of a mower (wiki Mower-Protocol §19): from the
// simulated mower and a raw MQTT client, through the database, to the API.
//
// Covers: mower

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/chunk"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

func (a *testApp) logs(name, query string) api.MowerLog {
	a.t.Helper()
	status, _, body := a.req(a.http, "GET", "/api/devices/"+name+"/logs?"+query, nil)
	if status != 200 {
		a.t.Fatalf("logs?%s: %d %s", query, status, body)
	}
	return decode[api.MowerLog](a.t, body)
}

func (a *testApp) crashReports(name string) []api.CrashReport {
	a.t.Helper()
	status, _, body := a.req(a.http, "GET", "/api/devices/"+name+"/crash-reports", nil)
	if status != 200 {
		a.t.Fatalf("crash-reports: %d %s", status, body)
	}
	return decode[api.CrashReportList](a.t, body).Reports
}

func findLine(l api.MowerLog, text string) *api.MowerLogLine {
	for i := range l.Lines {
		if strings.Contains(l.Lines[i].Text, text) {
			return &l.Lines[i]
		}
	}
	return nil
}

func TestLogsFromTheSimulatedMower(t *testing.T) {
	t.Parallel()
	app := startAppOptions(t, newDatabase(t), appOptions{env: map[string]string{
		"NTRIP_HOST": "caster.example", "NTRIP_MOUNTPOINT": "MOUNT", "NTRIP_USER": "rover", "NTRIP_PASSWORD": "caster-secret-for-the-test"}})
	m := newSimMower(t, app)
	m.waitFor("the first line", func() bool { return findLine(m.logs(m.name, ""), "started: power_on") != nil })
	first := findLine(m.logs(m.name, ""), "started: power_on")
	if first.Line != 0 || first.Level != "warning" || first.Part != "main" || !first.TimeEstimated || time.Since(first.Time) > time.Minute {
		t.Errorf("%+v", first)
	}

	// No secret stays: one the server knows, and one it finds by its form.
	m.set("log", "login caster-secret-for-the-test refused, wifi password=hunter2")
	m.done("log_level", params{"level": "debug", "seconds": 600})
	m.done("status", nil)
	m.waitFor("the debug line", func() bool { return findLine(m.logs(m.name, ""), "command status") != nil })
	all := m.logs(m.name, "")
	if l := findLine(all, "refused"); l == nil || l.Text != "login [removed] refused, wifi password=[removed]" {
		t.Errorf("%+v", l)
	}
	if n := countWhere(t, m.testApp, `SELECT count(*) FROM mower_logs WHERE text LIKE '%secret-for%' OR text LIKE '%hunter2%'`); n != 0 {
		t.Error("a password is in the database")
	}
	for _, l := range all.Lines {
		if l.MissingBefore != 0 {
			t.Errorf("a gap before %+v", l)
		}
	}
	if l := m.logs(m.name, "level=warning"); findLine(l, "command status") != nil || findLine(l, "refused") == nil {
		t.Errorf("level=warning: %+v", l)
	}

	// A lost message leaves a gap of its size.
	m.set("drop-logs", "1")
	m.set("log", "this line is lost")
	time.Sleep(2500 * time.Millisecond)
	m.set("log", "after the gap")
	m.waitFor("the line after the gap", func() bool { return findLine(m.logs(m.name, ""), "after the gap") != nil })
	if l := findLine(m.logs(m.name, ""), "after the gap"); l.MissingBefore != 1 {
		t.Errorf("missing before: %d", l.MissingBefore)
	}

	// A mower that sends far too much: the server keeps a part, and goes on.
	m.set("log-flood", "80") // 720 lines, about 150 KB
	m.set("log", "after the flood")
	m.done("status", nil)
	stored := countWhere(t, m.testApp, `SELECT count(*) FROM mower_logs WHERE part = 'flood'`)
	if stored == 0 || stored > 400 {
		t.Errorf("stored %d of 720 lines", stored)
	}
	if n := countWhere(t, m.testApp, `SELECT count(*) FROM telemetry`); n == 0 {
		t.Error("no telemetry")
	}
}

func countWhere(t *testing.T, a *testApp, sql string) (n int) {
	t.Helper()
	if err := a.pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLogQueries(t *testing.T) {
	t.Parallel()
	app := startApp(t, newDatabase(t))
	dev := app.mqttConnect()
	now := time.Now().UTC().Truncate(time.Millisecond)
	send := func(boot, index int, lines ...string) {
		dev.publish(dev.topic("log"), []byte(fmt.Sprintf(`{"boot":%d,"index":%d,"lines":[%s]}`, boot, index, strings.Join(lines, ","))))
	}
	line := func(uptime float64, at any, level, text string) string {
		b, _ := json.Marshal(params{"uptime": uptime, "time": at, "level": level, "part": "p", "text": text})
		return string(b)
	}
	unix := func(ago time.Duration) float64 { return float64(now.Add(-ago).UnixMilli()) / 1000 }
	send(7, 0, line(10, nil, "warning", "a0"), line(20, unix(time.Hour), "error", "a1"))
	send(7, 1, line(20, unix(time.Hour), "error", "again"), line(30, unix(time.Hour-10*time.Second), "info", "a2")) // a1 is a repeat
	send(7, 10, line(40, unix(time.Hour-20*time.Second), "debug", "a10"))
	send(8, 3, line(5, unix(time.Minute), "error", "b3\u0000\n"))
	dev.publish(dev.topic("log"), []byte(`{"boot":8,"index":"x","lines":[]}`))
	dev.publish(dev.topic("log"), bytes.Repeat([]byte("x"), 5000))
	send(8, 4, line(6, unix(0), "warning", "b4"))
	eventually(t, "the last line", func() bool {
		status, _, _ := app.req(app.http, "GET", "/api/devices/"+dev.id+"/logs", nil)
		return status == 200 && findLine(app.logs(dev.id, ""), "b4") != nil
	})

	got := func(query string) string {
		var out []string
		l := app.logs(dev.id, query)
		for _, l := range l.Lines {
			out = append(out, fmt.Sprintf("%s:%d", l.Text, l.MissingBefore))
		}
		return fmt.Sprint(out, l.Truncated)
	}
	at := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339Nano) }
	for query, want := range map[string]string{
		"":                                      "[a0:0 a1:0 a2:0 a10:7 b3:3 b4:0] false",
		"level=error":                           "[a1:0 b3:3] false",
		"level=info":                            "[a0:0 a1:0 a2:0 b3:3 b4:0] false",
		"limit=2":                               "[b3:3 b4:0] true",
		"to=" + at(30*time.Minute):              "[a0:0 a1:0 a2:0 a10:7] false",
		"from=" + at(time.Hour) + "&level=info": "[a1:0 a2:0 b3:3 b4:0] false",
		"from=" + at(-time.Hour):                "[] false",
	} {
		if g := got(query); g != want {
			t.Errorf("?%s: %s, want %s", query, g, want)
		}
	}
	if l := app.logs(dev.id, "limit=1&to="+at(time.Hour-time.Second)).Lines[0]; l.Text != "a1" || l.Uptime != 20 || !l.Time.Equal(now.Add(-time.Hour)) || l.TimeEstimated {
		t.Errorf("%+v", l)
	}
	if l := app.logs(dev.id, "").Lines[0]; !l.TimeEstimated || !l.Time.Equal(now.Add(-time.Hour-10*time.Second)) {
		t.Errorf("a line without a time: %+v", l)
	}

	path := "/api/devices/" + dev.id + "/logs"
	for query, want := range map[string]int{"?level=loud": 400, "?limit=0": 400, "?limit=5001": 400, "?limit=x": 400, "?from=yesterday": 400,
		"?from=" + at(0) + "&to=" + at(time.Hour): 400} {
		if got := app.status(app.http, "GET", path+query, nil); got != want {
			t.Errorf("%s: %d, want %d", query, got, want)
		}
	}
	eq(t, app.status(app.http, "GET", "/api/devices/nobody/logs", nil), 404)
	eq(t, app.status(app.anon, "GET", path, nil), 401)
}

func TestOldLogLinesAreDeleted(t *testing.T) {
	t.Parallel()
	pool := newDatabase(t)
	for _, sql := range []string{
		`INSERT INTO devices (name, first_seen_at, last_seen_at) VALUES ('m1', now(), now()), ('m2', now(), now())`,
		`INSERT INTO mower_logs SELECT 'm1', 1, n, n, now() - interval '3 days' + n * interval '1 second', false, 'info', 'p', 't', now() FROM generate_series(0, 100009) n`,
		`INSERT INTO mower_logs SELECT 'm2', 1, n, n, now() - n * interval '1 day' - interval '1 hour', false, 'info', 'p', 't', now() FROM generate_series(0, 19) n`,
	} {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	app := startApp(t, pool)
	eventually(t, "the old lines are gone", func() bool {
		return countWhere(t, app, `SELECT count(*) FROM mower_logs WHERE device = 'm1'`) == 100000 &&
			countWhere(t, app, `SELECT count(*) FROM mower_logs WHERE device = 'm2'`) == 14
	})
	eq(t, countWhere(t, app, `SELECT min(line) FROM mower_logs WHERE device = 'm1'`), 10)
	eq(t, countWhere(t, app, `SELECT max(line) FROM mower_logs WHERE device = 'm2'`), 13)
}

func TestCrashReportFromTheSimulatedMower(t *testing.T) {
	t.Parallel()
	pool := newDatabase(t)
	first := startApp(t, pool)
	m := newSimMower(t, first)
	size := 6*chunk.Bytes + 500
	m.set("drop-chunks", "1")
	m.set("repeat-chunks", "1")
	m.set("crash", fmt.Sprint(size))
	m.waitFor("the download begins", func() bool {
		return countWhere(t, first, `SELECT count(*) FROM crash_reports WHERE downloads <> '{}'`) == 1
	})
	r := m.crashReports(m.name)
	if len(r) != 1 || r[0].ReceivedAt != nil || r[0].Size != int64(size) || r[0].Boot != 2 || *r[0].Task != "link" || r[0].Reason == nil {
		t.Fatalf("%+v", r)
	}
	path := "/api/devices/" + m.name + "/crash-reports/" + r[0].SHA256
	eq(t, m.status(m.http, "GET", path, nil), 404)

	// The server stops in the middle of the report. Nothing of it is on the disk.
	time.Sleep(12500 * time.Millisecond) // the first part is lost: 10 s
	first.shutdown()
	pool, err := db.Connect(context.Background(), pool.Config().ConnString(), 5) // the server closed its pool
	if err != nil {
		t.Fatal(err)
	}
	first.pool = pool
	eq(t, countWhere(t, first, `SELECT count(*) FROM crash_reports WHERE data IS NOT NULL`), 0)
	second := startAppOptions(t, pool, appOptions{sameDatabase: true, env: map[string]string{"MQTT_TOPIC_PREFIX": first.prefix}})
	m.testApp = second
	m.waitFor("the report is stored", func() bool { r = m.crashReports(m.name); return len(r) == 1 && r[0].ReceivedAt != nil })
	eq(t, countWhere(t, second, `SELECT cardinality(downloads) FROM crash_reports`), 2)

	status, hdr, data := m.req(m.http, "GET", path, nil)
	if status != 200 || len(data) != size || hdr.Get("Content-Type") != "application/octet-stream" || hdr.Get("Cache-Control") != "no-store" ||
		!strings.HasPrefix(hdr.Get("Content-Disposition"), "attachment") {
		t.Fatalf("%d, %d bytes, %v", status, len(data), hdr)
	}
	for _, secret := range []string{"sim-wifi-password", "c2ltLXVzZXI6c2ltLXBhc3M=", "c2ltdWxhdGVkIGtleSwgbm90IHJlYWw=", "490154203237518"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Errorf("%q is in the stored report", secret)
		}
	}
	if r[0].SecretsRemoved < 4 {
		t.Errorf("removed %d secrets", r[0].SecretsRemoved)
	}
	if sum := sha256.Sum256(data[:size-32]); !bytes.Equal(sum[:], data[size-32:]) {
		t.Error("the checksum of the core dump is wrong, so a tool can not read it")
	}
	eq(t, m.status(m.anon, "GET", path, nil), 401)
	eq(t, m.status(m.anon, "GET", "/api/devices/"+m.name+"/crash-reports", nil), 401)
	m.waitFor("the mower deleted its report", func() bool { return m.done("status", nil)["crash_report"] == false })
}

func TestCrashReportLimits(t *testing.T) {
	t.Parallel()
	app := startApp(t, newDatabase(t))
	dev := app.mqttConnect()
	dev.subscribe(dev.topic("crash/req"), dev.topic("crash/done"))
	dev.publish(dev.topic("status"), []byte("online"))
	dev.publish(dev.topic("state"), []byte(`{"protocol":"0.7","boot":2,"mode":"idle"}`))
	info := func(sum string, size int) {
		dev.publish(dev.topic("crash/info"), []byte(fmt.Sprintf(`{"boot":2,"sha256":%q,"size":%d,"elf_sha256":"14d02ee5a","task":null,"reason":"psk=hunter2hunter2"}`, sum, size)))
	}
	report := []byte("a small report")
	type request struct {
		RequestID string `json:"request_id"`
		SHA256    string `json:"sha256"`
		Chunk     uint32 `json:"chunk"`
	}
	answer := func() request {
		q := decode[request](t, dev.nextOn(dev.topic("crash/req")))
		f, _ := chunk.Encode(chunk.Frame{ChunkIndex: q.Chunk, ChunkCount: 1, FileSize: uint32(len(report)), RequestID: q.RequestID, SHA256: sha256.Sum256(report), Payload: report})
		dev.publish(dev.topic("crash/chunk"), f)
		return q
	}
	done := func() string {
		return decode[map[string]string](t, dev.nextOn(dev.topic("crash/done")))["sha256"]
	}

	// Over the size limit, then ten downloads in the last 24 hours: the server asks for nothing.
	info(sha([]byte("big")), 256<<10+1)
	eventually(t, "the big report is listed", func() bool {
		return countWhere(t, app, `SELECT count(*) FROM crash_reports`) == 1
	})
	app.exec(`UPDATE crash_reports SET downloads = array_fill(now() - interval '1 hour', ARRAY[10])`)
	info(sha(report), len(report))
	time.Sleep(2 * time.Second)
	if r := app.crashReports(dev.id); len(r) != 2 || r[0].ReceivedAt != nil || *r[0].Reason != "psk=[removed]" {
		t.Fatalf("%+v", r)
	}
	app.exec(`UPDATE crash_reports SET downloads = array_fill(now() - interval '25 hours', ARRAY[10]) WHERE downloads <> '{}'`)
	info(sha(report), len(report))
	if q := answer(); q.SHA256 != sha(report) || q.Chunk != 0 {
		t.Fatalf("%+v", q) // the first request of all is for the small report
	}
	eq(t, done(), sha(report))
	eq(t, countWhere(t, app, `SELECT count(*) FROM crash_reports WHERE data IS NOT NULL`), 1)
	info(sha(report), len(report)) // the mower did not get crash/done
	eq(t, done(), sha(report))

	// Many reports that the server never gets, and many that it has.
	app.exec(`INSERT INTO crash_reports (device, sha256, size, elf_sha256, boot, reported_at)
	  SELECT $1, encode(sha256(n::text::bytea), 'hex'), 1, '14d02ee5a', 1, now() - n * interval '1 minute' FROM generate_series(1, 50) n`, dev.id)
	app.exec(`INSERT INTO crash_reports (device, sha256, size, elf_sha256, boot, reported_at, received_at, data)
	  SELECT $1, encode(sha256(n::text::bytea), 'hex'), 1, '14d02ee5a', 1, now() - n * interval '1 minute', now(), 'x' FROM generate_series(101, 250) n`, dev.id)
	info(sha([]byte("big")), 256<<10+1)
	eventually(t, "the old reports are gone", func() bool {
		return countWhere(t, app, `SELECT count(*) FROM crash_reports WHERE data IS NULL`) == 20 &&
			countWhere(t, app, `SELECT count(*) FROM crash_reports WHERE data IS NOT NULL`) == 100
	})
	if d := app.device(dev.id); d.Name != dev.id {
		t.Errorf("%+v", d)
	}
}
