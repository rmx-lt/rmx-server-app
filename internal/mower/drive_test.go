package mower

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// setpoints are the published ones of a device.
func (r *rig) setpoints(device core.DeviceID) []Setpoint {
	var out []Setpoint
	for _, m := range r.pub.all() {
		if m.suffix == DriveTopic && m.device == device && m.fast {
			var sp Setpoint
			if err := json.Unmarshal(m.payload, &sp); err != nil {
				panic(err)
			}
			out = append(out, sp)
		}
	}
	return out
}

func TestEachSetpointIsPublishedOnce(t *testing.T) {
	r := newRig(t)
	one := core.WithSocket(context.Background())
	drive := func(ctx context.Context, device string, v, at float64) {
		t.Helper()
		if err := r.Drive(ctx, api.RequestDrive{Device: device, V: v, W: -0.2, At: at}); err != nil {
			t.Fatal(err)
		}
	}
	drive(one, "m1", 0.5, 0)
	if got := r.setpoints("m1"); len(got) != 0 {
		t.Fatalf("a setpoint of a browser that does not drive: %+v", got)
	}
	r.drv.take("m1", core.SocketFrom(one), "c-1", 1)
	r.drv.take("m2", core.SocketFrom(one), "c-2", 1)
	drive(one, "m1", 0.5, 1000)
	drive(one, "m2", 0.1, 1000) // its own counter
	r.clock = r.clock.Add(100 * time.Millisecond)
	drive(one, "m1", 0.4, 1100)
	r.advance(time.Second) // nothing repeats it
	got := r.setpoints("m1")
	if len(got) != 2 || got[0].V != 0.5 || got[1].V != 0.4 || got[1].W != -0.2 || got[1].Seq != got[0].Seq+1 {
		t.Fatalf("%+v", got)
	}

	// Another browser, the same browser on a new socket, and HTTP do not drive.
	drive(core.WithSocket(context.Background()), "m1", 1, 0)
	drive(context.Background(), "m1", 1, 0)
	// A stop of anybody ends it at once.
	r.drv.stop("m1", 2)
	drive(one, "m1", 1, 1200)
	if got := r.setpoints("m1"); len(got) != 2 {
		t.Fatalf("%+v", got)
	}

	body, _ := json.Marshal(Setpoint{Seq: 1041, Time: 1794650000.25, V: 0.5, W: -0.2})
	if string(body) != `{"seq":1041,"time":1794650000.25,"v":0.5,"w":-0.2}` { // the wire form of §9
		t.Fatalf("%s", body)
	}
}

func TestALateSetpointIsDropped(t *testing.T) {
	var d driver
	t0 := time.Unix(1794650000, 0)
	ms := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }
	for _, c := range []struct {
		at      float64
		arrives int
		late    bool
	}{
		{5000, 80, false}, {5100, 180, false}, {5200, 500, false}, // the network is a little slower
		{5300, 3000, true}, {5400, 3000, true}, {7900, 3010, false}, // a stall of 2.6 s, then the burst
	} {
		if got := d.late(c.at, ms(c.arrives)); got != c.late {
			t.Errorf("made at %v, arrived at %d: late %v", c.at, c.arrives, got)
		}
	}
	// The network became slower for good: it works again after a while.
	last := true
	for i := 0; i < 600; i++ {
		last = d.late(8000+float64(i)*100, ms(3100+i*100+700))
	}
	if last {
		t.Error("a slower network never works again")
	}
}

func TestWithoutTheBrokerTheDrivingEnds(t *testing.T) {
	r := newRig(t)
	ctx := core.WithSocket(context.Background())
	r.drv.take("m1", core.SocketFrom(ctx), "c-1", 1)
	r.pub.down = true
	if e := apperr.From(r.Drive(ctx, api.RequestDrive{Device: "m1", V: 1})); e.Code != api.CodeConflict {
		t.Fatalf("%+v", e)
	}
	r.pub.down = false
	if err := r.Drive(ctx, api.RequestDrive{Device: "m1", V: 1}); err != nil {
		t.Fatal(err)
	}
	if got := r.setpoints("m1"); len(got) != 0 {
		t.Fatalf("it drives again by itself: %+v", got)
	}
	if c := r.drv.command("m1"); c == nil || *c != "c-1" {
		t.Fatalf("the mower is still in manual: %v", c)
	}
}

// After a stop, no older command is sent again that could start something.
func TestAStopOutdatesOlderCommands(t *testing.T) {
	r := newRig(t)
	send := func(cmd string) { r.send(t, cmd, nil) }
	send("manual_start")
	send("speed_limit")
	send("blade")
	send("blade")
	r.pub.waitFor(t, CommandTopic, 4) // a stop does not wait for them
	send("stop")
	send("manual_start")
	names := func() []string {
		var out []string
		for _, m := range r.pub.all() {
			var c struct{ Cmd string }
			_ = json.Unmarshal(m.payload, &c)
			out = append(out, c.Cmd)
		}
		return out
	}
	first := r.pub.waitFor(t, CommandTopic, 6)
	if got := names(); len(first) != 6 || got[0] != "manual_start" || got[1] != "speed_limit" || got[4] != "stop" || got[5] != "manual_start" {
		t.Fatalf("not in the order of the calls: %v", got)
	}
	r.advance(AckTimeout)
	r.pub.waitFor(t, CommandTopic, 9)
	time.Sleep(50 * time.Millisecond)
	counts := map[string]int{}
	for _, n := range names()[6:] {
		counts[n]++
	}
	if len(names()) != 9 || counts["stop"] != 1 || counts["manual_start"] != 1 || counts["speed_limit"] != 1 {
		t.Fatalf("sent again: %v", names()[6:])
	}
}

func TestDriveRejectsBadInput(t *testing.T) {
	r := newRig(t)
	for _, req := range []api.RequestDrive{
		{Device: "status", V: 0, W: 0},
		{Device: "a b", V: 0, W: 0},
	} {
		if e := apperr.From(r.Drive(context.Background(), req)); e.Code != api.CodeNotFound {
			t.Errorf("%+v: %v", req, e)
		}
	}
	nan := 0.0
	nan /= nan
	if e := apperr.From(r.Drive(context.Background(), api.RequestDrive{Device: "m1", V: nan})); e.Code != api.CodeBadRequest {
		t.Errorf("NaN: %v", e)
	}
}
