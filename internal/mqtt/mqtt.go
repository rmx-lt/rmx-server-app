// Package mqtt is the server's broker client (paho.golang, plain TCP to the
// broker on the internal network), the topic grammar
// <prefix>/<device>/<suffix>, and the routing of a suffix to its handler.
// It is the only package that imports paho.
//
//   - Domains register a handler per suffix (Handle) before Start; the client
//     subscribes to <prefix>/+/<suffix> for each, and answers with Publish on
//     the device's own topics.
//   - HandleOrdered does the same for suffixes whose messages must be handled
//     one at a time, in the order they arrived (over all these suffixes
//     together): state, catalogues, telemetry and acks depend on it. Such a
//     suffix may end in "/#" ("metrics/#").
//   - It keeps a retained "online" on <prefix>/status/server, replaced by
//     "offline" on clean shutdown or, via the last will, when the connection dies.
//
// The server speaks MQTT 5 (all paho.golang offers); the broker accepts 3.1.1
// and 5 clients side by side, and the topic scheme needs nothing from v5, so
// small device clients can use either.
package mqtt

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"

	"github.com/rmx-lt/rmx-server-app/internal/config"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

const (
	statusOnline  = "online"
	statusOffline = "offline"
	// publishTimeout bounds waiting for the broker to acknowledge a message.
	publishTimeout = 10 * time.Second
)

// Handler handles one message a device published on a registered suffix.
// Each message runs in its own goroutine; ctx ends when the client stops.
type Handler func(ctx context.Context, device core.DeviceID, payload []byte)

type retainedKey struct{}

// WithRetained marks the context of an ordered message that the broker had
// stored and sent because the server subscribed, so it can be old.
func WithRetained(ctx context.Context, retained bool) context.Context {
	return context.WithValue(ctx, retainedKey{}, retained)
}

// Retained reports the mark of WithRetained.
func Retained(ctx context.Context) bool {
	retained, _ := ctx.Value(retainedKey{}).(bool)
	return retained
}

// OrderedHandler handles one message of a suffix registered with HandleOrdered.
// suffix is the topic below <prefix>/<device>/ ("metrics/battery").
// Messages reach it one at a time, in arrival order.
type OrderedHandler func(ctx context.Context, device core.DeviceID, suffix string, payload []byte)

// orderedQueue is how many ordered messages may wait for their handler; a message
// that arrives when it is full is dropped (and logged).
const orderedQueue = 4096

// Client is the server's connection to the broker.
type Client struct {
	cfg      config.MQTT
	handlers map[string]Handler
	// orderedHandlers is keyed by suffix as registered ("state", "metrics/#").
	orderedHandlers map[string]OrderedHandler
	// arrivals is keyed like handlers; see OnArrival.
	arrivals map[string]func(device core.DeviceID, payload []byte)
	// ordered carries the messages for the ordered handlers to their one worker.
	ordered chan func(context.Context)
	cm      *autopaho.ConnectionManager

	connected atomic.Bool

	// workers (the message handlers) stop with stopWorkers.
	workersCtx  context.Context
	stopWorkers context.CancelFunc
	workers     sync.WaitGroup
}

// New returns a client that is not connected yet: register handlers, then Start.
func New(cfg config.MQTT) *Client {
	c := &Client{cfg: cfg, handlers: map[string]Handler{}, arrivals: map[string]func(core.DeviceID, []byte){}, orderedHandlers: map[string]OrderedHandler{}, ordered: make(chan func(context.Context), orderedQueue)}
	c.workersCtx, c.stopWorkers = context.WithCancel(context.Background())
	return c
}

// Handle routes messages on <prefix>/<device>/<suffix> to h. Call it before
// Start, once per suffix: two handlers for one suffix panic (two domains
// claiming the same topic).
func (c *Client) Handle(suffix string, h Handler) {
	c.claim(suffix)
	c.handlers[suffix] = h
}

// HandleOrdered routes messages on <prefix>/<device>/<suffix> to h, in arrival
// order with the messages of every other ordered suffix. suffix may be
// "<level>/#", which matches everything below that level. The rules of Handle
// apply; a suffix must not be claimed exactly and by a "/#" at the same time,
// because the broker may then deliver its messages twice.
func (c *Client) HandleOrdered(suffix string, h OrderedHandler) {
	c.claim(suffix)
	c.orderedHandlers[suffix] = h
}

// OnArrival calls fn for each message of an ordered suffix at once, before it
// waits for the ones ahead of it. The handler still gets it. fn holds up every
// other message, so it must not wait for anything, and it must not keep payload.
// Call it before Start.
func (c *Client) OnArrival(suffix string, fn func(device core.DeviceID, payload []byte)) {
	c.arrivals[suffix] = fn
}

// claim panics when the client runs already or suffix has a handler.
func (c *Client) claim(suffix string) {
	if c.cm != nil {
		panic("mqtt: a handler registered after Start")
	}
	if slices.Contains(c.Routes(), suffix) {
		panic("mqtt: a second handler for " + suffix)
	}
}

// Routes lists the registered suffixes, sorted. The arch test compares it with
// each domain's contract.
func (c *Client) Routes() []string {
	out := slices.Concat(slices.Collect(maps.Keys(c.handlers)), slices.Collect(maps.Keys(c.orderedHandlers)))
	slices.Sort(out)
	return out
}

// Start connects in the background. It keeps trying; until it has
// connected, subscribed and announced the server, Connected is false.
func (c *Client) Start() {
	cfg := c.cfg
	if len(c.orderedHandlers) > 0 {
		c.workers.Add(1)
		go c.runOrdered()
	}
	acfg := autopaho.ClientConfig{
		ServerUrls:                    []*url.URL{{Scheme: "mqtt", Host: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))}},
		ConnectUsername:               cfg.Username,
		ConnectPassword:               []byte(cfg.Password),
		KeepAlive:                     30,
		CleanStartOnInitialConnection: true,
		SessionExpiryInterval:         0,
		ConnectTimeout:                10 * time.Second,
		// autopaho waits backoff(0) before the first attempt too, so connect at
		// once, then wait so a down broker isn't hammered: 1 s, 2 s, ... up to 30 s.
		ReconnectBackoff: func(attempt int) time.Duration {
			if attempt == 0 {
				return 0
			}
			return min(time.Second<<min(attempt-1, 5), 30*time.Second)
		},
		WillMessage: &paho.WillMessage{
			Topic:   StatusTopic(cfg.TopicPrefix),
			Payload: []byte(statusOffline),
			QoS:     1,
			Retain:  true,
		},
		OnConnectionUp: func(cm *autopaho.ConnectionManager, _ *paho.Connack) {
			slog.Info("mqtt connected")
			// Must not block. Clean session: subscriptions are renewed on every connect.
			go c.ready(cm)
		},
		OnConnectionDown: func() bool {
			c.connected.Store(false)
			slog.Warn("mqtt connection lost")
			return true
		},
		OnConnectError: func(err error) {
			c.connected.Store(false)
			slog.Warn("mqtt connection error", "error", err)
		},
		ClientConfig: paho.ClientConfig{
			ClientID: cfg.ClientID,
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(pr paho.PublishReceived) (bool, error) {
					c.receive(pr.Packet.Topic, pr.Packet.Payload, pr.Packet.Retain)
					return true, nil
				},
			},
			OnClientError: func(err error) { slog.Warn("mqtt client error", "error", err) },
			OnServerDisconnect: func(d *paho.Disconnect) {
				slog.Warn("mqtt server disconnected us", "reason", d.ReasonCode)
			},
		},
	}
	cm, err := autopaho.NewConnection(context.Background(), acfg)
	if err != nil {
		// Only a configuration without server URLs fails; ours always has one.
		slog.Error("mqtt setup failed", "error", err)
		return
	}
	c.cm = cm
}

// Connected reports whether the client is connected, subscribed and has
// announced the server.
func (c *Client) Connected() bool { return c != nil && c.connected.Load() }

// ready subscribes to the registered suffixes and announces the server. Only
// then is MQTT reported as up.
func (c *Client) ready(cm *autopaho.ConnectionManager) {
	ctx, cancel := context.WithTimeout(c.workersCtx, publishTimeout)
	defer cancel()
	if routes := c.Routes(); len(routes) > 0 {
		subs := make([]paho.SubscribeOptions, 0, len(routes))
		for _, suffix := range routes {
			subs = append(subs, paho.SubscribeOptions{Topic: DeviceFilter(c.cfg.TopicPrefix, suffix), QoS: 1})
		}
		if _, err := cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: subs}); err != nil {
			slog.Error("mqtt subscribe failed", "error", err)
			return
		}
	}
	_, err := cm.Publish(ctx, &paho.Publish{
		Topic:   StatusTopic(c.cfg.TopicPrefix),
		QoS:     1,
		Retain:  true,
		Payload: []byte(statusOnline),
	})
	if err != nil {
		slog.Error("mqtt status publish failed", "error", err)
		return
	}
	c.connected.Store(true)
}

// receive routes one incoming message: to its handler in its own goroutine, or
// to the queue of the ordered worker.
func (c *Client) receive(topic string, payload []byte, retained bool) {
	device, suffix, ok := ParseDeviceTopic(c.cfg.TopicPrefix, topic)
	if !ok {
		slog.Debug("ignoring message on unexpected topic", "topic", topic)
		return
	}
	if h, ok := c.handlers[suffix]; ok {
		c.workers.Add(1)
		go func() {
			defer c.workers.Done()
			h(c.workersCtx, device, payload)
		}()
		return
	}
	oh, ok := c.orderedHandlers[suffix]
	if !ok {
		first, _, below := strings.Cut(suffix, "/")
		oh, ok = c.orderedHandlers[first+"/#"]
		ok = ok && below // "<level>/#" also matches "<level>" on the broker, but no topic is meant by it
	}
	if ok {
		if fn := c.arrivals[suffix]; fn != nil {
			fn(device, payload)
		}
		payload = slices.Clone(payload)
		select {
		case c.ordered <- func(ctx context.Context) { oh(WithRetained(ctx, retained), device, suffix, payload) }:
		default:
			slog.Warn("mqtt queue is full; dropping a message", "topic", topic)
		}
		return
	}
	slog.Debug("ignoring message on unexpected topic", "topic", topic)
}

// runOrdered runs the ordered messages one after another until the client stops.
func (c *Client) runOrdered() {
	defer c.workers.Done()
	for {
		select {
		case fn := <-c.ordered:
			fn(c.workersCtx)
		case <-c.workersCtx.Done():
			return
		}
	}
}

// Publish sends payload (QoS 1, not retained) on <prefix>/<device>/<suffix>.
func (c *Client) Publish(ctx context.Context, device core.DeviceID, suffix string, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	_, err := c.cm.Publish(ctx, &paho.Publish{Topic: DeviceTopic(c.cfg.TopicPrefix, device, suffix), QoS: 1, Payload: payload})
	return err
}

// PublishFast sends payload with QoS 0 (no acknowledgement, not retained): for
// messages that are worthless when late, like live-driving setpoints.
func (c *Client) PublishFast(ctx context.Context, device core.DeviceID, suffix string, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	_, err := c.cm.Publish(ctx, &paho.Publish{Topic: DeviceTopic(c.cfg.TopicPrefix, device, suffix), QoS: 0, Payload: payload})
	return err
}

// Stop marks the server offline and disconnects cleanly. Call it after HTTP is drained.
func (c *Client) Stop() {
	c.stopWorkers()
	c.workers.Wait()
	if c.cm == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c.connected.Swap(false) {
		// A clean disconnect discards the last will, so say it ourselves.
		_, err := c.cm.Publish(ctx, &paho.Publish{
			Topic:   StatusTopic(c.cfg.TopicPrefix),
			QoS:     1,
			Retain:  true,
			Payload: []byte(statusOffline),
		})
		if err != nil {
			slog.Warn("mqtt offline status failed", "error", err)
		}
	}
	if err := c.cm.Disconnect(ctx); err != nil {
		slog.Warn("mqtt disconnect timed out")
	}
	slog.Info("mqtt stopped")
}
