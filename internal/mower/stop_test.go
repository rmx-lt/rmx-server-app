package mower

import (
	"context"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// stopping calls fn while a command is stored, after the first look for a stop.
type stopping struct {
	ledger
	fn func()
}

func (l stopping) insert(ctx context.Context, c api.Command) error {
	l.fn()
	return l.ledger.insert(ctx, c)
}

// The last look is directly before the publish: a stop that comes while the
// entry of a start is written still wins.
func TestAStopWhileAStartIsStored(t *testing.T) {
	r := newRig(t)
	stop := core.Arrive(context.Background())
	r.cmds.ledger = stopping{r.ledger, func() { stop = core.Arrive(context.Background()); r.drv.stop("m1", core.Arrival(stop)) }}
	c := r.send(t, "blade", nil)
	for end := time.Now().Add(3 * time.Second); r.ledger.get(c.ID).State != api.CommandFailed; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%+v", r.ledger.get(c.ID))
		}
	}
	if got := r.ledger.get(c.ID); *got.Error != errStopped || *got.Message != stoppedMessage {
		t.Fatalf("%+v", got)
	}
	r.advance(AckTimeout)
	if out := r.pub.all(); len(out) != 0 {
		t.Fatalf("%+v", out)
	}
}

// The mower can say "done" for a manual_start after somebody pressed Stop.
func TestALateStartDoesNotGiveTheSetpointsBack(t *testing.T) {
	r := newRig(t)
	ctx := core.WithSocket(context.Background())
	r.drv.stop("m1", 5)
	r.drv.take("m1", core.SocketFrom(ctx), "c-1", 4)
	_ = r.Drive(ctx, api.RequestDrive{Device: "m1", V: 1})
	if r.drv.command("m1") != nil || len(r.setpoints("m1")) != 0 {
		t.Fatal("the older start drives")
	}
	r.drv.take("m1", core.SocketFrom(ctx), "c-2", 6)
	r.drv.stop("m1", 5) // the same stop again, from its own lane
	_ = r.Drive(ctx, api.RequestDrive{Device: "m1", V: 1})
	if len(r.setpoints("m1")) != 1 {
		t.Fatal("the newer start does not drive")
	}
}

// The broker does not confirm a start: the stop does not wait for that.
func TestAStopWithoutAnswersOfTheBroker(t *testing.T) {
	r := newRig(t)
	r.pub.silent = make(chan struct{})
	defer close(r.pub.silent)
	r.send(t, "blade", nil)
	r.pub.waitFor(t, CommandTopic, 1)
	began := time.Now()
	r.send(t, "stop", nil)
	r.pub.waitFor(t, CommandTopic, 2)
	if took := time.Since(began); took > orderWait+200*time.Millisecond {
		t.Fatalf("the stop went out after %v", took)
	}
}

// An ack is seen twice: when it arrives, and in its turn. Somebody else can
// become the driver between the two.
func TestAnAckChangesTheDriverOnce(t *testing.T) {
	r := newRig(t)
	took := 0
	c, err := r.dispatch(context.Background(), outgoing{device: "m1", cmd: "manual_start", persist: true, take: func(string) { took++ }})
	if err != nil {
		t.Fatal(err)
	}
	ack := func(state string) string {
		return `{"id":"` + c.ID + `","cmd":"manual_start","ok":true,"state":"` + state + `","time":1}`
	}
	r.ackArrived("m1", []byte(ack("accepted")))
	r.ackArrived("m2", []byte(ack("done")))
	if took != 0 {
		t.Fatal("not done by this mower")
	}
	r.ackArrived("m1", []byte(ack("done")))
	r.ack(t, "m1", ack("done"))
	if took != 1 {
		t.Fatalf("%d changes", took)
	}
}
