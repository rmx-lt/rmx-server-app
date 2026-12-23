//go:build integration

// A slow database and live driving: the setpoints and the stop do not wait for
// it, and nothing that waited for it moves the mower after a stop.
//
// Covers: mower

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

// stopsBroker is how long a stop may need to the broker and to this test.
const stopsBroker = 100 * time.Millisecond

// lockTables holds up every request that needs a device or a command.
func lockTables(t *testing.T, pool *db.Pool) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(ctx) }
	t.Cleanup(release)
	if _, err := tx.Exec(ctx, "LOCK TABLE devices, commands IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	return release
}

func (b *browser) answer(id string) (api.RpcResult, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.answers[id]
	return r, ok
}

func (b *browser) send(id, cmd, params string) {
	req := api.RequestCommand{Device: b.name, Cmd: cmd}
	if params != "" {
		p := json.RawMessage(params)
		req.Params = &p
	}
	b.write(id, req)
}

func TestTheSetpointsDoNotWaitForTheDatabase(t *testing.T) {
	t.Parallel()
	pool := newDatabase(t)
	app := startApp(t, pool)
	name := "it-" + randomHex(4)
	sim := drivenSim{t, startDevsimNamed(t, app, name)}
	b := openBrowser(t, app, name)
	sim.startsDriving(b)

	lockTables(t, pool)
	b.write("waits", api.RequestMowerLink{Device: name})
	for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if n := sim.now(); n.Left < 0.2 {
			t.Fatalf("the mower stopped: %+v", n)
		}
	}
	if _, ok := b.answer("waits"); ok {
		t.Fatal("the request did not wait for the database, so this test shows nothing")
	}
	b.send("stop", "stop", "")
	sim.standsAfter("a stop while the database waits", time.Now())
}

// The stop is on the broker first. The requests from before it that start
// something, of this person and of another one, never get there.
func TestAStopOvertakesTheDatabase(t *testing.T) {
	t.Parallel()
	for _, cmd := range []string{"stop", "manual_stop"} {
		for _, over := range []string{"socket", "http"} {
			t.Run(cmd+" "+over, func(t *testing.T) {
				t.Parallel()
				pool := newDatabase(t)
				app := startApp(t, pool)
				m := app.sim()
				name := m.name()
				m.listenForCommands()
				m.online("idle")
				app.waitDevice(name, "online", func(d api.DeviceDetail) bool { return d.State != nil })
				b, other := openBrowser(t, app, name), openBrowser(t, app, name)
				drive := m.dev.topic("drive")

				start := func() {
					t.Helper()
					id := b.command("manual_start")
					eq(t, m.mustCmd("manual_start").ID, id)
					m.ack(id, "manual_start", "done", "")
					b.hold(0.4)
					if _, ok := m.dev.nextOnFor(drive, wait); !ok {
						t.Fatal("no setpoint after the start")
					}
				}
				start()

				release := lockTables(t, pool)
				b.write("waits", api.RequestMowerLink{Device: name})
				starts := map[string]string{
					"manual_start": "", "blade": `{"on":true,"rpm":1000}`,
					"path_start": `{"path":"p-1","size":100,"sha256":"` + strings.Repeat("a", 64) + `"}`,
				}
				for c, params := range starts {
					b.send("waiting "+c, c, params)
					other.send("waiting "+c, c, params)
				}
				overHTTP := make(chan int, 1)
				go func() {
					s, _, _ := app.req(app.http, "POST", "/api/devices/"+name+"/commands", map[string]any{"cmd": "manual_start"})
					overHTTP <- s
				}()
				time.Sleep(300 * time.Millisecond) // all of them wait now, and the setpoints go on
				before := 0
				for {
					if _, ok := m.dev.nextOnFor(drive, 20*time.Millisecond); !ok {
						break
					}
					before++
				}
				if before == 0 {
					t.Fatal("the setpoints wait for the database")
				}

				// The login check of HTTP needs a connection to the database: this one opens it.
				eq(t, app.status(app.http, "GET", "/api/auth/me", nil), 200)

				stopped := make(chan int, 1)
				began := time.Now()
				if over == "socket" {
					b.send("halt", cmd, "")
				} else {
					go func() {
						s, _, _ := app.req(app.http, "POST", "/api/devices/"+name+"/commands", map[string]any{"cmd": cmd})
						stopped <- s
					}()
				}
				stop := m.mustCmd(cmd)
				took := time.Since(began)
				t.Logf("%s over %s: on the broker after %v", cmd, over, took.Round(time.Microsecond))
				if took > stopsBroker {
					t.Errorf("%s needed %v", cmd, took)
				}
				// The mower does it, before the entry exists. The person still holds the stick.
				m.ack(stop.ID, cmd, "done", "")
				m.dev.buffered = nil // what came before the stop: the broker keeps the order
				if p, ok := m.dev.nextOnFor(drive, 500*time.Millisecond); ok {
					t.Fatalf("a setpoint after the %s: %s", cmd, p)
				}
				release()

				for _, who := range []*browser{b, other} {
					for c := range starts {
						eventually(t, "the answer to "+c, func() bool { _, ok := who.answer("waiting " + c); return ok })
						r, _ := who.answer("waiting " + c)
						if e, ok := r.V.(api.RpcError); !ok || e.Error.Code != api.CodeConflict || !strings.Contains(e.Error.Message, "a stop came after") {
							t.Errorf("%s after the %s: %+v", c, cmd, r.V)
						}
					}
				}
				eq(t, <-overHTTP, 409)
				if over == "http" {
					eq(t, <-stopped, 202)
				} else {
					eventually(t, "the answer to the stop", func() bool { _, ok := b.answer("halt"); return ok })
					r, _ := b.answer("halt")
					eq(t, r.V.(api.RpcOk).Data.V.(api.RpcCommand).Command.ID, stop.ID)
				}
				app.waitCommand(name, stop.ID, "the entry of the stop", func(c api.Command) bool { return c.State == api.CommandDone && c.FinishedAt != nil })
				if c, ok := m.nextCmd(300 * time.Millisecond); ok {
					t.Fatalf("a command after the %s: %s", cmd, c.Raw)
				}
				if p, ok := m.dev.nextOnFor(drive, 20*time.Millisecond); ok {
					t.Fatalf("a setpoint after the %s: %s", cmd, p)
				}
				start() // a new one works
				b.freeze()
			})
		}
	}
}

// logged is what the server writes to its log while a test looks.
type logged struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	return os.Stderr.Write(p)
}

// A stop that cannot be stored was still sent, and the log says what is missing.
func TestAStopThatCannotBeStored(t *testing.T) {
	pool := newDatabase(t)
	app := startApp(t, pool)
	m := app.sim()
	m.listenForCommands()
	m.online("idle")
	app.waitDevice(m.name(), "online", func(d api.DeviceDetail) bool { return d.State != nil })
	app.exec("ALTER TABLE commands RENAME TO gone")

	var log logged
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	status, _, _ := app.sendCommand(m.name(), map[string]any{"cmd": "stop"})
	eq(t, status, 500)
	m.mustCmd("stop")
	log.mu.Lock()
	defer log.mu.Unlock()
	if !strings.Contains(log.buf.String(), "a stop was sent, but it cannot be stored") {
		t.Fatalf("log: %s", log.buf.String())
	}
}
