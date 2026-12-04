// Package cloudflare is the Cloudflare connector kind: an API token, with
// the DNS capability and the proxy tile ingress.
package cloudflare

import (
	"context"
	"errors"
	"strings"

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
			"Open My Profile, API Tokens, Create Token, Create Custom Token.",
			"Add the permissions Zone Read, DNS Edit and Zone Settings Read.",
			"Pick the zones it may reach, create the token and copy it.",
		},
		LinkLabel: "Open Cloudflare API tokens", LinkURL: "https://dash.cloudflare.com/profile/api-tokens",
		Fields: []connectors.Field{
			{Name: "token", Label: "API token", Secret: true, Help: "Reaches the zones you picked."},
		},
	}}
}

// Account is one Cloudflare token: its settings blob, and the DNS
// capability and the tile ingress.
type Account struct {
	Token string `json:"token"`
	Acct  string `json:"account,omitempty"` // the account name read at setup

	endpoint string // "" = production; a test's server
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
func (a *Account) Values() map[string]string { return map[string]string{"token": a.Token} }

// Setup takes the token, checks it with Cloudflare and reads the account
// name off the zone list.
func (a *Account) Setup(v map[string]string) error {
	a.Token = strings.TrimSpace(v["token"])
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
	if !errors.As(err, &ae) {
		return errs.Refusedf("Cloudflare did not answer. Try again in a minute.\n%v", err)
	}
	switch {
	case ae.Status == 401:
		return errs.Invalidf("token", "Cloudflare refused the API token: it is wrong, expired or turned off")
	case ae.Status == 403:
		return errs.Invalidf("token", "The API token lacks the permission %s", ae.perm())
	case ae.Status == 429:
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
