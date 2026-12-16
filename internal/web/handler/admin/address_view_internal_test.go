package admin

import (
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

// The block names only what the records hold, or says it is what new ones get.
func TestAddressViewWordsPerState(t *testing.T) {
	since := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	wait := []service.AddressNote{{Message: "New address 203.0.113.9 is waiting for you.", Link: "/x"}}
	for _, c := range []struct {
		name               string
		d                  service.NodeDetail
		value, records, ln string
		note               string
	}{
		{"off held", service.NodeDetail{AddressMode: "off", RecordsAt: []string{"203.0.113.7"}, EffectiveIP: "203.0.113.8"},
			"Off, 203.0.113.7", "", "stackr does not follow this node's address.", ""},
		{"off differ", service.NodeDetail{AddressMode: "off", RecordsAt: []string{"203.0.113.7", "203.0.113.8"}},
			"Off, records differ", "Records point at 203.0.113.7 and 203.0.113.8.", "stackr does not follow this node's address.", ""},
		{"off three", service.NodeDetail{AddressMode: "off", RecordsAt: []string{"a", "b", "c"}},
			"Off, records differ", "Records point at a, b and c.", "stackr does not follow this node's address.", ""},
		{"off none yet", service.NodeDetail{AddressMode: "off", RecordsAt: []string{}, EffectiveIP: "203.0.113.8"},
			"Off, no records yet", "New records get 203.0.113.8.", "stackr does not follow this node's address.", ""},
		{"off nothing", service.NodeDetail{AddressMode: "off", RecordsAt: []string{}},
			"Off, no public address", "", "stackr does not follow this node's address.", ""},
		{"automatic held found", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{"203.0.113.7"}, EffectiveIP: "203.0.113.7", FoundIP: "203.0.113.7", AddressSince: &since},
			"Automatic, 203.0.113.7", "", "", "since 12-12"},
		{"automatic held not found", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{"203.0.113.7"}, EffectiveIP: "203.0.113.7", FoundIP: "203.0.113.9", AddressSince: &since},
			"Automatic, 203.0.113.7", "", "", ""},
		{"automatic differ", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{"203.0.113.7", "203.0.113.8"}, EffectiveIP: "203.0.113.7", FoundIP: "203.0.113.7", AddressSince: &since},
			"Automatic, records differ", "Records point at 203.0.113.7 and 203.0.113.8.", "", ""},
		{"automatic none yet", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{}, EffectiveIP: "203.0.113.7"},
			"Automatic, no records yet", "New records get 203.0.113.7.", "", ""},
		{"automatic none yet v6", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{}, EffectiveIP: "2001:db8::1", AddressNoIPv4: true},
			"Automatic, no records yet", "New records get 2001:db8::1.", "No IPv4 address found yet.", ""},
		{"automatic nothing", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{}},
			"Automatic, not found yet", "", "", ""},
		{"automatic held nothing found", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{"203.0.113.7"}},
			"Automatic, 203.0.113.7", "", "No new IPv4 address found yet.", ""},
		{"automatic held v6 only", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{"203.0.113.7"}, EffectiveIP: "2001:db8::1", AddressNoIPv4: true},
			"Automatic, 203.0.113.7", "", "No new IPv4 address found yet.", ""},
		{"automatic held, new one waits", service.NodeDetail{AddressMode: "automatic", RecordsAt: []string{"203.0.113.7"}, AddressNotes: wait},
			"Automatic, 203.0.113.7", "", "", ""},
		{"fixed", service.NodeDetail{AddressMode: "fixed", PublicIP: "203.0.113.5", AddressWatched: true, RecordsAt: []string{"203.0.113.7"}},
			"Fixed, 203.0.113.5", "", "", ""},
	} {
		a := addressView(c.d, "/n")
		if a.Value != c.value || a.Records != c.records || a.Line != c.ln || a.Note != c.note {
			t.Errorf("%s: value %q records %q line %q note %q", c.name, a.Value, a.Records, a.Line, a.Note)
		}
	}
}
