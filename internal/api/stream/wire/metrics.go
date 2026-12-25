package wire

import (
	"reflect"
	"time"
)

// Sample, Series and TileMetrics are the points JSON of a metrics stream.
// They mirror service.Series and service.TileMetricsOut field for field: the
// producer converts to them (render.WirePoints), since a socket checks the body's
// Go type exactly, and this package cannot import the service.
type Sample struct {
	T time.Time `json:"t"`
	V float64   `json:"v"`
}

type Series map[string][]Sample

type TileMetrics struct {
	Tile     Series            `json:"tile"`
	Replicas map[string]Series `json:"replicas"`
}

// metrics sends each round's points, shaped like the window the page holds.
var metrics = Contract{
	Kind: Metrics,
	Events: []Event{
		{Name: "points", Body: JSON, Types: []reflect.Type{
			reflect.TypeFor[Series](),
			reflect.TypeFor[TileMetrics](),
		}},
	},
}
