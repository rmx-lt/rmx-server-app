package mower

import (
	"strings"
	"testing"

	"github.com/rmx-lt/rmx-server-app/internal/api"
)

func TestParseGeometry(t *testing.T) {
	good := string(geometryDoc(defaultGeometry))
	if g, err := ParseGeometry([]byte(strings.Replace(good, "{", `{"later_field":1,`, 1))); err != nil || g.Wheels.TrackWidth != 0.375 || len(g.Outline) != 10 {
		t.Fatalf("%v %+v", err, g)
	}
	for name, change := range map[string]func(g *api.Geometry){
		"two points":     func(g *api.Geometry) { g.Outline = g.Outline[:2] },
		"33 points":      func(g *api.Geometry) { g.Outline = make([][]float64, 33) },
		"half a point":   func(g *api.Geometry) { g.Outline = [][]float64{{1, 1}, {1}, {0, 0}} },
		"three numbers":  func(g *api.Geometry) { g.Antenna = []float64{1, 2, 3} },
		"no antenna":     func(g *api.Geometry) { g.Antenna = nil },
		"millimetres":    func(g *api.Geometry) { g.Antenna = []float64{180, 0} },
		"no track width": func(g *api.Geometry) { g.Wheels.TrackWidth = 0 },
		"no blade":       func(g *api.Geometry) { g.Blades = nil },
		"flat blade":     func(g *api.Geometry) { g.Blades = []api.GeometryBlade{{Centre: []float64{0, 0}}} },
		"no centre":      func(g *api.Geometry) { g.Blades = []api.GeometryBlade{{Diameter: 1}} },
		"cut width":      func(g *api.Geometry) { g.CutWidth = -1 },
	} {
		g := defaultGeometry
		change(&g)
		if _, err := ParseGeometry(geometryDoc(g)); err == nil {
			t.Errorf("accepted: %s", name)
		}
	}
	for _, body := range []string{``, `null`, `[]`, `{}`} {
		if _, err := ParseGeometry([]byte(body)); err == nil {
			t.Errorf("accepted %q", body)
		}
	}
}
