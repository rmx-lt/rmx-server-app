package api

import "time"

// Geometry is the shape of a mower in its own frame, in metres: the origin is
// its reference point, x points forward and y left (wiki Mower-Protocol §8). A
// point is [x, y].
type Geometry struct {
	// The body seen from above: 3 to 32 points in order.
	Outline [][]float64    `json:"outline"`
	Wheels  GeometryWheels `json:"wheels"`
	// The centre of the GNSS antenna.
	Antenna []float64       `json:"antenna"`
	Blades  []GeometryBlade `json:"blades"`
	// The width of the strip that the blades cut together.
	CutWidth float64 `json:"cut_width"`
}

// GeometryWheels are the two drive wheels.
type GeometryWheels struct {
	// Between the wheel centres.
	TrackWidth float64 `json:"track_width"`
	Diameter   float64 `json:"diameter"`
	Width      float64 `json:"width"`
}

// GeometryBlade is one blade.
type GeometryBlade struct {
	Centre   []float64 `json:"centre"`
	Diameter float64   `json:"diameter"`
}

// DeviceGeometry is the answer to GET and PUT /api/devices/{name}/geometry.
type DeviceGeometry struct {
	// "mower": the mower gave the values, and nobody can edit them. "default":
	// its firmware does not know them, so the server has default values, which
	// a PUT with a Geometry replaces.
	Source   string   `json:"source"`
	Geometry Geometry `json:"geometry"`
	// The firmware of the mower at its last answer.
	Firmware  string    `json:"firmware"`
	UpdatedAt time.Time `json:"updated_at"`
	// Who edited the default values last; null for nobody.
	EditedBy *string `json:"edited_by"`
}
