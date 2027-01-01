package wire

import "testing"

func TestEventMatch(t *testing.T) {
	c, ok := For(Canvas)
	if !ok {
		t.Fatal("no contract for canvas")
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"graph", true},
		{"traffic", true},
		{"releases", true},
		{"footer:abc", true},
		{"footer:", false},
		{"footer", false},
		{"foot", false},
		{"other", false},
	} {
		e, ok := c.Event(tc.name)
		if ok != tc.want {
			t.Errorf("Event(%q) ok = %v, want %v", tc.name, ok, tc.want)
		}
		if ok && e.Body != HTML {
			t.Errorf("Event(%q) body %v, want HTML", tc.name, e.Body)
		}
	}
	if _, ok := For(Kind("nope")); ok {
		t.Error("For(unknown) ok, want false")
	}
}

func TestFlipEvents(t *testing.T) {
	c, ok := For(Flip)
	if !ok {
		t.Fatal("no contract for flip")
	}
	for _, name := range []string{"connectors", "tsheld", "tsmodal", "operators"} {
		e, ok := c.Event(name)
		if !ok || e.Body != Trigger {
			t.Errorf("Event(%q) = %v, %v; want trigger", name, e.Body, ok)
		}
	}
	if _, ok := c.Event("graph"); ok {
		t.Error("flip declares graph, want refused")
	}
}

// Each frame must read as the text in CONTRACT.md, byte for byte.
func TestFrames(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    any
		want string
	}{
		{"sub", In{Op: "sub", ID: 1, URL: "/acme/-/events?n=3", Last: "abc"},
			`{"op":"sub","id":1,"url":"/acme/-/events?n=3","last":"abc"}`},
		{"sub without last", In{Op: "sub", ID: 1, URL: "/acme/-/events?n=3"},
			`{"op":"sub","id":1,"url":"/acme/-/events?n=3"}`},
		{"unsub", In{Op: "unsub", ID: 1}, `{"op":"unsub","id":1}`},
		{"open", Open{Op: "open", ID: 1, Kind: Canvas}, `{"op":"open","id":1,"kind":"canvas"}`},
		{"event", EventFrame{Op: "event", ID: 1, Kind: Canvas, Event: "graph", Data: "<div>..</div>", Last: "abc"},
			`{"op":"event","id":1,"kind":"canvas","event":"graph","data":"<div>..</div>","last":"abc"}`},
		{"event without last", EventFrame{Op: "event", ID: 2, Kind: Flip, Event: "tsheld"},
			`{"op":"event","id":2,"kind":"flip","event":"tsheld","data":""}`},
		{"closed", Closed{Op: "closed", ID: 1, Status: 404}, `{"op":"closed","id":1,"status":404}`},
		{"closed ended", Closed{Op: "closed", ID: 1}, `{"op":"closed","id":1,"status":0}`},
	} {
		b, err := Encode(tc.v)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if string(b) != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.name, b, tc.want)
		}
	}
}
