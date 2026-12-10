// Package all registers the connector kinds: the only place outside a
// kind's own package that names one. A new kind is one line here.
package all

import (
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/cloudflare"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/github"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/namecheap"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/smtp"
)

// Kinds is every built-in kind, in the add dialog's order. opts are dev.env's
// options by kind name, then option name: namecheap.api and cloudflare.api
// replace those APIs' URLs, github.url and github.ca point GitHub at a fake
// and its CA. smtp.offline stops the SMTP kind dialing; service.New sets it
// when Config.MailTransport is set, not dev.env. A missing option means
// production.
func Kinds(opts map[string]map[string]string) ([]connectors.Kind, error) {
	gh := github.Kind{}
	if u := opts["github"]["url"]; u != "" {
		var err error
		if gh, err = github.NewKind(u, opts["github"]["ca"]); err != nil {
			return nil, err
		}
	}
	return []connectors.Kind{gh, namecheap.Kind{Endpoint: opts["namecheap"]["api"]}, cloudflare.Kind{Endpoint: opts["cloudflare"]["api"]}, smtp.Kind{Offline: opts["smtp"]["offline"] == "true"}}, nil
}
