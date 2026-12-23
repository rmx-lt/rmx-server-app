// Package ws is the WebSocket transport at /ws: the connections
// (keep-alive, session re-check, close codes, shutdown), the routing of each
// request op to its handler, and the push of server events to every open
// socket. It is the only package that imports coder/websocket.
//
// Client to server: RequestEnvelope JSON text frames.
// Server to client: ServerMessage JSON, the response to each request, and
// pushed events.
//
// Domains register their ops with Handle; ping is built in. A handler that
// returns NoResponse and no error sends no response, for requests that are a
// stream (live-driving setpoints at 10 Hz).
//
// The requests of a socket run one after another. Sort lets a request leave
// that queue, so that it does not wait for a slow one before it (see Lane).
package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/events"
)

const (
	// pingInterval keeps idle connections alive through proxies and detects dead peers.
	pingInterval = 30 * time.Second
	// pongTimeout is how long a client may take to answer a ping.
	pongTimeout = 10 * time.Second
	// maxMessageSize is the largest frame accepted from a client.
	maxMessageSize = 64 * 1024
	writeTimeout   = 10 * time.Second
	// closeTimeout is how long to wait for a client to answer our close frame.
	closeTimeout = 2 * time.Second
	// maxWaiting is how many requests of a socket may wait. One that sends more
	// than the server can do is closed.
	maxWaiting = 64

	// StatusSessionEnded is the close code sent when the session behind the
	// socket has ended (logout, timeout, password change). The client then
	// shows the login form.
	StatusSessionEnded websocket.StatusCode = 4001
)

// SessionCheck reports whether the session of user is still valid. A socket
// stays open for hours, so it is asked again with every keep-alive ping.
type SessionCheck func(ctx context.Context, user core.CurrentUser) bool

// NoResponse is what a handler returns, with a nil error, to send no response.
var NoResponse = &struct{ noResponse bool }{true}

// Then is what a handler returns to do something after its answer went out.
type Then struct {
	Data any
	Do   func()
}

type handler func(ctx context.Context, user core.CurrentUser, req any) (any, error)

// Lane is how a request waits for the ones before it on its socket.
type Lane int

const (
	// InOrder runs after all earlier ones of this lane. It is the default.
	InOrder Lane = iota
	// Newest runs beside the others. While one runs, only the newest one waits.
	Newest
	// Now runs at once, also after the socket closed, and drops the waiting Newest one.
	Now
)

// Server serves the WebSocket connections.
type Server struct {
	// ctx ends when the server is asked to stop; sockets close then.
	ctx          context.Context
	sessionValid SessionCheck
	handlers     map[reflect.Type]handler
	sorters      map[reflect.Type]func(ctx context.Context, req any) Lane
	push         *events.Bus[api.ServerMessage]
	// sockets counts the open WebSockets: they are hijacked, so
	// http.Server.Shutdown does not wait for them.
	sockets sync.WaitGroup
	// open has a func for each open socket that ends it if its user matches.
	openMu sync.Mutex
	open   map[*core.Socket]func(match func(core.CurrentUser) bool)
	// pingInterval and pongTimeout are the constants; tests shorten them.
	pingInterval, pongTimeout time.Duration
}

// New returns a Server whose sockets close when ctx ends. sessionValid is
// asked on every keep-alive ping.
func New(ctx context.Context, sessionValid SessionCheck) *Server {
	s := &Server{
		ctx: ctx, sessionValid: sessionValid, handlers: map[reflect.Type]handler{},
		sorters: map[reflect.Type]func(context.Context, any) Lane{}, push: events.New[api.ServerMessage](),
		open:         map[*core.Socket]func(func(core.CurrentUser) bool){},
		pingInterval: pingInterval, pongTimeout: pongTimeout,
	}
	Handle(s, func(context.Context, core.CurrentUser, api.RequestPing) (any, error) { return api.RpcPong{}, nil })
	return s
}

// Handle routes requests whose variant is T to fn. fn returns a variant of
// api.RpcData, or an error (an *apperr.Error keeps its code). Call it before
// serving.
func Handle[T any](s *Server, fn func(ctx context.Context, user core.CurrentUser, req T) (any, error)) {
	s.handlers[reflect.TypeFor[T]()] = func(ctx context.Context, user core.CurrentUser, req any) (any, error) {
		return fn(ctx, user, req.(T))
	}
}

// Sort lets fn choose the lane of each request whose variant is T. fn runs when
// the request arrives, before any later one is read, so it must not wait for
// anything. Call it before serving.
func Sort[T any](s *Server, fn func(ctx context.Context, req T) Lane) {
	s.sorters[reflect.TypeFor[T]()] = func(ctx context.Context, req any) Lane { return fn(ctx, req.(T)) }
}

// Push sends msg to every open socket. It never blocks; a socket too slow to
// keep up is closed (the client reconnects and loads again).
func (s *Server) Push(msg api.ServerMessage) { s.push.Publish(msg) }

// EndSessions closes the sockets of every user that match accepts, because their
// session ended. It does not wait for them: when it returns, their requests count
// no more, except the ones of the lane Now that arrived already.
func (s *Server) EndSessions(match func(core.CurrentUser) bool) {
	s.openMu.Lock()
	defer s.openMu.Unlock()
	for _, end := range s.open {
		end(match)
	}
}

// Wait returns when every socket has closed.
func (s *Server) Wait() { s.sockets.Wait() }

// ServeHTTP upgrades the request. It must only be reached with a valid
// session (the router's Protected group) and after the Origin check.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, _ := core.UserFrom(r.Context())
	s.sockets.Add(1)
	defer s.sockets.Done()
	// The library's own Origin check compares with the Host header, which is
	// wrong behind a proxy; ours (auth.CheckOrigin) has already run.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept has answered the client
	}
	conn.SetReadLimit(maxMessageSize)
	s.serveSocket(conn, user)
}

func (s *Server) serveSocket(conn *websocket.Conn, user core.CurrentUser) {
	ctx, cancel := context.WithCancel(core.WithSocket(context.Background()))
	defer cancel()
	defer conn.CloseNow()

	slog.Debug("websocket connected", "username", user.Username)
	defer slog.Debug("websocket disconnected")

	pushed := s.push.Subscribe()
	defer pushed.Close()

	send := func(msg api.ServerMessage) bool {
		body, err := json.Marshal(msg)
		if err != nil {
			slog.Error("encoding a websocket message failed", "error", err)
			return false
		}
		wctx, wcancel := context.WithTimeout(ctx, writeTimeout)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, body) == nil
	}
	serve := func(r request) bool {
		response, answer, then := s.respond(r.ctx, user, r.env, r.failure)
		ok := !answer || send(api.ServerMessage{V: api.MsgResponse{Response: response}})
		if then != nil {
			then()
		}
		return ok
	}

	socket := core.SocketFrom(ctx)
	closeWith := func(code websocket.StatusCode, reason string) {
		socket.End()
		closeWithin(conn, cancel, code, reason)
	}
	// Not over the loop below: that one can wait for a request.
	s.openMu.Lock()
	s.open[socket] = func(match func(core.CurrentUser) bool) {
		if socket.Ended() || !match(user) {
			return
		}
		socket.End()
		s.sockets.Add(1)
		go func() {
			defer s.sockets.Done()
			closeWith(StatusSessionEnded, "session ended")
		}()
	}
	s.openMu.Unlock()
	defer func() {
		s.openMu.Lock()
		defer s.openMu.Unlock()
		delete(s.open, socket)
	}()

	// A reader goroutine, so pings can be answered and a close noticed while a
	// request runs. It never waits for a request.
	queue, newest := make(chan request, maxWaiting), make(chan request, 1)
	running := make(chan struct{}, maxWaiting) // the ones of the lane Now
	s.sockets.Add(1)                           // a stop that it reads last still counts
	go func() {
		defer s.sockets.Done()
		defer close(queue)
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil {
				slog.Debug("websocket read ended", "error", err)
				return
			}
			if kind != websocket.MessageText || socket.Ended() {
				continue // binary frames are ignored
			}
			r := request{ctx: core.Arrive(ctx)}
			r.env, r.failure = ParseRequest(data)
			lane := InOrder
			if sorter := s.sorters[reflect.TypeOf(r.env.Request.V)]; sorter != nil && r.failure == nil {
				lane = sorter(r.ctx, r.env.Request.V)
			}
			full := false
			switch lane {
			case Newest:
				drop(newest)
				newest <- r // has room: only this goroutine fills it
			case Now:
				drop(newest)
				select {
				case running <- struct{}{}:
					r.ctx = context.WithoutCancel(r.ctx)
					s.sockets.Add(1)
					go func() {
						defer s.sockets.Done()
						defer func() { <-running }()
						serve(r)
					}()
				default:
					full = true
				}
			default:
				select {
				case queue <- r:
				default:
					full = true
				}
			}
			if full {
				closeWith(websocket.StatusTryAgainLater, "too many requests, reconnect")
				cancel()
				return
			}
		}
	}()
	go func() {
		for {
			select {
			case r := <-newest:
				if !socket.Ended() {
					serve(r)
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	ping := time.NewTicker(s.pingInterval)
	defer ping.Stop()
	for {
		select {
		case r, ok := <-queue:
			// Closed when the reader ended, after the requests that it read.
			if !ok {
				return
			}
			if socket.Ended() {
				continue // until the client answered the close frame
			}
			if !serve(r) && !socket.Ended() {
				return
			}

		case msg, ok := <-pushed.C:
			if !ok {
				closeWith(websocket.StatusTryAgainLater, "too slow, reconnect")
				return
			}
			if !socket.Ended() && !send(msg) && !socket.Ended() {
				return
			}

		case <-ping.C:
			if !s.sessionValid(ctx, user) {
				closeWith(StatusSessionEnded, "session ended")
				return
			}
			// Not in this loop: a slow client must not hold up its own requests.
			go func() {
				pctx, pcancel := context.WithTimeout(ctx, s.pongTimeout)
				defer pcancel()
				if conn.Ping(pctx) != nil {
					_ = conn.CloseNow() // ends the reader, and with it the loop
				}
			}()

		case <-s.ctx.Done():
			closeWith(websocket.StatusGoingAway, "server shutting down")
			return
		}
	}
}

// request is one that arrived; failure is the answer to one that cannot be read.
type request struct {
	ctx     context.Context
	env     api.RequestEnvelope
	failure *api.ResponseEnvelope
}

// drop empties the slot of the newest request.
func drop(slot chan request) {
	select {
	case <-slot:
	default:
	}
}

// respond answers one request; the bool is false when the handler chose not to
// answer. The func, if there is one, is for after the answer.
func (s *Server) respond(ctx context.Context, user core.CurrentUser, env api.RequestEnvelope, failure *api.ResponseEnvelope) (api.ResponseEnvelope, bool, func()) {
	if failure != nil {
		return *failure, true, nil
	}
	var result api.RpcResult
	h, ok := s.handlers[reflect.TypeOf(env.Request.V)]
	if !ok { // a variant added to the union but not handled
		result.V = api.RpcError{Error: api.ApiError{Code: api.CodeInternal, Message: "request not supported"}}
		return api.ResponseEnvelope{RequestID: env.RequestID, Result: result}, true, nil
	}
	data, err := h(ctx, user, env.Request.V)
	if err == nil && data == any(NoResponse) {
		return api.ResponseEnvelope{}, false, nil
	}
	var do func()
	if t, ok := data.(Then); ok {
		data, do = t.Data, t.Do
	}
	if err != nil {
		e := apperr.From(err)
		e.Log()
		result.V = api.RpcError{Error: e.API()}
	} else {
		result.V = api.RpcOk{Data: api.RpcData{V: data}}
	}
	return api.ResponseEnvelope{RequestID: env.RequestID, Result: result}, true, do
}

// ParseRequest parses a RequestEnvelope. On failure it returns the error
// response to send, keeping the request_id if the message had one.
func ParseRequest(payload []byte) (api.RequestEnvelope, *api.ResponseEnvelope) {
	var env api.RequestEnvelope
	err := api.Unmarshal(payload, &env)
	if err == nil {
		return env, nil
	}
	var partial struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(payload, &partial)
	return env, &api.ResponseEnvelope{
		RequestID: partial.RequestID,
		Result: api.RpcResult{V: api.RpcError{Error: api.ApiError{
			Code:    api.CodeBadRequest,
			Message: fmt.Sprintf("invalid request: %v", err),
		}}},
	}
}

// closeWithin sends a close frame and waits for the client's answer, but not
// longer than closeTimeout: a client that has stopped reading must not hold up
// a shutdown. Then cancel (the context of the reader goroutine) drops the connection.
func closeWithin(conn *websocket.Conn, cancel context.CancelFunc, code websocket.StatusCode, reason string) {
	done := make(chan struct{})
	go func() {
		_ = conn.Close(code, reason)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeTimeout):
		cancel()
		<-done
	}
}
