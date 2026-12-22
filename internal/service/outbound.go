package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
)

// outbound.go routes a connection's calls: straight out, or through a node
// (its dial), and says which address they come from. One place prepares a
// connection before any use: open() for a saved one, add and update for the
// values about to be saved.

// throughField is the settings field that names the node.
const throughField = "through_node"

// ThroughError says why calls through a node cannot go. It is an
// errs.ErrRefused. Msg names the node. Named: Error says it; else Error is
// neutral, since an org reaches a shared server connector and must not learn
// the node's name. A connection is opened Named only for a server admin's
// own verb on a server connector (see openAs).
type ThroughError struct {
	Msg   string
	Named bool
}

func (e *ThroughError) Error() string {
	if e.Named {
		return e.Msg
	}
	return "This connector cannot reach its provider right now."
}

// asThrough is err with a ThroughError in it set Named or not.
func asThrough(err error, named bool) error {
	if te := new(ThroughError); errors.As(err, &te) {
		return &ThroughError{Msg: te.Msg, Named: named}
	}
	return err
}
func (e *ThroughError) Is(target error) bool { return target == errs.ErrRefused }

// nodePick is a node the through field offers.
type nodePick struct {
	ID, Name string
	Offline  bool
}

// ownV4 is the first public IPv4 a node reports on its own interface; a
// typed address does not count.
func (o *Orchestrator) ownV4(id string) string {
	if o.mesh == nil {
		return ""
	}
	for _, a := range o.mesh.publicOf(id) {
		if a.Is4() {
			return a.String()
		}
	}
	return ""
}

// throughPicks is the nodes calls may go through: online workers with a
// public IPv4 of their own and the tunnel route. A saved node that no longer
// qualifies stays in the list, marked offline, so an edit keeps it.
func (o *Orchestrator) throughPicks(ctx context.Context, saved string) []nodePick {
	var out []nodePick
	ns, _ := o.store.Nodes.List(ctx)
	for _, n := range ns {
		if n.Role != node.Worker {
			continue
		}
		ok := false
		if n.Status == node.StatusOnline && o.mesh != nil && o.ownV4(n.ID) != "" {
			f, has := o.mesh.factsOf(n.ID)
			ok = has && f.Outbound
		}
		if ok || n.ID == saved {
			out = append(out, nodePick{ID: n.ID, Name: n.Name, Offline: !ok})
		}
	}
	slices.SortFunc(out, func(a, b nodePick) int { return strings.Compare(a.Name, b.Name) })
	if saved != "" && !slices.ContainsFunc(out, func(p nodePick) bool { return p.ID == saved }) {
		out = append(out, nodePick{ID: saved, Name: o.nodeDown(ctx, saved).Name, Offline: true})
	}
	return out
}

// tunnelClient is the agent client of node id, or a ThroughError naming it.
func (o *Orchestrator) tunnelClient(ctx context.Context, id string) (*workerclient.Client, error) {
	n, err := o.store.Nodes.Get(ctx, id)
	if errors.Is(err, errs.ErrNotFound) {
		return nil, &ThroughError{Msg: "Calls go through " + o.nodeDown(ctx, id).Name + ", which was removed."}
	}
	if err != nil {
		return nil, err
	}
	if n.Role == node.Worker && n.Status == node.StatusOnline {
		if cl, err := o.nodeExtras(id); err == nil {
			return cl, nil
		}
	}
	return nil, &ThroughError{Msg: "Calls go through " + n.Name + ", which is offline."}
}

// dialVia is a dial that leaves through node id. The node is looked up on
// every dial, so a node that went away is an error at use, never a direct call.
func (o *Orchestrator) dialVia(id string, named bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		cl, err := o.tunnelClient(ctx, id)
		if err != nil {
			return nil, asThrough(err, named)
		}
		c, err := cl.DialThrough(ctx, network, addr)
		if err == nil {
			return c, nil
		}
		name := o.nodeDown(ctx, id).Name
		switch {
		case errors.Is(err, workerclient.ErrAgentTooOld):
			return nil, &ThroughError{Msg: "Calls go through " + name + ", whose agent is too old.", Named: named}
		case errors.Is(err, workerclient.ErrTunnelRefused):
			return nil, &ThroughError{Msg: name + " refused the call.", Named: named}
		case errors.Is(err, workerclient.ErrNodeUnreachable):
			return nil, &ThroughError{Msg: "Calls go through " + name + ", which cannot be reached.", Named: named}
		}
		return nil, err
	}
}

// route sets how ob's calls leave: through a node (its dial, its own
// address), else direct, with the controller's address when the server's can
// change. The cluster map behind serverIPv4 is built only then.
func (o *Orchestrator) route(ctx context.Context, ob connectors.Outbound, through string, change, named bool) {
	if through != "" {
		ob.UseDial(o.dialVia(through, named))
		ob.UseSource(o.ownV4(through))
		return
	}
	ob.UseDial(nil)
	src := ""
	if change {
		src = o.serverIPv4(ctx)
	}
	ob.UseSource(src)
}

// prepare routes a saved connection by its own settings; named: its errors
// name the node (an admin's verb).
func (o *Orchestrator) prepare(ctx context.Context, conn connectors.Conn, named bool) {
	if ob, ok := connectors.OutboundOf(conn); ok {
		o.route(ctx, ob, ob.Through(), ob.CanChange(), named)
	}
}

// prepareFor routes conn before its Setup, from the values about to be set
// up (conn knows nothing yet). A node that cannot take calls is refused on
// the field.
func (o *Orchestrator) prepareFor(ctx context.Context, k connectors.Kind, conn connectors.Conn, vals map[string]string, named bool) error {
	ob, ok := connectors.OutboundOf(conn)
	if !ok {
		return nil
	}
	scratch := k.New()
	b, _ := json.Marshal(vals)
	_ = json.Unmarshal(b, scratch) // the settings blob keys are the field names
	so, ok := connectors.OutboundOf(scratch)
	if !ok {
		return nil
	}
	if id := so.Through(); id != "" {
		if _, err := o.tunnelClient(ctx, id); err != nil {
			var te *ThroughError
			if errors.As(err, &te) {
				return errs.Invalidf(throughField, "%s", te.Msg)
			}
			return err
		}
	}
	o.route(ctx, ob, so.Through(), so.CanChange(), named)
	return nil
}

// formFields is fs as the form shows them: a field that asks for the nodes
// becomes a choice of them (server level only, and only when there is a
// node or a saved one), and a note about a hidden address moves into that
// field's help. saved holds the connection's current values.
func (o *Orchestrator) formFields(ctx context.Context, org *string, fs []ConnectorField, saved map[string]string) []ConnectorField {
	out := make([]ConnectorField, 0, len(fs))
	var picks []nodePick
	got := false
	for _, f := range fs {
		if f.Options != connectors.FixedNodes {
			out = append(out, f)
			continue
		}
		if org != nil {
			continue
		}
		if !got {
			picks, got = o.throughPicks(ctx, saved[f.Name]), true
		}
		if len(picks) == 0 {
			continue
		}
		f.Type, f.Optional = FieldChoice, true
		f.Choices, f.ChoiceLabels = []string{""}, map[string]string{"": "This server"}
		for _, p := range picks {
			f.Choices = append(f.Choices, p.ID)
			f.ChoiceLabels[p.ID] = p.Name
			if p.Offline {
				f.ChoiceLabels[p.ID] += " (offline)"
			}
		}
		out = append(out, f)
	}
	return out
}

// formSteps is steps with their fields as formFields draws them. Where the
// node pick is offered, the address mode's help also names the node fix; a
// server that follows a found address is told to pick Can change on the
// allowed IP's help.
func (o *Orchestrator) formSteps(ctx context.Context, org *string, steps []ConnectorStep, saved map[string]string) []ConnectorStep {
	out := slices.Clone(steps)
	var found *bool
	for i, s := range out {
		s.Fields = o.formFields(ctx, org, s.Fields, saved)
		withNodes := slices.ContainsFunc(s.Fields, func(f ConnectorField) bool { return f.Options == connectors.FixedNodes })
		for j, f := range s.Fields {
			switch {
			case f.Name == "address_mode" && withNodes:
				f.Help = strings.TrimSpace(f.Help + " Or send calls through a node with a fixed address.")
			case f.Prefill == connectors.ServerIPv4 && f.When != nil:
				if found == nil {
					b := o.serverAddressFound(ctx)
					found = &b
				}
				if *found {
					f.Help += " Your address can change: pick Can change."
				}
			default:
				continue
			}
			s.Fields[j] = f
		}
		out[i] = s
	}
	return out
}

// serverAddressFound: the controller sits behind a router and follows the
// address the watch found (Automatic).
func (o *Orchestrator) serverAddressFound(ctx context.Context) bool {
	id, err := o.controllerID(ctx)
	if err != nil {
		return false
	}
	n, err := o.store.Nodes.Get(ctx, id)
	return err == nil && o.nodeAddress(ctx, n).From == addrFound
}

// ConnectorFormFor is ConnectorKindFor with its steps as the form draws
// them: the node pick filled in, for the server level.
func (o *Orchestrator) ConnectorFormFor(ctx context.Context, org *string, name string) (ConnectorKind, error) {
	k, err := o.kindFor(org, name)
	if err != nil {
		return ConnectorKind{}, err
	}
	out := kindOf(k)
	out.Steps = o.formSteps(ctx, org, out.Steps, nil)
	if out.Alt != nil {
		alt := *out.Alt
		alt.Steps = o.formSteps(ctx, org, alt.Steps, nil)
		out.Alt = &alt
	}
	return out, nil
}

// DefaultControls gives each choice field that another field's When points
// at its first choice while empty: an empty address mode is the first one.
func DefaultControls(fs []connectors.Field, vals map[string]string) {
	for _, f := range fs {
		if f.When == nil || vals[f.When.Field] != "" {
			continue
		}
		if i := slices.IndexFunc(fs, func(c connectors.Field) bool { return c.Name == f.When.Field }); i >= 0 && len(fs[i].Choices) > 0 {
			vals[f.When.Field] = fs[i].Choices[0]
		}
	}
}

// settleNodes takes a node's name for its id in the values of fields that
// pick a node, and refuses one the form does not offer: raw is the kind's
// fields, offered what formFields left of them.
func settleNodes(raw, offered []connectors.Field, vals map[string]string) error {
	for _, r := range raw {
		v := strings.TrimSpace(vals[r.Name])
		if r.Options == "" || v == "" {
			continue
		}
		i := slices.IndexFunc(offered, func(f connectors.Field) bool { return f.Name == r.Name })
		if i < 0 {
			return errs.Invalidf(r.Name, "Not available here.")
		}
		if f := offered[i]; !slices.Contains(f.Choices, v) {
			var hit []string // a name is the label without its offline mark; node names are not unique
			for id, l := range f.ChoiceLabels {
				if id != "" && strings.TrimSuffix(l, " (offline)") == v {
					hit = append(hit, id)
				}
			}
			switch len(hit) {
			case 1:
				v = hit[0]
			case 0:
			default:
				return errs.Invalidf(r.Name, "More than one node has that name. Use its id.")
			}
		}
		vals[r.Name] = v
	}
	return nil
}

// refusedText is a provider's refusal of our address as the banner says it:
// the node fix only while a node could carry the calls, and never for an
// org (nodes are the server's to show).
func (o *Orchestrator) refusedText(ctx context.Context, org *string, cr connectors.CallerRefused) string {
	s := cr.Provider + " does not take calls from this address. "
	anyIP := "turn on \"Allow API access from any IP\" in " + cr.Provider + "."
	if org == nil && len(o.throughPicks(ctx, "")) > 0 {
		return s + "Send calls through a node with a fixed address, or " + anyIP
	}
	return s + strings.ToUpper(anyIP[:1]) + anyIP[1:]
}

// named is err's text for an admin: where a node's refusal sits, its
// message names the node (Error alone is neutral, for orgs).
func named(err error) string {
	msg := err.Error()
	if te := new(ThroughError); errors.As(err, &te) {
		msg = strings.ReplaceAll(msg, te.Error(), te.Msg)
	}
	return msg
}

// whyNotOffered is the reason a node the form does not offer cannot take
// calls, for a server admin who named it (the config file and the API send
// names): not "Not available here". nil: the node is offered.
func (o *Orchestrator) whyNotOffered(ctx context.Context, org *string, raw, offered []connectors.Field, vals map[string]string) error {
	if org != nil {
		return nil // an org is told only that it is not available
	}
	for _, r := range raw {
		v := strings.TrimSpace(vals[r.Name])
		if r.Options == "" || v == "" {
			continue
		}
		var f connectors.Field
		if i := slices.IndexFunc(offered, func(f connectors.Field) bool { return f.Name == r.Name }); i >= 0 {
			f = offered[i]
		}
		if slices.Contains(f.Choices, v) {
			continue
		}
		ns, err := o.store.Nodes.List(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(ns, func(n store.Node) bool { return n.ID == v || n.Name == v })
		if i < 0 {
			return errs.Invalidf(r.Name, "No node is called %s.", v)
		}
		n := ns[i]
		if slices.Contains(f.Choices, n.ID) {
			continue // offered by its name: settleNodes takes it
		}
		switch {
		case n.Role != node.Worker:
			return errs.Invalidf(r.Name, "%s is this server: leave the node empty.", n.Name)
		case n.Status != node.StatusOnline:
			return errs.Invalidf(r.Name, "%s is offline.", n.Name)
		case o.ownV4(n.ID) == "":
			return errs.Invalidf(r.Name, "%s has no public address of its own (a typed address does not count).", n.Name)
		}
		return errs.Invalidf(r.Name, "%s cannot carry calls: its agent is too old.", n.Name)
	}
	return nil
}
