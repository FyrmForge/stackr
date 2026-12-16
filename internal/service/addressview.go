package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// addressview.go is what the address screens, the API and the CLI read, so
// none of them decides anything: the save, a node's address facts, and what
// can be done about a notice.

// AddressNote is a problem about one node's address, with what the admin can
// do about it there.
type AddressNote struct {
	Message  string
	Severity string // SevCritical, SevWarning or SevInfo
	// CanSwitch: Switch to Automatic helps. CanKeep: the typed address may
	// be kept as it is.
	CanSwitch, CanKeep bool
	// Link and LinkText point at the page that has more (a change waiting).
	Link, LinkText string
}

// AddressRecords values: what the DNS records are doing after a saved address.
const (
	RecordsUpdating = "updating"
	RecordsFailed   = "failed"
	// RecordsWaiting: nothing is written, an Automatic node has no address
	// to write yet. It is no failure and no update.
	RecordsWaiting = "waiting"
)

func addressRecordsState(f addressFactsOut) string {
	switch {
	case f.Busy:
		return RecordsUpdating
	case f.NoAddress: // an Off node with no address: nothing failed, the records stay
		return RecordsWaiting
	case f.Failed != "":
		return RecordsFailed
	case f.Looking:
		return RecordsWaiting
	}
	return ""
}

// addressFactsOut is what addressFacts says. Failed is empty while Looking.
// Waiting is the new address of the open held change naming the node ("" =
// none); NoIPv4 is false while one waits (the address is found, it waits for
// the admin).
type addressFactsOut struct {
	Since   *time.Time
	Busy    bool
	Failed  string
	Looking bool
	// NoAddress: all that failed is the missing address of this node, which
	// stackr does not look for. Failed says so; the banner names it too.
	NoAddress bool
	Waiting   string
	NoIPv4    bool
	Notes     []AddressNote
}

// addressFacts is a node's address as its drawer shows it beyond the mode:
// since when the found address is the one in use, whether its records are
// being updated, why the last update failed, and the open notes.
func (o *Orchestrator) addressFacts(ctx context.Context, n store.Node, found string, foundAt *time.Time, effective string) (out addressFactsOut) {
	if n.PublicIP == "" && found != "" && found == effective && foundAt != nil {
		out.Since = foundAt
	}
	auto := n.PublicIP == "" && !n.AddressOff
	busy, failed := o.addressSync(ctx, n)
	missing, own := o.dnsSync.missingAddress(failed, n.ID)
	out.Looking, out.NoAddress = auto && own, !auto && own
	if missing && !own {
		failed = "" // another node's records wait for an address, not these
	}
	var notes []AddressNote
	for _, key := range []string{addrTypedAlert(n.ID), addrClosedAlert(n.ID)} {
		v, ok, err := o.store.Settings.Get(ctx, problemKey(key))
		if err != nil || !ok {
			continue
		}
		var r problemRow
		if json.Unmarshal([]byte(v), &r) != nil {
			continue
		}
		typed := key == addrTypedAlert(n.ID)
		notes = append(notes, AddressNote{Message: r.Message, Severity: r.Severity, CanSwitch: typed, CanKeep: typed})
	}
	if cs, err := o.AddressChanges(ctx); err == nil {
		for _, c := range cs {
			if !c.open() || !slices.Contains(c.Nodes, n.ID) {
				continue
			}
			link := "/-/admin/domains?change=" + c.ID
			if c.Hold != "" {
				out.Waiting = c.New
				notes = append(notes, AddressNote{Message: "New address " + c.New + " is waiting for you.", Severity: SevWarning, Link: link, LinkText: "Open domains"})
			} else if c.Runnable() && failed == "" && !busy && !o.dnsKick.isBusy() {
				failed = o.moveFailure(ctx, c)
			}
		}
	}
	if out.Looking {
		failed = "" // the block says it is looking, or that a found address waits
	}
	out.Busy, out.Failed, out.Notes = busy, failed, notes
	out.NoIPv4 = auto && o.onlyIPv6(ctx, n, AddressAutomatic) && out.Waiting == ""
	return out
}

// addressDo is what an address problem offers in place, by its key: the
// one place the key shapes are read.
func addressDo(key string) (do, on string) {
	if id, ok := strings.CutPrefix(key, "address.changed."); ok {
		return "dismiss", id
	}
	if id, ok := strings.CutPrefix(key, "address.typed."); ok {
		return "keep", id
	}
	return "", ""
}

// AddressSave is the answer of SaveNodeAddress.
type AddressSave struct {
	// NeedsPlan: leaving a typed address for Automatic moves records, so
	// the plan comes first; nothing was saved.
	NeedsPlan bool
	// Records is what the DNS records are doing now (RecordsUpdating,
	// RecordsFailed or ""): the screen that shows it adds no note.
	Records string
}

// SaveNodeAddress (server admin) saves a node's address from the form: mode
// is automatic, fixed or off ("" = fixed when an address is given, else the
// typed address is cleared and the node's watch setting stays). A typed
// address that ends up on Automatic is only saved once confirmed; before that
// the answer says a plan must be shown first.
func (o *Orchestrator) SaveNodeAddress(ctx context.Context, by *Principal, ref, mode, address string, confirmed bool) (AddressSave, error) {
	if err := nodeAdmin(by); err != nil {
		return AddressSave{}, err
	}
	n, err := o.nodeByRef(ctx, ref)
	if err != nil {
		return AddressSave{}, err
	}
	address = strings.TrimSpace(address)
	if mode == AddressAutomatic || mode == AddressOff {
		address = ""
	}
	toAutomatic := mode == AddressAutomatic || (mode == "" && !n.AddressOff)
	if address == "" && toAutomatic && !confirmed {
		if from, err := o.leavingAddress(ctx, n); err != nil || from != "" {
			return AddressSave{NeedsPlan: err == nil}, err
		}
	}
	out, err := o.SetNodeAddress(ctx, by, ref, mode, address)
	return AddressSave{Records: out.AddressRecords}, err
}

// addressState is a change as the screens say it: its state, why, and
// whether Move now is offered. holdNode is the shared hold's node name.
// warn, Move now's question, repeats why the change waits: the mail's link
// opens it over the row.
func (o *Orchestrator) addressState(ctx context.Context, c AddressChange, holdNode string, holdOffline bool) (state, why, failed string, canMove bool, warn string) {
	switch {
	case c.DoneAt != nil || c.Dismissed:
		return "done", "", "", false, ""
	case c.Hold != "":
		warn = "This also repoints records made outside stackr to " + c.New + "."
		if c.Hold == HoldUnverified {
			warn = c.probeWhy() + " Moves every record at " + c.Old + " to " + c.New + ", also the ones made outside stackr."
		}
		if c.Hold == HoldShared {
			warn = holdNode + " still uses one of the two addresses. " + warn
			return "waits_node", holdWhy(c, holdNode, holdOffline), "", true, warn
		}
		if c.Hold == HoldOneSource {
			warn = holdWhy(c, "", false) + " " + warn
		}
		return "waits_you", holdWhy(c, holdNode, false), "", true, warn
	case c.Runnable() && !o.dnsKick.isBusy():
		// the change's own red problem says why; a sync running or queued is a retry
		if why := o.moveFailure(ctx, c); why != "" {
			if len(c.Done) > 0 {
				// stackr cannot know whether the zone it could not read has a record at the old address
				return "partly", "Could not update " + strings.Join(c.Zones, ", ") + ". " + retryText, why, false, ""
			}
			return "failed", "The DNS records could not be updated. " + retryText, why, false, ""
		}
	}
	return "moving", "Updating the DNS records.", "", false, ""
}

// moveFailure is why the change's records did not all move, from its own red
// problem; "" while none. A sync that runs or is queued is a retry, so the
// caller asks only when none does.
func (o *Orchestrator) moveFailure(ctx context.Context, c AddressChange) string {
	v, ok, err := o.store.Settings.Get(ctx, problemKey(addrMoveAlert+c.ID))
	if err != nil || !ok {
		return ""
	}
	var r problemRow
	if json.Unmarshal([]byte(v), &r) != nil {
		return ""
	}
	return r.Message
}

// retryText says when a failed records update runs again; dnsRetryEvery is
// that wait.
const retryText = "stackr tries again every 5 minutes."

// holdWhy is the plain reason a change waits.
func holdWhy(c AddressChange, holdNode string, offline bool) string {
	switch c.Hold {
	case HoldShared:
		if offline {
			return holdNode + " is offline and may still use the old address. After 24 hours it no longer counts."
		}
		return holdNode + " still uses the old address or already uses the new one."
	case HoldUnverified:
		return c.ProbeText()
	}
	return "Only one source says the address changed."
}
