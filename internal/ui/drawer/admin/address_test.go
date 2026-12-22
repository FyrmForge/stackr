package admin

import (
	"context"
	"strings"
	"testing"
)

func TestAddressPlanStates(t *testing.T) {
	plan := AddressPlanView{
		Typed: "198.51.100.7", Found: "203.0.113.9", Confirm: "/c", Cancel: "/x",
		Zones: []AddressZone{{Zone: "acme.dev", Records: []AddressRecord{{Host: "shop.acme.dev"}, {Host: "blog.acme.dev", Foreign: true}}}},
		Left:  []AddressRecord{{Host: "old.other.dev"}},
		Files: []string{"app.acme.dev A (stacks/app.yaml)"}, Unread: []string{"a.dev", "b.dev"},
	}
	for name, c := range map[string]struct {
		v    AddressPlanView
		want []string
	}{
		"moves": {plan, []string{"2 records move from 198.51.100.7 to 203.0.113.9 once 203.0.113.9 answers, or when you press Move now.", "Show the records", "made outside stackr", "1 record stays at 198.51.100.7, outside what stackr manages.",
			"stays: edit the stack file.", "Could not read a.dev, b.dev.", "Switch to Automatic", ">Cancel<"}},
		"one move": {AddressPlanView{Typed: "198.51.100.7", Found: "203.0.113.9", Confirm: "/c", Cancel: "/x",
			Zones: []AddressZone{{Zone: "acme.dev", Records: []AddressRecord{{Host: "shop.acme.dev"}}}}}, []string{"1 record moves from 198.51.100.7 to 203.0.113.9 once 203.0.113.9 answers, or when you press Move now."}},
		"nothing found": {AddressPlanView{Typed: "198.51.100.7", Confirm: "/c", Cancel: "/x",
			Zones: []AddressZone{{Zone: "acme.dev", Records: []AddressRecord{{Host: "shop.acme.dev"}}}}},
			[]string{"Nothing is found yet. 1 record stays at 198.51.100.7 until a new address is found and answers, or you confirm it.", "Show the records", "shop.acme.dev", "Switch to Automatic"}},
		"no records": {AddressPlanView{Typed: "198.51.100.7", Found: "203.0.113.9", Confirm: "/c", Cancel: "/x"},
			[]string{"No records point at 198.51.100.7."}},
		"only left": {AddressPlanView{Typed: "198.51.100.7", Left: []AddressRecord{{Host: "old.other.dev"}}, Confirm: "/c", Cancel: "/x"},
			[]string{"No record moves.", "1 record stays at 198.51.100.7, outside"}},
		"unread": {AddressPlanView{Typed: "198.51.100.7", Unread: []string{"a.dev"}, Confirm: "/c", Cancel: "/x"},
			[]string{"Records at 198.51.100.7 are not all known.", "Could not read a.dev."}},
		"others": {AddressPlanView{Typed: "198.51.100.7", Found: "203.0.113.9", Others: []string{"198.51.100.30", "198.51.100.31"}, Confirm: "/c", Cancel: "/x",
			Zones: []AddressZone{{Zone: "acme.dev", Records: []AddressRecord{{Host: "shop.acme.dev"}}}}},
			[]string{"1 record moves from 198.51.100.7 to 203.0.113.9 once 203.0.113.9 answers, or when you press Move now.", "Records at 198.51.100.30 and 198.51.100.31 move too."}},
		"refused": {AddressPlanView{Refused: "Not allowed.", Cancel: "/x"}, []string{"Not allowed.", ">Cancel<"}},
	} {
		body := render(t, AddressPlan(c.v))
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s lacks %q in\n%s", name, w, body)
			}
		}
		if name == "refused" && strings.Contains(body, "Switch to Automatic") {
			t.Error("a refused plan offers the switch")
		}
	}
}

func TestNodeAddressStates(t *testing.T) {
	loading := render(t, nodeAddress(NodeAddress{Value: "Fixed, 1.2.3.4", PlanLoad: "/plan"}))
	for _, w := range []string{`hx-get="/plan"`, `aria-busy="true"`, "data-hold"} {
		if !strings.Contains(loading, w) {
			t.Errorf("loading lacks %q", w)
		}
	}
	rest := render(t, nodeAddress(NodeAddress{Value: "Automatic, not found yet", Events: "/e", Refetch: "/r", Action: "/a"}))
	for _, w := range []string{"Automatic, not found yet", `sse-connect="/e"`, `data-sse-guard`, ">Change</span>", `<label for="public_ip"`} {
		if !strings.Contains(rest, w) {
			t.Errorf("rest lacks %q", w)
		}
	}
}

func TestNodeAddressNoteAndLabels(t *testing.T) {
	body := render(t, nodeAddress(NodeAddress{Value: "Automatic, 1.2.3.4", Action: "/a", Keep: "/k",
		Notes: []AddressNote{{Message: "wrong", Tone: "danger", Switch: true, Keep: true}}}))
	for _, w := range []string{"Keep typed address", "Switch to Automatic", `<legend class="sr-only">Public address</legend>`} {
		if !strings.Contains(body, w) {
			t.Errorf("lacks %q", w)
		}
	}
	if strings.Contains(body, `text-rw-muted">Public address</span>`) {
		t.Error("row label is back")
	}
}

func TestNodeAddressBusy(t *testing.T) {
	body := render(t, nodeAddress(NodeAddress{Busy: true, Switch: true, Action: "/a", Line: "Updating"}))
	for _, want := range []string{"Updating the DNS records.", `role="status"`, `disabled>Switch to Automatic`, ">Change</button>"} {
		if !strings.Contains(body, want) {
			t.Errorf("busy address lacks %q", want)
		}
	}
	if strings.Contains(body, "<details") {
		t.Error("busy address offers an edit form")
	}
}

// A change the service says cannot be dismissed (it is being moved) has no
// Dismiss button, whatever else the row says.
func TestAddressChangeWithoutDismiss(t *testing.T) {
	row := AddressChangeRow{ID: "a", Summary: "Address changing from 1.1.1.1 to 2.2.2.2.", State: "Moving", Busy: true, Open: true}
	for _, dismiss := range []string{"", "/x/dismiss"} {
		row.Dismiss = dismiss
		var b strings.Builder
		if err := AddressChangesInner(AddressChangesView{Rows: []AddressChangeRow{row}}).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(b.String(), "Dismiss"); got != (dismiss != "") {
			t.Errorf("dismiss %q: button shown = %v", dismiss, got)
		}
	}
}

func TestNodeAddressOffAndOldTypedStates(t *testing.T) {
	off := render(t, nodeAddress(NodeAddress{Value: "Off, no public address", Mode: "off", Line: "stackr does not follow this node's address.", Switch: true, Action: "/a"}))
	for _, w := range []string{"Off, no public address", "stackr does not follow this node&#39;s address.", "Switch to Automatic",
		`value="off" checked`, `value="automatic" class`, "Records for your sites use the node's own public address. If it has none, they stay as they are. The panel's own name still follows its address."} {
		if !strings.Contains(off, w) {
			t.Errorf("off lacks %q", w)
		}
	}
	old := render(t, nodeAddress(NodeAddress{Value: "Fixed, 1.2.3.4", Mode: "fixed", Typed: "1.2.3.4", Line: "stackr does not watch this address.", Switch: true, Action: "/a"}))
	for _, w := range []string{"stackr does not watch this address.", "Switch to Automatic", `value="fixed" checked`} {
		if !strings.Contains(old, w) {
			t.Errorf("old typed lacks %q", w)
		}
	}
	plain := render(t, nodeAddress(NodeAddress{Value: "Fixed, 1.2.3.4", Mode: "fixed", Action: "/a"}))
	if strings.Contains(plain, "Switch to Automatic") || strings.Contains(plain, "does not") {
		t.Error("a watched fixed node offers a switch or a line")
	}
}
