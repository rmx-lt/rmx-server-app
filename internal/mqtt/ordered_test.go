package mqtt

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/config"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// running starts the ordered worker of a client that is not connected.
func running(t *testing.T, c *Client) {
	c.workers.Add(1)
	go c.runOrdered()
	t.Cleanup(func() { c.stopWorkers(); c.workers.Wait() })
}

func next(t *testing.T, ch chan string) string {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("a message was not handled")
		return ""
	}
}

// Messages of all ordered suffixes reach their handlers one at a time, in the
// order they arrived.
func TestOrderedMessagesAreHandledInOrder(t *testing.T) {
	c := New(config.MQTT{TopicPrefix: "mower"})
	got := make(chan string, 400)
	h := func(_ context.Context, device core.DeviceID, suffix string, payload []byte) {
		got <- fmt.Sprintf("%s %s %s", device, suffix, payload)
	}
	c.HandleOrdered("telemetry", h)
	c.HandleOrdered("metrics/#", h)
	running(t, c)

	for i := range 200 {
		c.receive("mower/m1/telemetry", fmt.Append(nil, i), false)
		c.receive("mower/m1/metrics/battery", fmt.Append(nil, i), false)
	}
	for i := range 200 {
		for _, suffix := range []string{"telemetry", "metrics/battery"} {
			if g, want := next(t, got), fmt.Sprintf("m1 %s %d", suffix, i); g != want {
				t.Fatalf("%q, want %q", g, want)
			}
		}
	}
}

// Each message goes to the handler of its suffix only, and one that nobody
// registered goes nowhere.
func TestMessagesGoToTheHandlerOfTheirSuffix(t *testing.T) {
	c := New(config.MQTT{TopicPrefix: "mower"})
	exact := make(chan string, 4)
	ordered := make(chan string, 8)
	c.Handle("fw/req", func(_ context.Context, _ core.DeviceID, p []byte) { exact <- string(p) })
	h := func(_ context.Context, _ core.DeviceID, s string, _ []byte) { ordered <- s }
	c.HandleOrdered("cmd/ack", h)
	c.HandleOrdered("metrics/#", h)
	running(t, c)

	c.receive("mower/m1/cmd", nil, false)
	c.receive("mower/m1/metrics", nil, false)
	c.receive("mower/m1/fw/chunk", nil, false)
	c.receive("other/m1/cmd/ack", nil, false)
	c.receive("mower/m1/fw/req", []byte("a"), false)
	c.receive("mower/m1/metrics/battery", nil, false)
	c.receive("mower/m1/cmd/ack", nil, false)
	if got := next(t, exact); got != "a" {
		t.Fatalf("exact handler got %q", got)
	}
	for _, want := range []string{"metrics/battery", "cmd/ack"} {
		if got := next(t, ordered); got != want {
			t.Fatalf("ordered handler got %q, want %q", got, want)
		}
	}
	if len(exact)+len(ordered) != 0 {
		t.Fatal("a message was handled twice")
	}
}

// A suffix claimed twice panics; Routes lists what is registered.
func TestRoutesAndDuplicates(t *testing.T) {
	c := New(config.MQTT{TopicPrefix: "mower"})
	nop := func(context.Context, core.DeviceID, []byte) {}
	nopOrdered := func(context.Context, core.DeviceID, string, []byte) {}
	c.Handle("fw/req", nop)
	c.HandleOrdered("metrics/#", nopOrdered)
	if got := fmt.Sprint(c.Routes()); got != "[fw/req metrics/#]" {
		t.Fatalf("Routes() = %s", got)
	}
	for name, register := range map[string]func(){
		"plain":         func() { c.Handle("fw/req", nop) },
		"ordered":       func() { c.HandleOrdered("metrics/#", nopOrdered) },
		"plain+ordered": func() { c.HandleOrdered("fw/req", nopOrdered) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("a second handler (%s) did not panic", name)
				}
			}()
			register()
		}()
	}
}
