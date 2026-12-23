//go:build integration

// Driving through the server, with the real server, the real devsim and the
// broker: when the setpoints stop, for any reason, the mower stands within
// 0.5 s, and it does not move again by itself (wiki Mower-Protocol §9). Also:
// one browser drives at a time, and stop works from every one (§17.4).
//
// Covers: mower

package integration

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

const (
	// stopsWithin is the goal of §9: the mower waits 0.4 s, and the rest is for
	// the way to it, the steps of the simulator (20 ms) and this test.
	stopsWithin = 500 * time.Millisecond
	ownDriving  = "drive"
)

// proxy is a TCP connection that a test can stall (the bytes arrive later, as
// after a dead spot of the mobile network) or cut.
type proxy struct {
	addr, target string
	mu           sync.Mutex
	open         *sync.Cond
	stalled, cut bool
	conns        []net.Conn
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{addr: ln.Addr().String(), target: target}
	p.open = sync.NewCond(&p.mu)
	t.Cleanup(func() { _ = ln.Close(); p.set(false, true) })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			p.serve(in)
		}
	}()
	return p
}

func (p *proxy) serve(in net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out, err := net.Dial("tcp", p.target)
	if err != nil || p.cut {
		_ = in.Close()
		return
	}
	p.conns = append(p.conns, in, out)
	for _, c := range [][2]net.Conn{{in, out}, {out, in}} {
		go func() {
			defer c[0].Close()
			defer c[1].Close()
			buf := make([]byte, 32*1024)
			for {
				n, err := c[0].Read(buf)
				p.mu.Lock()
				for p.stalled && !p.cut {
					p.open.Wait()
				}
				p.mu.Unlock()
				if n > 0 {
					if _, err := c[1].Write(buf[:n]); err != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}
}

func (p *proxy) set(stalled, cut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stalled, p.cut = stalled, cut
	if cut {
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.conns = nil
	}
	p.open.Broadcast()
}

// browser is a page with the driving screen: it sends a setpoint every 100 ms
// while the test holds the stick.
type browser struct {
	t     *testing.T
	c     *websocket.Conn
	name  string
	began time.Time

	mu      sync.Mutex
	v       float64
	holding bool
	last    time.Time // when the last setpoint went out
	answers map[string]api.RpcResult
	refused int // setpoints
	closed  bool
	code    websocket.StatusCode // of the close
}

func openBrowser(t *testing.T, app *testApp, name string) *browser {
	t.Helper()
	b := &browser{t: t, c: app.ws().c, name: name, began: time.Now(), answers: map[string]api.RpcResult{}}
	b.c.SetReadLimit(1 << 20)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go func() {
		for {
			_, data, err := b.c.Read(ctx)
			var m api.ServerMessage
			b.mu.Lock()
			if err != nil {
				b.closed, b.code = true, websocket.CloseStatus(err)
				b.mu.Unlock()
				return
			}
			if json.Unmarshal(data, &m) == nil {
				if r, ok := m.V.(api.MsgResponse); ok {
					if r.Response.RequestID == ownDriving {
						b.refused++
					} else {
						b.answers[r.Response.RequestID] = r.Response.Result
					}
				}
			}
			b.mu.Unlock()
		}
	}()
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for range tick.C {
			b.mu.Lock()
			if b.holding && !b.closed {
				b.last = time.Now()
				b.write(ownDriving, api.RequestDrive{Device: name, V: b.v, At: float64(time.Since(b.began).Microseconds()) / 1000})
			}
			b.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
		}
	}()
	return b
}

func (b *browser) write(id string, req any) {
	body, _ := json.Marshal(api.RequestEnvelope{RequestID: id, Request: api.Request{V: req}})
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_ = b.c.Write(ctx, websocket.MessageText, body)
}

// hold pushes the stick forward or backward; the setpoints go on until letGo.
func (b *browser) hold(v float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.v, b.holding = v, true
}

// freeze is a page that does nothing any more; it returns when its last setpoint went out.
func (b *browser) freeze() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.holding = false
	return b.last
}

func (b *browser) ask(id string, req any) any {
	b.t.Helper()
	b.write(id, req)
	var r api.RpcResult
	eventually(b.t, "the answer to "+id, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		var ok bool
		r, ok = b.answers[id]
		delete(b.answers, id)
		return ok
	})
	ok, isOk := r.V.(api.RpcOk)
	if !isOk {
		b.t.Fatalf("%s: %+v", id, r.V)
	}
	return ok.Data.V
}

func (b *browser) command(cmd string) string {
	b.t.Helper()
	return b.ask(cmd, api.RequestCommand{Device: b.name, Cmd: cmd}).(api.RpcCommand).Command.ID
}

func (b *browser) link() api.MowerLink {
	b.t.Helper()
	return b.ask("link", api.RequestMowerLink{Device: b.name}).(api.MowerLink)
}

// drivenSim is the simulated mower as a person next to it sees it.
type drivenSim struct {
	t       *testing.T
	control string
}

type simNow struct {
	Mode        string
	Control     string
	Left, Right float64
}

func (s drivenSim) now() (n simNow) {
	s.t.Helper()
	res, err := http.Get("http://" + s.control + "/now")
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return decode[simNow](s.t, body)
}

func (s drivenSim) waitUntil(what string, ok func(simNow) bool) {
	s.t.Helper()
	eventually(s.t, what, func() bool { return ok(s.now()) })
}

func (s drivenSim) forward() {
	s.t.Helper()
	s.waitUntil("driving forward", func(n simNow) bool { return n.Left > 0.2 && n.Right > 0.2 })
}

// standsAfter measures how long after `since` the wheels stand.
func (s drivenSim) standsAfter(why string, since time.Time) {
	s.t.Helper()
	for {
		n := s.now()
		took := time.Since(since)
		if n.Left == 0 && n.Right == 0 {
			s.t.Logf("%s: the wheels stand %d ms later", why, took.Milliseconds())
			if took > stopsWithin {
				s.t.Errorf("%s: %v, longer than %v", why, took, stopsWithin)
			}
			return
		}
		if took > 5*time.Second {
			s.t.Fatalf("%s: the mower still drives: %+v", why, n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (s drivenSim) staysStill(why string) {
	s.t.Helper()
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if n := s.now(); n.Left != 0 || n.Right != 0 {
			s.t.Fatalf("%s: the mower moves again by itself: %+v", why, n)
		}
	}
}

// startsDriving presses Start and pushes the stick, from any mode.
func (s drivenSim) startsDriving(b *browser) {
	s.t.Helper()
	b.command("stop")
	b.command("manual_start")
	b.hold(0.4)
	s.forward()
}

// throughProxy is the app for a browser behind p.
func (a *testApp) throughProxy(p *proxy) *testApp {
	c := *a
	c.base = "http://" + p.addr
	return &c
}

func TestTheMowerStopsWhenTheBrowserDoes(t *testing.T) {
	t.Parallel()
	app := startApp(t, newDatabase(t))
	name := "it-" + randomHex(4)
	sim := drivenSim{t, startDevsimNamed(t, app, name)}

	a := openBrowser(t, app, name)
	sim.startsDriving(a)
	at := a.freeze()
	sim.standsAfter("the page is frozen", at)
	eq(t, sim.now().Mode, "manual")

	sim.startsDriving(a)
	at = a.freeze()
	_ = a.c.CloseNow()
	sim.standsAfter("the tab is closed", at)
	sim.staysStill("the tab is closed")

	b := openBrowser(t, app, name)
	b.hold(0.4)
	sim.staysStill("the page is open again, and nobody pressed Start")
	sim.startsDriving(b)
	at = time.Now()
	b.command("stop") // what the page sends when it is hidden
	sim.standsAfter("the page is hidden", at)
	sim.waitUntil("idle", func(n simNow) bool { return n.Mode == "idle" })
	b.freeze()

	// A dead spot: the setpoints of two seconds arrive later, all at once.
	p := newProxy(t, app.base[len("http://"):])
	c := openBrowser(t, app.throughProxy(p), name)
	sim.startsDriving(c)
	p.set(true, false)
	sim.standsAfter("the network is lost", time.Now())
	time.Sleep(2 * time.Second)
	c.freeze()
	time.Sleep(500 * time.Millisecond)
	p.set(false, false)
	sim.staysStill("the old setpoints arrive")
	// The connection is good again: the same page goes on.
	c.hold(0.4)
	sim.forward()
	c.freeze()
}

// pinging is the app for a browser that calls onPing for each ping of the server.
func (a *testApp) pinging(onPing func() bool) *testApp {
	c := *a
	c.onPing = onPing
	return &c
}

// The ping of the server comes 30 s after the page opens. A late answer must
// not stop the mower; without an answer the server closes the page 10 s later.
func TestThePingOfTheServerWhileDriving(t *testing.T) {
	t.Parallel()
	app := startApp(t, newDatabase(t))
	slow, mute := "it-"+randomHex(4), "it-"+randomHex(4)
	slowSim, muteSim := drivenSim{t, startDevsimNamed(t, app, slow)}, drivenSim{t, startDevsimNamed(t, app, mute)}
	pings := make(chan struct{}, 8)
	a := openBrowser(t, app.pinging(func() bool { time.Sleep(200 * time.Millisecond); pings <- struct{}{}; return true }), slow)
	b := openBrowser(t, app.pinging(func() bool { return false }), mute)
	slowSim.startsDriving(a)
	muteSim.startsDriving(b)

	closed := func(b *browser) bool { b.mu.Lock(); defer b.mu.Unlock(); return b.closed }
	moved := time.Now()
	for end := time.Now().Add(50 * time.Second); !closed(b); time.Sleep(20 * time.Millisecond) {
		// A busy computer can hold up the setpoints for a moment, so not each short stop is a fault.
		if n := slowSim.now(); n.Left > 0 && n.Right > 0 {
			moved = time.Now()
		} else if time.Since(moved) > time.Second {
			t.Fatalf("the mower stopped during the drive: %+v", n)
		}
		if time.Now().After(end) {
			t.Fatal("the page that does not answer the ping is still open")
		}
	}
	muteSim.standsAfter("the page does not answer the ping", b.freeze())
	muteSim.staysStill("the page is closed")
	if len(pings) != 1 || closed(a) {
		t.Fatalf("%d pings, closed: %v", len(pings), closed(a))
	}
	slowSim.forward()
	a.freeze()
}

func TestTheMowerStopsWithoutTheBroker(t *testing.T) {
	t.Parallel()
	p := newProxy(t, net.JoinHostPort(os.Getenv("MQTT_HOST"), os.Getenv("MQTT_PORT")))
	_, port, _ := net.SplitHostPort(p.addr)
	app := startAppOptions(t, newDatabase(t), appOptions{env: map[string]string{"MQTT_HOST": "127.0.0.1", "MQTT_PORT": port}})
	name := "it-" + randomHex(4)
	sim := drivenSim{t, startDevsimNamed(t, app, name)}
	b := openBrowser(t, app, name)

	sim.startsDriving(b)
	p.set(false, true)
	sim.standsAfter("the broker is gone", time.Now())
	eventually(t, "the page hears of it", func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.refused > 0 })
	eq(t, b.link().Reachable, false)
	p.set(false, false)
	eventuallyLong(t, "the broker is back", func() bool { return b.link().Reachable })
	sim.staysStill("the broker is back, and the stick is still held")

	// Now without an error: the bytes wait on the way.
	sim.startsDriving(b)
	p.set(true, false)
	sim.standsAfter("the broker is silent", time.Now())
	b.freeze()
	time.Sleep(1200 * time.Millisecond) // §9: a setpoint of more than 1 s ago is dropped
	p.set(false, false)
	sim.staysStill("the old setpoints arrive")
}

func TestTheMowerStopsWhenTheServerRestarts(t *testing.T) {
	t.Parallel()
	prefix := "mower/it-" + randomHex(8)
	env := map[string]string{"MQTT_TOPIC_PREFIX": prefix, "MQTT_CLIENT_ID": "server-" + randomHex(8)}
	first := newDatabase(t)
	second, err := db.Connect(context.Background(), first.Config().ConnString(), 5)
	if err != nil {
		t.Fatal(err)
	}
	app := startAppOptions(t, first, appOptions{env: env})
	app.prefix = prefix
	name := "it-" + randomHex(4)
	sim := drivenSim{t, startDevsimNamed(t, app, name)}

	b := openBrowser(t, app, name)
	sim.startsDriving(b)
	at := time.Now()
	app.shutdown()
	sim.standsAfter("the server stops", at)

	app = startAppOptions(t, second, appOptions{env: env, sameDatabase: true})
	app.prefix = prefix
	b = openBrowser(t, app, name)
	b.hold(0.4)
	eventually(t, "the mower is back", func() bool { return b.link().Reachable })
	sim.staysStill("the server is back, and the stick is still held")
	if d := b.link().Driver; d != nil {
		t.Fatalf("driver %s", *d)
	}
	sim.startsDriving(b)
	b.freeze()
}

func TestOneBrowserDrivesAtATime(t *testing.T) {
	t.Parallel()
	app := startApp(t, newDatabase(t))
	name := "it-" + randomHex(4)
	sim := drivenSim{t, startDevsimNamed(t, app, name)}
	a, b := openBrowser(t, app, name), openBrowser(t, app, name)

	sim.startsDriving(a)
	b.hold(-0.4) // it did not start: nothing of it arrives
	for range 20 {
		if n := sim.now(); n.Left < 0.2 {
			t.Fatalf("two browsers drive: %+v", n)
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Start does not take the mower from the other one.
	refused := b.command("manual_start")
	app.waitCommand(name, refused, "refused", func(c api.Command) bool { return c.State == api.CommandFailed && *c.Error == "wrong_mode" })
	if d := b.link().Driver; d == nil || *d == refused {
		t.Fatalf("driver %v", d)
	}
	sim.forward()

	at := time.Now()
	b.command("stop")
	sim.standsAfter("the other browser presses Stop", at)
	id := b.command("manual_start")
	sim.waitUntil("the other browser drives backward, although the first one still holds its stick", func(n simNow) bool { return n.Left < -0.2 })
	eq(t, *a.link().Driver, id)
	for range 20 {
		if n := sim.now(); n.Left > 0 {
			t.Fatalf("two browsers drive: %+v", n)
		}
		time.Sleep(25 * time.Millisecond)
	}
	b.command("stop")
	sim.waitUntil("idle", func(n simNow) bool { return n.Mode == "idle" })

	// A phone on the Wi-Fi of the mower has control.
	setSwitch(t, sim.control, "direct-link", "on")
	eq(t, sim.now().Control, "link")
	refused = b.command("manual_start")
	app.waitCommand(name, refused, "refused", func(c api.Command) bool { return c.State == api.CommandFailed && *c.Error == "not_in_control" })
	sim.staysStill("the browsers hold their sticks")
	a.command("stop")
	sim.waitUntil("stop works from here too", func(n simNow) bool { return n.Mode == "idle" })
	sim.startsDriving(a)
	a.freeze()
	b.freeze()
}
