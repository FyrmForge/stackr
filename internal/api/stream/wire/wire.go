// Package wire declares what each stream kind sends over a socket: its
// events, the body class of each, and the frames the socket speaks. The
// browser's guards are generated from these (see TS).
package wire

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
)

// Kind names a family of streams a socket can carry.
type Kind string

// The kinds of the UI streams, and Logs, which has a socket of its own.
const (
	Canvas   Kind = "canvas"
	Flip     Kind = "flip"
	Cluster  Kind = "cluster"
	Problems Kind = "problems"
	Overview Kind = "overview"
	Address  Kind = "address"
	Drawer   Kind = "drawer"
	Job      Kind = "job"
	Move     Kind = "move"
	Metrics  Kind = "metrics"
	Logs     Kind = "logs"
)

// Body classes of an event.
type Body int

const (
	HTML    Body = iota // ready markup for htmx to swap
	Trigger             // "something moved, fetch again"; the body is ignored
	JSON                // structured data of one of Types
	End                 // the stream is over
)

// Event is one named event a kind may send. Name ending in "*" is a prefix.
// Types is set only for JSON bodies.
type Event struct {
	Name  string
	Body  Body
	Types []reflect.Type
}

// Contract lists the events of one kind.
type Contract struct {
	Kind   Kind
	Events []Event
}

var contracts = map[Kind]Contract{
	Canvas:   canvas,
	Flip:     flip,
	Cluster:  cluster,
	Problems: problems,
	Overview: overview,
	Address:  address,
	Drawer:   drawer,
	Job:      job,
	Move:     move,
	Metrics:  metrics,
	Logs:     logs,
}

// For returns the contract of kind, if it has one.
func For(k Kind) (Contract, bool) {
	c, ok := contracts[k]
	return c, ok
}

// Event finds the declared event for name: an exact name, or a prefix event
// whose prefix name starts with. A bare prefix ("footer:") is not an event.
func (c Contract) Event(name string) (Event, bool) {
	for _, e := range c.Events {
		if p, ok := strings.CutSuffix(e.Name, "*"); ok {
			if len(name) > len(p) && strings.HasPrefix(name, p) {
				return e, true
			}
		} else if e.Name == name {
			return e, true
		}
	}
	return Event{}, false
}

// In is a frame from the browser.
type In struct {
	Op   string `json:"op"`
	ID   uint64 `json:"id"`
	URL  string `json:"url,omitempty"`
	Last string `json:"last,omitempty"`
}

// Open answers a sub: the stream is running.
type Open struct {
	Op   string `json:"op"`
	ID   uint64 `json:"id"`
	Kind Kind   `json:"kind"`
}

// EventFrame carries one event of an open sub. Data is always present.
type EventFrame struct {
	Op    string `json:"op"`
	ID    uint64 `json:"id"`
	Kind  Kind   `json:"kind"`
	Event string `json:"event"`
	Data  string `json:"data"`
	Last  string `json:"last,omitempty"`
}

// Closed ends a sub. Status is always present: 0 when the stream ended.
type Closed struct {
	Op     string `json:"op"`
	ID     uint64 `json:"id"`
	Status int    `json:"status"`
}

// Encode is json.Marshal without HTML escaping, so a frame reads as written
// in the contract (a "<" in data stays "<").
func Encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
