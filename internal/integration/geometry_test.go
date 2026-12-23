//go:build integration

// The geometry of each mower (wiki Mower-Protocol §8): asked by the server,
// from the mower or with default values that a user edits.
//
// Covers: mower

package integration

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/rmx-lt/rmx-server-app/internal/api"
)

func (a *testApp) geometry(name string) (int, api.DeviceGeometry) {
	a.t.Helper()
	status, _, body := a.req(a.http, "GET", "/api/devices/"+name+"/geometry", nil)
	if status != 200 {
		return status, api.DeviceGeometry{}
	}
	return status, decode[api.DeviceGeometry](a.t, body)
}

func (m *simMower) waitGeometry(source, firmware string) api.DeviceGeometry {
	m.t.Helper()
	var g api.DeviceGeometry
	m.waitFor("the geometry from "+source+" for "+firmware, func() bool {
		_, g = m.geometry(m.name)
		return g.Source == source && g.Firmware == firmware
	})
	return g
}

func TestGeometryOfBothKindsOfMower(t *testing.T) {
	t.Parallel()
	app, _ := commandsApp(t)

	t.Run("a mower that knows it", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app)
		g := m.waitGeometry("mower", "0.0.0-sim")
		if g.Geometry.Wheels.TrackWidth != 0.375 || g.Geometry.CutWidth != 0.22 || len(g.Geometry.Outline) != 10 || len(g.Geometry.Blades) != 1 || g.EditedBy != nil {
			t.Errorf("%+v", g)
		}
		path := "/api/devices/" + m.name + "/geometry"
		eq(t, m.status(m.http, "PUT", path, g.Geometry), 409)
		eq(t, m.status(m.anon, "GET", path, nil), 401)
		eq(t, m.status(m.http, "GET", "/api/devices/nobody/geometry", nil), 404)
	})

	t.Run("an older firmware, then an update", func(t *testing.T) {
		t.Parallel()
		m := newSimMower(t, app, "old-firmware=on")
		g := m.waitGeometry("default", "0.0.0-sim")
		if g.Geometry.Wheels.TrackWidth != 0.375 || g.EditedBy != nil {
			t.Errorf("%+v", g)
		}
		path := "/api/devices/" + m.name + "/geometry"
		g.Geometry.CutWidth = 0.3
		status, _, body := m.req(m.http, "PUT", path, g.Geometry)
		if e := decode[api.DeviceGeometry](t, body); status != 200 || e.Source != "default" || e.Geometry.CutWidth != 0.3 || e.EditedBy == nil || *e.EditedBy != user {
			t.Errorf("%d %s", status, body)
		}
		g.Geometry.CutWidth = 0
		eq(t, m.status(m.http, "PUT", path, g.Geometry), 400)
		eq(t, m.status(m.http, "PUT", path, params{}), 400)

		// The new firmware knows the command: its values replace the edited ones.
		m.set("old-firmware", "off")
		m.done("ota", params{"version": "2.0.0"})
		if g := m.waitGeometry("mower", "2.0.0"); g.Geometry.CutWidth != 0.22 || g.EditedBy != nil {
			t.Errorf("%+v", g)
		}
	})
}

func TestGeometryIsAskedOncePerFirmware(t *testing.T) {
	t.Parallel()
	app := startApp(t, newDatabase(t))
	dev := app.mqttConnect()
	dev.subscribe(dev.topic("cmd"))
	state := func(firmware string) {
		dev.publish(dev.topic("state"), []byte(fmt.Sprintf(`{"protocol":"0.7","boot":1,"mode":"idle","firmware":%q}`, firmware)))
	}
	answer := func(fields string) {
		var c struct{ ID, Cmd string }
		if err := json.Unmarshal(dev.nextOn(dev.topic("cmd")), &c); err != nil || c.Cmd != "geometry" {
			t.Fatalf("%v %+v", err, c)
		}
		dev.publish(dev.topic("cmd/ack"), []byte(fmt.Sprintf(`{"id":%q,"cmd":"geometry",%s}`, c.ID, fields)))
	}
	asked := func() int { return countWhere(t, app, `SELECT count(*) FROM commands WHERE cmd = 'geometry'`) }

	state("1.0.0")
	answer(`"state":"done","result":{"outline":[[0,0],[1,0],[0,1]],"wheels":{"track_width":0.5,"diameter":0.4,"width":0.1},"antenna":[0.1,0],"blades":[{"centre":[0,0],"diameter":0.3},{"centre":[0,0.3],"diameter":0.3}],"cut_width":0.6}`)
	eventually(t, "the geometry", func() bool { status, _ := app.geometry(dev.id); return status == 200 })
	if _, g := app.geometry(dev.id); g.Source != "mower" || g.Firmware != "1.0.0" || g.Geometry.Wheels.TrackWidth != 0.5 || len(g.Geometry.Blades) != 2 {
		t.Errorf("%+v", g)
	}
	// The same firmware is not asked again, also by a server that starts new.
	state("1.0.0")
	dev.publish(dev.topic("event"), []byte(`{"time":null,"boot":1,"seq":1,"event":"boot"}`))
	eventually(t, "the event after the state", func() bool { return countWhere(t, app, `SELECT count(*) FROM device_events`) == 1 })
	eq(t, asked(), 1)

	// A new firmware: the first question fails, a wrong answer counts as none,
	// and each next state brings the question again.
	for i, bad := range []string{`"state":"failed","error":"busy","message":"an update runs"`, `"state":"done","result":{"outline":[]}`} {
		state("2.0.0")
		answer(bad)
		eventually(t, "the end of the command", func() bool {
			return countWhere(t, app, `SELECT count(*) FROM commands WHERE cmd = 'geometry' AND finished_at IS NOT NULL`) == i+2
		})
		if _, g := app.geometry(dev.id); g.Firmware != "1.0.0" || g.Source != "mower" {
			t.Errorf("%+v", g)
		}
	}
	// Back to firmware that does not know the command: the values of this mower stay.
	state("0.9.0")
	answer(`"state":"failed","error":"unknown_cmd","message":"unknown"`)
	eventually(t, "the answer", func() bool { _, g := app.geometry(dev.id); return g.Firmware == "0.9.0" })
	if _, g := app.geometry(dev.id); g.Source != "mower" || g.Geometry.Wheels.TrackWidth != 0.5 {
		t.Errorf("%+v", g)
	}
}
