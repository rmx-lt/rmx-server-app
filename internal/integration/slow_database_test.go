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

	"github.com/jackc/pgx/v5"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

// stopsBroker is how long a stop may need to the broker and to this test.
const stopsBroker = 100 * time.Millisecond

// lockTables holds up every request that needs a device or a command, and every
// logout: a session can be read, but not deleted. It has its own connection, so
// all connections of the app stay free for the app.
func lockTables(t *testing.T, pool *db.Pool) (release func()) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	release = func() { _ = conn.Close(ctx) }
	t.Cleanup(release)
	if _, err := conn.Exec(ctx, "BEGIN; LOCK TABLE devices, commands IN ACCESS EXCLUSIVE MODE; LOCK TABLE sessions IN SHARE MODE"); err != nil {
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
				// The app asked for the geometry too. Behind the lock, storing it takes one more connection.
				eventually(t, "the geometry", func() bool {
					return app.status(app.http, "GET", "/api/devices/"+name+"/geometry", nil) == 200
				})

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

// drivers is a simulated mower and pages of the app. The first page drives it.
func drivers(t *testing.T, pages func(app *testApp, name string) []*browser) (*testApp, *sim, []*browser) {
	t.Helper()
	app := startApp(t, newDatabase(t))
	m := app.sim()
	m.listenForCommands()
	m.online("idle")
	bs := pages(app, m.name())
	id := bs[0].command("manual_start")
	eq(t, m.mustCmd("manual_start").ID, id)
	m.ack(id, "manual_start", "done", "")
	bs[0].hold(0.4)
	if _, ok := m.dev.nextOnFor(m.dev.topic("drive"), wait); !ok {
		t.Fatal("no setpoint after the start")
	}
	return app, m, bs
}

// v is the speed of the next setpoint of the mower; false when none comes in time.
func (s *sim) v(within time.Duration) (float64, bool) {
	s.t.Helper()
	body, ok := s.dev.nextOnFor(s.dev.topic("drive"), within)
	if !ok {
		return 0, false
	}
	var sp struct{ V float64 }
	if err := json.Unmarshal(body, &sp); err != nil {
		s.t.Fatal(err)
	}
	return sp.V, true
}

// lastFrom reads the setpoints for a while and returns when the last one with
// speed v came, counted from began.
func (s *sim) lastFrom(v float64, began time.Time) (last time.Duration) {
	s.t.Helper()
	for end := time.Now().Add(700 * time.Millisecond); time.Now().Before(end); {
		if got, ok := s.v(time.Until(end)); ok && got == v {
			last = time.Since(began)
		}
	}
	return last
}

// A logout ends the open sockets of its sessions, and no other ones, while the
// database waits and the page has a request that waits for it.
func TestALogoutEndsTheDriving(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		path   string
		body   any
		status int
		all    bool
	}{
		"logout":     {"/api/auth/logout", nil, 204, false},
		"logout-all": {"/api/auth/logout-all", nil, 204, true},
		"new login":  {"/api/auth/login", map[string]string{"username": user, "password": password}, 200, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, m, bs := drivers(t, func(app *testApp, name string) []*browser {
				phone := *app
				phone.cookie = sessionCookie(t, app.login(user, password))
				return []*browser{openBrowser(t, app, name), openBrowser(t, app, name), openBrowser(t, &phone, name)}
			})
			b, tab, phone := bs[0], bs[1], bs[2]
			release := lockTables(t, app.pool)
			b.write("waits", api.RequestMowerLink{Device: b.name})
			b.send("queued", "manual_start", "")
			time.Sleep(200 * time.Millisecond)

			answer := make(chan int, 1)
			began := time.Now()
			go func() {
				s, _, _ := app.req(app.http, "POST", c.path, c.body)
				answer <- s
			}()
			last := m.lastFrom(0.4, began)
			t.Logf("the last setpoint came %v after the request", last)
			if last > stopsBroker {
				t.Errorf("a setpoint %v after the %s", last, name)
			}
			select {
			case s := <-answer:
				t.Fatalf("the %s did not wait for the database (%d), so this test shows nothing", name, s)
			default:
			}
			ended := func(b *browser) bool {
				b.mu.Lock()
				defer b.mu.Unlock()
				return b.closed && b.code == 4001
			}
			eventually(t, "the end of the socket", func() bool { return ended(b) && ended(tab) })
			// One that opens while the logout waits ends with it.
			late := openBrowser(t, app, b.name)
			eq(t, ended(phone), c.all)
			release()
			eq(t, <-answer, c.status)
			eventually(t, "the end of the late socket", func() bool { return ended(late) })
			if !c.all {
				phone.link() // still works
			}
			if c, ok := m.nextCmd(300 * time.Millisecond); ok {
				t.Fatalf("a command after the %s: %s", name, c.Raw)
			}
		})
	}
}

// The setpoints belong to the other person as soon as the mower did their
// manual_start, also while a message before the ack waits for the database.
func TestAChangeOfDriverDoesNotWaitForTheDatabase(t *testing.T) {
	t.Parallel()
	app, m, bs := drivers(t, func(app *testApp, name string) []*browser {
		return []*browser{openBrowser(t, app, name), openBrowser(t, app, name)}
	})
	first, second := bs[0], bs[1]
	second.hold(-0.2)
	id := second.command("manual_start") // the mower is idle after a fault
	eq(t, m.mustCmd("manual_start").ID, id)

	lockTables(t, app.pool)
	m.pub("status", "online") // waits for the table
	time.Sleep(200 * time.Millisecond)
	m.dev.buffered = nil
	if v, ok := m.v(wait); !ok || v != 0.4 {
		t.Fatalf("before the ack: %v %v", v, ok)
	}
	began := time.Now()
	m.ack(id, "manual_start", "done", "")
	last := m.lastFrom(0.4, began)
	t.Logf("the last setpoint of the first person came %v after the ack", last)
	if last > stopsBroker {
		t.Errorf("a setpoint of the first person %v after the ack", last)
	}
	if v, ok := m.v(wait); !ok || v != -0.2 {
		t.Errorf("the second person does not drive: %v %v", v, ok)
	}
	first.freeze()
	second.freeze()
}
