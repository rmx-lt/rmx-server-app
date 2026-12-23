package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// pinged is a server with short pings that counts the setpoints it gets.
func pinged(t *testing.T, interval, timeout time.Duration) (s *Server, got *atomic.Int64, url string) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	s, got = New(ctx, func(context.Context, core.CurrentUser) bool { return true }), &atomic.Int64{}
	s.pingInterval, s.pongTimeout = interval, timeout
	Handle(s, func(context.Context, core.CurrentUser, api.RequestDrive) (any, error) {
		got.Add(1)
		return NoResponse, nil
	})
	srv := httptest.NewServer(s)
	t.Cleanup(func() { stop(); s.Wait(); srv.Close() })
	return s, got, strings.Replace(srv.URL, "http", "ws", 1)
}

// dial connects a client that calls onPing for each ping, and answers it if that is true.
func dial(t *testing.T, url string, onPing func() bool) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{
		OnPingReceived: func(context.Context, []byte) bool { return onPing() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

// readAll reads until the connection ends; the channel then gives the error.
func readAll(c *websocket.Conn, each func([]byte)) <-chan error {
	ended := make(chan error, 1)
	go func() {
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				ended <- err
				return
			}
			each(data)
		}
	}()
	return ended
}

func setpoint(c *websocket.Conn) error {
	return c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"request_id":"d","request":{"op":"drive","device":"m1","v":0.5,"w":0,"at":0}}`))
}

// noGoroutines waits until no goroutine of a socket is left.
func noGoroutines(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		stacks := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "serveSocket") {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("a goroutine of the socket is left:\n%s", stacks)
		}
	}
}

// A drive over a slow link: a setpoint each 100 ms arrives before the pong.
func TestALatePongDoesNotEndTheDrive(t *testing.T) {
	_, got, url := pinged(t, 400*time.Millisecond, time.Second)
	var pings atomic.Int64
	c := dial(t, url, func() bool {
		time.Sleep(200 * time.Millisecond)
		pings.Add(1)
		return true
	})
	ended := readAll(c, func([]byte) {})

	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	sent := int64(0)
	// Three pings, and the time in which the third one could still fail.
	began := time.Now()
	var third time.Time
	for third.IsZero() || time.Since(third) < 1200*time.Millisecond {
		select {
		case err := <-ended:
			t.Fatalf("closed after %v, %d pings and %d of %d setpoints: %v", time.Since(began), pings.Load(), got.Load(), sent, err)
		case <-tick.C:
			if err := setpoint(c); err != nil {
				t.Fatal(err)
			}
			sent++
		}
		if third.IsZero() && pings.Load() >= 3 {
			third = time.Now()
		}
		if time.Since(began) > 10*time.Second {
			t.Fatalf("only %d pings", pings.Load())
		}
	}
	for end := time.Now().Add(3 * time.Second); got.Load() != sent; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d setpoints arrived, %d sent", got.Load(), sent)
		}
	}
	_ = c.CloseNow()
	noGoroutines(t)
}

// A client that sends but never answers the ping is closed, and its setpoints end.
func TestAClientWithoutAPongIsClosed(t *testing.T) {
	s, got, url := pinged(t, 200*time.Millisecond, 300*time.Millisecond)
	c := dial(t, url, func() bool { return false })
	ended := readAll(c, func([]byte) {})
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for late := time.After(5 * time.Second); ; {
		select {
		case <-tick.C:
			_ = setpoint(c)
			continue
		case <-ended:
		case <-late:
			t.Fatal("still open")
		}
		break
	}
	s.Wait()
	noGoroutines(t)
	last := got.Load()
	if last == 0 {
		t.Fatal("no setpoint arrived before the close")
	}
	_ = setpoint(c)
	time.Sleep(50 * time.Millisecond)
	if got.Load() != last {
		t.Fatal("a setpoint arrived after the close")
	}
}

// Pings, answers and pushes at the same time: each message arrives whole (run with -race).
func TestPingsAnswersAndPushesTogether(t *testing.T) {
	const n = 200
	s, _, url := pinged(t, time.Millisecond, 5*time.Second)
	c := dial(t, url, func() bool { return true })
	var answers, pushes, broken atomic.Int64
	ended := readAll(c, func(data []byte) {
		var m api.ServerMessage
		if err := json.Unmarshal(data, &m); err != nil {
			broken.Add(1)
		} else if r, ok := m.V.(api.MsgResponse); ok && r.Response.RequestID == "pushed" {
			pushes.Add(1)
		} else {
			answers.Add(1)
		}
	})
	ask := func(i int) {
		t.Helper()
		if err := c.Write(context.Background(), websocket.MessageText, fmt.Appendf(nil, `{"request_id":"p%d","request":{"op":"ping"}}`, i)); err != nil {
			t.Fatal(err)
		}
	}
	ask(0) // its answer shows that the socket gets pushes
	for end := time.Now().Add(3 * time.Second); answers.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no answer")
		}
	}
	for i := 1; i < n; i++ {
		s.Push(api.ServerMessage{V: api.MsgResponse{Response: api.ResponseEnvelope{
			RequestID: "pushed", Result: api.RpcResult{V: api.RpcOk{Data: api.RpcData{V: api.RpcPong{}}}},
		}}})
		ask(i)
		time.Sleep(time.Millisecond)
	}
	for end := time.Now().Add(5 * time.Second); answers.Load() != n || pushes.Load() != n-1; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-ended:
			t.Fatal(err)
		default:
		}
		if time.Now().After(end) {
			t.Fatalf("%d answers, %d pushes, %d broken", answers.Load(), pushes.Load(), broken.Load())
		}
	}
}
