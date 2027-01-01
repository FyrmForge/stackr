// Package wire declares what each stream kind sends over a socket: its
// events, the body class of each, and the frames the socket speaks.
package wire

import (
	"bytes"
	"encoding/json"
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
	JSON                // structured data: any value that is not HTML
	End                 // the stream is over
)

// Event is one named event a kind may send. Name ending in "*" is a prefix.
type Event struct {
	Name  string
	Body  Body
	Types []string // JSON: the Go types a body may have, as fmt %T prints them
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

// address is a node's address block and the domains page's address changes.
var address = Contract{
	Kind: Address,
	Events: []Event{
		{Name: "address", Body: HTML},
		{Name: "changes", Body: HTML},
	},
}

// canvas is the home canvas: footer strips, the graph and the traffic panel.
var canvas = Contract{
	Kind: Canvas,
	Events: []Event{
		{Name: "footer:*", Body: HTML},
		{Name: "graph", Body: HTML},
		{Name: "releases", Body: HTML},
		{Name: "traffic", Body: HTML},
	},
}

// cluster is the cluster map: the graph and the window's release rows.
var cluster = Contract{
	Kind: Cluster,
	Events: []Event{
		{Name: "graph", Body: HTML},
		{Name: "releases", Body: HTML},
	},
}

// drawer is the one stream of an open drawer (tile, instance, slice and
// outside connector). Regions are swapped by name; word, extbusy and domains
// only say that something moved, so the page fetches again.
var drawer = Contract{
	Kind: Drawer,
	Events: []Event{
		{Name: "actions", Body: HTML},
		{Name: "held", Body: HTML},
		{Name: "status", Body: HTML},
		{Name: "lastjob", Body: HTML},
		{Name: "urls", Body: HTML},
		{Name: "access", Body: HTML},
		{Name: "overview", Body: HTML},
		{Name: "pooler", Body: HTML},
		{Name: "members", Body: HTML},
		{Name: "failover", Body: HTML},
		{Name: "sync", Body: HTML},
		{Name: "job", Body: HTML},
		{Name: "slices", Body: HTML},
		{Name: "extensions", Body: HTML},
		{Name: "extplan", Body: HTML},
		{Name: "extupd", Body: HTML},
		{Name: "gone", Body: HTML},
		{Name: "word", Body: Trigger},
		{Name: "extbusy", Body: Trigger},
		{Name: "domains", Body: Trigger},
		{Name: "end", Body: End},
	},
}

// flip tells the page that a list moved and should be fetched again.
var flip = Contract{
	Kind: Flip,
	Events: []Event{
		{Name: "connectors", Body: Trigger},
		{Name: "catalogs", Body: Trigger},
		{Name: "tsheld", Body: Trigger},
		{Name: "tsmodal", Body: Trigger},
		{Name: "operators", Body: Trigger},
	},
}

// job follows a job's status body until the job ends.
var job = Contract{
	Kind: Job,
	Events: []Event{
		{Name: "update", Body: HTML},
		{Name: "end", Body: End},
	},
}

// logs follows one log. "line" is a batch of rows, "reset" says to empty the
// pane because what follows does not continue it.
var logs = Contract{
	Kind: Logs,
	Events: []Event{
		{Name: "line", Body: HTML},
		{Name: "reset", Body: Trigger},
		{Name: "end", Body: End},
	},
}

// move follows an environment's placement and move progress.
var move = Contract{
	Kind: Move,
	Events: []Event{
		{Name: "move", Body: HTML},
		{Name: "placement", Body: Trigger},
		{Name: "promotion", Body: Trigger},
	},
}

// overview is the Overview tab of the admin pages.
var overview = Contract{
	Kind: Overview,
	Events: []Event{
		{Name: "overview", Body: HTML},
	},
}

// problems is the header's problem banner.
var problems = Contract{
	Kind: Problems,
	Events: []Event{
		{Name: "problems", Body: HTML},
	},
}
