package ws

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// lanes is a server whose devices request waits until the test opens it, as
// one that waits for the database. The others note what ran.
type lanes struct {
	open  chan struct{} // for devices
	drive chan struct{} // for drive
	mu    sync.Mutex
	ran   []string
	order []int64
}

func (l *lanes) note(ctx context.Context, what string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ran, l.order = append(l.ran, what), append(l.order, core.Arrival(ctx))
}

func (l *lanes) waitFor(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		l.mu.Lock()
		got = append([]string(nil), l.ran...)
		l.mu.Unlock()
		if strings.Join(got, " ") == strings.Join(want, " ") {
			return
		}
	}
	t.Fatalf("ran %v, want %v", got, want)
}

func laned(t *testing.T) (*Server, *lanes, *websocket.Conn) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	s := New(ctx, func(context.Context, core.CurrentUser) bool { return true })
	l := &lanes{open: make(chan struct{}), drive: make(chan struct{})}
	Handle(s, func(ctx context.Context, _ core.CurrentUser, _ api.RequestDevices) (any, error) {
		l.note(ctx, "devices")
		select {
		case <-l.open:
		case <-ctx.Done():
		}
		return api.RpcPong{}, nil
	})
	Handle(s, func(ctx context.Context, _ core.CurrentUser, req api.RequestDrive) (any, error) {
		l.note(ctx, fmt.Sprintf("drive%v", req.V))
		<-l.drive
		return NoResponse, nil
	})
	Handle(s, func(ctx context.Context, _ core.CurrentUser, req api.RequestCommand) (any, error) {
		if ctx.Err() != nil {
			l.note(ctx, "ended")
		}
		l.note(ctx, req.Cmd)
		return api.RpcPong{}, nil
	})
	Sort(s, func(context.Context, api.RequestDrive) Lane { return Newest })
	Sort(s, func(_ context.Context, req api.RequestCommand) Lane {
		if req.Cmd == "stop" {
			return Now
		}
		return InOrder
	})
	srv := httptest.NewServer(s)
	t.Cleanup(func() { stop(); s.Wait(); srv.Close() })
	return s, l, dial(t, strings.Replace(srv.URL, "http", "ws", 1), func() bool { return true })
}

func ask(t *testing.T, c *websocket.Conn, request string) {
	t.Helper()
	if err := c.Write(context.Background(), websocket.MessageText, []byte(`{"request_id":"r","request":{"op":`+request+`}}`)); err != nil {
		t.Fatal(err)
	}
}

func drive(v int) string { return fmt.Sprintf(`"drive","device":"m1","v":%d,"w":0,"at":0`, v) }

const (
	slow  = `"devices"`
	blade = `"command","device":"m1","cmd":"blade","params":{}`
	halt  = `"command","device":"m1","cmd":"stop","params":{}`
)

// Setpoints and a stop do not wait for a slow request. The others keep their
// order, and each request has its number from its arrival.
func TestLanes(t *testing.T) {
	_, l, c := laned(t)
	readAll(c, func([]byte) {})
	ask(t, c, slow)
	l.waitFor(t, "devices")
	ask(t, c, blade)
	ask(t, c, drive(1))
	l.waitFor(t, "devices", "drive1")
	for v := 2; v <= 5; v++ { // the way to the broker is slow
		ask(t, c, drive(v))
	}
	time.Sleep(50 * time.Millisecond)
	l.drive <- struct{}{}
	l.waitFor(t, "devices", "drive1", "drive5")
	ask(t, c, drive(6)) // waits, until the stop
	ask(t, c, halt)
	l.waitFor(t, "devices", "drive1", "drive5", "stop")
	close(l.drive)
	close(l.open)
	l.waitFor(t, "devices", "drive1", "drive5", "stop", "blade")
	first := l.order[0]
	for i, want := range []int64{0, 2, 6, 8, 1} {
		if l.order[i]-first != want {
			t.Fatalf("arrivals %v", l.order)
		}
	}
	_ = c.CloseNow()
	noGoroutines(t)
}

// More waiting requests than the limit close the socket, and end the slow one.
// The stop before them still runs, with a context that did not end.
func TestAFullQueueClosesTheSocket(t *testing.T) {
	_, l, c := laned(t)
	ended := readAll(c, func([]byte) {})
	ask(t, c, slow)
	l.waitFor(t, "devices")
	ask(t, c, halt)
	for range maxWaiting + 1 {
		ask(t, c, `"ping"`)
	}
	select {
	case err := <-ended:
		if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not closed")
	}
	l.waitFor(t, "devices", "stop")
	noGoroutines(t)
}

// The end of a session counts at once, also while a request runs and the client
// does not answer the close frame. Only a stop from before it still runs.
func TestTheEndOfASession(t *testing.T) {
	s, l, c := laned(t)
	ask(t, c, slow)
	l.waitFor(t, "devices")
	ask(t, c, blade)
	ask(t, c, drive(1))
	l.waitFor(t, "devices", "drive1")
	ask(t, c, drive(2)) // waits
	ask(t, c, `"command","device":"m1","cmd":"blade","params":{}`)
	time.Sleep(50 * time.Millisecond)
	s.EndSessions(func(core.CurrentUser) bool { return false })
	l.drive <- struct{}{}
	l.waitFor(t, "devices", "drive1", "drive2")

	began := time.Now()
	s.EndSessions(func(core.CurrentUser) bool { return true })
	s.EndSessions(func(core.CurrentUser) bool { return true })
	if took := time.Since(began); took > 100*time.Millisecond {
		t.Fatalf("it waited %v", took)
	}
	ask(t, c, drive(3))
	ask(t, c, halt)
	close(l.drive)
	close(l.open)
	time.Sleep(100 * time.Millisecond)
	l.waitFor(t, "devices", "drive1", "drive2")
	if err := <-readAll(c, func([]byte) {}); websocket.CloseStatus(err) != StatusSessionEnded {
		t.Fatal(err)
	}
	noGoroutines(t)
}
