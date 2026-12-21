package service

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// HostMove is where a host stands in its move between the public and the
// private ingress, read from the stored cutover (so it survives a restart and
// a reload, and every panel reads the same one).
type HostMove struct {
	Going    string // "private" or "public"
	Step, Of int
	Text     string // "Going private, 2 of 4: waiting for the proxy to apply the change."
}

// HostMoves are the hosts in a move, by host (canonical, as the plan keys it).
func (o *Orchestrator) HostMoves(ctx context.Context) (map[string]HostMove, error) {
	rows, err := o.cutovers.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]HostMove, len(rows))
	for _, r := range rows {
		if m, ok := moveOf(r); ok {
			out[r.Host] = m
		}
	}
	return out, nil
}

// moveOf is the words for cutover row r. The steps are the driver's own
// (cutoverHost): going private closes the public address, removes the public
// DNS records, gets the private address ready (the connector's probe), then
// publishes the private DNS; going public opens the public address and
// writes its records, removes the private DNS, then closes the private
// address. A wait reads its stored reason ("Waiting for ..."); a failure
// that has no such sentence says what the step was doing and that it retries.
func moveOf(r store.IngressCutover) (HostMove, bool) {
	var m HostMove
	var phrase string
	switch r.Direction + "/" + r.Step {
	case cutToPrivate + "/" + stepRoutes:
		m.Going, m.Step, m.Of, phrase = "private", 1, 4, "closing the public address"
	case cutToPrivate + "/" + stepRecords:
		m.Going, m.Step, m.Of, phrase = "private", 2, 4, "removing the public DNS records"
	case cutToPrivate + "/" + stepSplit:
		m.Going, m.Step, m.Of, phrase = "private", 3, 4, "getting the private address ready"
		if r.Generation == cutPublished {
			m.Step, phrase = 4, "publishing the private DNS"
		}
		if r.Generation == cutParked {
			r.Error = "Waiting until it can be served privately."
		}
	case cutToPublic + "/" + stepRoutes:
		m.Going, m.Step, m.Of, phrase = "public", 1, 3, "opening the public address"
	case cutToPublic + "/" + stepSplit:
		m.Going, m.Step, m.Of, phrase = "public", 2, 3, "removing the private DNS"
	case cutToPublic + "/" + stepRetire:
		m.Going, m.Step, m.Of, phrase = "public", 3, 3, "closing the private address"
	default:
		return m, false
	}
	head := fmt.Sprintf("Going %s, %d of %d: ", m.Going, m.Step, m.Of)
	switch why := strings.TrimSpace(r.Error); {
	case why == "":
		m.Text = head + phrase + "."
	case strings.HasPrefix(why, "Waiting "):
		c, n := utf8.DecodeRuneInString(why)
		m.Text = head + string(unicode.ToLower(c)) + why[n:]
	default:
		m.Text = head + phrase + ". It failed and tries again."
	}
	return m, true
}
