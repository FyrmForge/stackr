// Package cloudflare is the Cloudflare connector kind: an API token, with
// the DNS capability and the proxy tile ingress.
package cloudflare

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// Kind is Cloudflare.
type Kind struct {
	Endpoint string // "" = production; dev.env CLOUDFLARE_API
}

func (Kind) Name() string  { return "cloudflare" }
func (Kind) Label() string { return "Cloudflare" }
func (Kind) Hint() string {
	return "DNS records and the Cloudflare proxy for your Cloudflare domains."
}

func (k Kind) New() connectors.Conn { return &Account{endpoint: k.Endpoint} }

func (Kind) Steps() []connectors.Step {
	return []connectors.Step{{
		Title: "API token",
		Intro: "Make an API token in Cloudflare.",
		List: []string{
			"Open your profile, API credentials, API tokens, Create token.",
			"Pick Start from scratch, then Start with a Zone policy.",
			"Choose the zones it may reach.",
			"Under DNS & Zones tick DNS Edit, Zone Read and Zone Settings Read.",
			"Create the token and copy it.",
		},
		LinkLabel: "Open Cloudflare API tokens", LinkURL: "https://dash.cloudflare.com/profile/api-tokens",
		Fields: []connectors.Field{
			{Name: "token", Label: "API token", Secret: true, Help: "Reaches the zones you picked."},
			{
				Name: "through_node", Label: "Send calls through", Optional: true, Options: connectors.FixedNodes,
				Help: "Only if your token has an IP filter.",
			},
		},
	}}
}

// Account is one Cloudflare token: its settings blob, and the DNS
// capability and the tile ingress.
type Account struct {
	Token string `json:"token"`
	Acct  string `json:"account,omitempty"` // the account name read at setup
	// Node is the node calls leave through ("" = this server).
	Node string `json:"through_node,omitempty"`

	endpoint string       // "" = production; a test's server
	httpc    *http.Client // nil = the shared client
}

var _ connectors.Outbound = (*Account)(nil)

func (a *Account) Through() string { return a.Node }

// CanChange is false: a token's IP filter is the user's, not stackr's address.
func (a *Account) CanChange() bool  { return false }
func (a *Account) UseSource(string) {}

// UseDial makes calls dial with dial (nil = direct). It comes before Setup,
// which calls the API. TLS to the API host stays with this process, so the
// token never reaches the node in the clear.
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

func (a *Account) hc() *http.Client {
	if a.httpc != nil {
		return a.httpc
	}
	return client
}

var (
	_ connectors.DNS         = (*Account)(nil)
	_ connectors.ReplaceDNS  = (*Account)(nil)
	_ connectors.TileIngress = (*Account)(nil)
	_ connectors.DomainFacts = (*Account)(nil)
	_ connectors.Valuer      = (*Account)(nil)
)

func (a *Account) Name() string {
	if a.Acct == "" {
		return "Cloudflare"
	}
	return "Cloudflare · " + a.Acct
}

// Values are the setup fields, for an update in place.
func (a *Account) Values() map[string]string {
	return map[string]string{"token": a.Token, "through_node": a.Node}
}

// Setup takes the token, checks it with Cloudflare and reads the account
// name off the zone list.
func (a *Account) Setup(v map[string]string) error {
	a.Token, a.Node = strings.TrimSpace(v["token"]), strings.TrimSpace(v["through_node"])
	if a.Token == "" {
		return errs.Invalidf("token", "Enter the API token")
	}
	ctx := context.Background()
	if err := a.verify(ctx); err != nil {
		return a.explain(err)
	}
	zs, err := a.zoneList(ctx, "")
	if err != nil {
		return a.explain(err)
	}
	a.Acct = ""
	if len(zs) > 0 {
		a.Acct = zs[0].Account.Name
	}
	return nil
}

// explain turns a refusal into the cause the form shows.
func (a *Account) explain(err error) error {
	var ae *APIError
	if _, typed := errs.IsInvalid(err); err == nil || typed {
		return err
	}
	if inner, ok := connectors.DialRefusal(err); ok {
		return inner
	}
	if !errors.As(err, &ae) {
		return errs.Refusedf("Cloudflare did not answer. Try again in a minute.\n%v", err)
	}
	switch ae.Status {
	case 401:
		return errs.Invalidf("token", "Cloudflare refused the API token: it is wrong, expired or turned off")
	case 403:
		return errs.Invalidf("token", "The API token lacks the permission %s", ae.perm())
	case 429:
		return errs.Refusedf("Cloudflare is busy. Try again in a minute.")
	}
	return errs.Refusedf("Cloudflare refused: %s", ae.Text)
}

// plain is explain for the calls an org reaches through a shared server
// connector: the cause, never a form field.
func (a *Account) plain(err error) error {
	err = a.explain(err)
	if inv, ok := errs.IsInvalid(err); ok {
		return errs.Refusedf("Cloudflare refused this connector's token (%s). Check the connector.", inv.Msg)
	}
	return err
}
