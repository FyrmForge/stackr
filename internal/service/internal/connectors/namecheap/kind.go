// Package namecheap is the Namecheap connector kind: an account's API
// access, with the DNS capability.
package namecheap

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// Kind is Namecheap.
type Kind struct {
	Endpoint string // "" = production; dev.env NAMECHEAP_API
}

func (Kind) Name() string  { return "namecheap" }
func (Kind) Label() string { return "Namecheap" }
func (Kind) Hint() string {
	return "DNS records and wildcard certificates for your Namecheap domains."
}

func (k Kind) New() connectors.Conn { return &Account{endpoint: k.Endpoint} }

// apiAccessURL is Namecheap's API access page, where the key and the allow list live.
const apiAccessURL = "https://ap.www.namecheap.com/settings/tools/apiaccess/"

// Steps 1 to 4 are one form posted at the last: the key never comes back.
func (Kind) Steps() []connectors.Step {
	return []connectors.Step{
		{
			Title: "API access",
			Intro: "Turn on API access in Namecheap.",
			List: []string{
				"Open Profile, Tools, Business & Dev Tools, Namecheap API Access.",
				"Turn API access on and copy the API key.",
			},
			LinkLabel: "Open Namecheap API access", LinkURL: apiAccessURL,
		},
		{Title: "Account", Fields: []connectors.Field{
			{Name: "user", Label: "Namecheap username"},
			{Name: "key", Label: "API key", Secret: true, Help: "Controls your whole Namecheap account."},
		}},
		{
			Title: "Allow list",
			Fields: []connectors.Field{
				{
					Name: "address_mode", Label: "Your server's address", Type: connectors.FieldChoice, Optional: true,
					Choices:      []string{ModeFixed, ModeChange},
					ChoiceLabels: map[string]string{ModeFixed: "Fixed", ModeChange: "Can change"},
					Help:         "Check the IP restrictions on your Namecheap account before choosing how to send calls.",
				},
				{
					Name: "client_ip", Label: "Calls come from", Prefill: connectors.ServerIPv4,
					Help: "Add this IP to Namecheap's API allow list. Behind NAT, use your router's public IPv4.",
					When: &connectors.When{Field: "address_mode", Equals: ModeFixed},
				},
				{
					Name: "through_node", Label: "Send calls through", Optional: true, Options: connectors.FixedNodes,
					Help: "Its address goes on the allow list.",
					When: &connectors.When{Field: "address_mode", Equals: ModeChange},
				},
			},
			LinkLabel: "Open Namecheap API access", LinkURL: apiAccessURL,
		},
		{Title: "Check", Intro: "stackr asks Namecheap for your domains to check the account."},
	}
}

// Account is one Namecheap account: its settings blob, and the DNS
// capability.
type Account struct {
	User     string `json:"user"`
	Key      string `json:"key"`
	ClientIP string `json:"client_ip"`
	// Mode is ModeFixed or ModeChange; a blob without it is fixed.
	Mode string `json:"address_mode,omitempty"`
	// Node is the node calls leave through ("" = this server); change mode only.
	Node string `json:"through_node,omitempty"`

	endpoint string       // "" = production; a test's server
	httpc    *http.Client // nil = the shared client
	source   string       // the address calls come from, "" = unknown
}

// Address modes.
const (
	ModeFixed  = "fixed"
	ModeChange = "change"
)

// anyIP is the ClientIp sent in change mode when the source is unknown. A
// valid public IPv4 is all Namecheap checks the format of; with "Allow API
// access from any IP" on it is not matched against the allow list. Unproven
// on a real account (RFC point 13): change it here if Namecheap disagrees.
const anyIP = "8.8.8.8"

func (a *Account) changes() bool { return a.Mode == ModeChange }

// clientIP is the ClientIp of a call.
func (a *Account) clientIP() string {
	switch {
	case !a.changes():
		return a.ClientIP
	case a.source != "":
		return a.source
	}
	return anyIP
}

var _ connectors.Outbound = (*Account)(nil)

func (a *Account) Through() string {
	if !a.changes() {
		return ""
	}
	return a.Node
}
func (a *Account) CanChange() bool     { return a.changes() }
func (a *Account) UseSource(ip string) { a.source = ip }
func (a *Account) UseDial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	if dial == nil {
		a.httpc = nil
		return
	}
	a.httpc = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext:     dial,
		IdleConnTimeout: 20 * time.Second,
	}}
}

var _ connectors.DNS = (*Account)(nil)

func (a *Account) Name() string { return "Namecheap · " + a.User }

// Values are the setup fields, for an update in place.
func (a *Account) Values() map[string]string {
	mode := ModeFixed
	if a.changes() {
		mode = ModeChange
	}
	return map[string]string{"user": a.User, "key": a.Key, "client_ip": a.ClientIP, "address_mode": mode, "through_node": a.Through()}
}

// Setup takes user, key and address_mode (fixed when empty); fixed needs
// client_ip too, change takes an optional through_node. Every bad one is
// named at once.
func (a *Account) Setup(v map[string]string) error {
	v = maps.Clone(v)
	if v["address_mode"] == "" {
		v["address_mode"] = ModeFixed
	}
	var bad []error
	if m := v["address_mode"]; m != ModeFixed && m != ModeChange {
		bad = append(bad, errs.Invalidf("address_mode", "Pick Fixed or Can change"))
		v["address_mode"] = ModeFixed
	}
	connectors.Prune(Kind{}.Steps()[2].Fields, v) // a hidden field's value is dropped
	a.User, a.Key, a.ClientIP = strings.TrimSpace(v["user"]), v["key"], strings.TrimSpace(v["client_ip"])
	a.Mode, a.Node = v["address_mode"], strings.TrimSpace(v["through_node"])
	if a.User == "" {
		bad = append(bad, errs.Invalidf("user", "Enter the Namecheap username"))
	}
	if a.Key == "" {
		bad = append(bad, errs.Invalidf("key", "Enter the API key"))
	}
	if ip, err := netip.ParseAddr(a.ClientIP); !a.changes() && (err != nil || !ip.Is4()) {
		bad = append(bad, errs.Invalidf("client_ip", "Namecheap needs this server's public IPv4 address"))
	}
	return errors.Join(bad...)
}

// APIError is Namecheap's numbered refusal.
type APIError struct{ Number, Text string }

func (e *APIError) Error() string { return "namecheap error " + e.Number + ": " + e.Text }

// explain turns a refusal into the cause the form shows (Namecheap's
// global error codes).
func (a *Account) explain(err error) error {
	var ae *APIError
	if _, typed := errs.IsInvalid(err); err == nil || typed {
		return err
	}
	if inner, ok := connectors.DialRefusal(err); ok {
		return inner
	}
	if !errors.As(err, &ae) {
		return errs.Refusedf("Namecheap did not answer. Try again in a minute.\n%v", err)
	}
	switch ae.Number {
	case "1011102", "1010102":
		return errs.Invalidf("key", "Namecheap refused the API key: it is wrong, or API access is not turned on for this account")
	case "1011150", "1017150", "1011105", "1017105", "1010105":
		if a.changes() { // client_ip is not on the form then
			return errs.Invalidf("address_mode", "Namecheap does not take calls from this address. Pick a node with a fixed address, or turn on \"Allow API access from any IP\" in Namecheap.")
		}
		return errs.Invalidf("client_ip", "Namecheap does not take API calls from %s; add it to the API allow list", a.ClientIP)
	case "1017101":
		return errs.Invalidf("user", "API access for %s is off or locked; turn it on under Namecheap API Access", a.User)
	case "1010101", "1011101", "1019103", "1016103", "1017103":
		return errs.Invalidf("user", "Namecheap does not know the API user %s", a.User)
	}
	return errs.Refusedf("Namecheap refused: %s (error %s)", ae.Text, ae.Number)
}

// plainWords names the setting a field-typed refusal is about.
var plainWords = map[string]string{"key": "API key", "client_ip": "allowed IP", "user": "API user"}

// plain is explain for the calls an org reaches through a shared server
// connector (records, the sync): the cause without the account's user or
// allowed IP, never a form field.
func (a *Account) plain(err error) error {
	err = a.explain(err)
	if inv, ok := errs.IsInvalid(err); ok {
		if inv.Field == "client_ip" || inv.Field == "address_mode" {
			return connectors.CallerRefused{Provider: "Namecheap"}
		}
		return errs.Refusedf("Namecheap refused this connector's %s. Check the connector.", plainWords[inv.Field])
	}
	return err
}

// The DNS capability: every call's refusal explained. Zones is the setup's
// and the status check's read, so its refusal names the form's field;
// the rest say it plainly.

func (a *Account) Zones(ctx context.Context) ([]connectors.Zone, error) {
	zs, err := a.zones(ctx)
	return zs, a.explain(err)
}

func (a *Account) Get(ctx context.Context, zone string) ([]libdns.Record, error) {
	rs, err := a.get(ctx, zone)
	return rs, a.plain(err)
}

func (a *Account) GetMail(ctx context.Context, zone string) ([]libdns.Record, string, error) {
	rs, email, err := a.getMail(ctx, zone)
	return rs, noMX(email), a.plain(err)
}

func (a *Account) Append(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	out, err := a.append(ctx, zone, rs)
	return out, a.plain(err)
}

func (a *Account) Set(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	out, err := a.set(ctx, zone, rs)
	return out, a.plain(err)
}

// Replace is connectors.ReplaceDNS.
func (a *Account) Replace(ctx context.Context, zone string, del, put []libdns.Record) error {
	return a.plain(a.replace(ctx, zone, del, put))
}

func (a *Account) Delete(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	out, err := a.delete(ctx, zone, rs)
	return out, a.plain(err)
}

func (a *Account) TakeOver(ctx context.Context, zone string) error {
	return a.plain(a.takeOver(ctx, zone))
}
