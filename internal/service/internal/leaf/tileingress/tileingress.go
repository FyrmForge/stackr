// Package tileingress is the rule that says which ingress an address uses.
// It owns the rule only: the offered ingresses come in as arguments.
package tileingress

import (
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// Direct is the ingress every address can use: visitors reach the node.
const Direct = "direct"

// TooDeep is the reason a deep name stays direct.
const TooDeep = "Name is too deep for the certificate."

// Zone is the managed domain an address sits under: its name and its default
// ingress ("" = direct).
type Zone struct{ Name, Default string }

// Tier is the default ingress of the tier an address's env is in, or of
// the org's PR envs. Source is SrcTier or SrcPR, Label names it for the
// reason ("tier prod", "PR default"); Default "" = none set.
type Tier struct{ Source, Label, Default string }

// Where a pick came from.
const (
	SrcHost    = "host"    // the address's own pick
	SrcTier    = "tier"    // its tier's default
	SrcPR      = "pr"      // the org's PR default
	SrcZone    = "zone"    // its managed domain's default
	SrcDefault = "default" // nothing set: direct
)

// Picked is the ingress that applies, why when it is not the address's own
// choice, and where it came from.
type Picked struct{ Name, Why, Source string }

// depth is the labels host has below the zone: the zone itself is 0.
func depth(host, zone string) int {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	z := strings.TrimSuffix(strings.ToLower(zone), ".")
	rest := strings.TrimSuffix(h, z)
	rest = strings.TrimSuffix(rest, ".")
	if rest == "" {
		return 0
	}
	return strings.Count(rest, ".") + 1
}

func find(offered []connectors.Ingress, name string) (connectors.Ingress, bool) {
	for _, o := range offered {
		if o.Name == name {
			return o, true
		}
	}
	return connectors.Ingress{}, false
}

func tooDeep(o connectors.Ingress, host string, z Zone) bool {
	return o.MaxDepth > 0 && depth(host, z.Name) > o.MaxDepth
}

// Pick is the ingress host uses: the one it names when the name is not too
// deep for it, else its tier's (or the PR) default, else the zone's default
// (each when the name is not too deep for it), else direct.
func Pick(explicit, host string, z Zone, t Tier, offered []connectors.Ingress) Picked {
	if explicit != "" {
		if o, ok := find(offered, explicit); ok && tooDeep(o, host, z) {
			return Picked{Name: Direct, Why: TooDeep, Source: SrcHost} // a rename can leave a host too deep
		}
		return Picked{Name: explicit, Source: SrcHost}
	}
	if t.Default != "" {
		return fromDefault(t.Default, "From "+t.Label+".", t.Source, host, z, offered)
	}
	return fromDefault(z.Default, "From "+z.Name+".", SrcZone, host, z, offered)
}

// fromDefault is the pick of a default: direct when it is none, direct, not
// offered or too deep.
func fromDefault(def, why, src, host string, z Zone, offered []connectors.Ingress) Picked {
	if def == "" {
		return Picked{Name: Direct, Source: SrcDefault}
	}
	if def == Direct {
		return Picked{Name: Direct, Source: src}
	}
	o, ok := find(offered, def)
	if !ok {
		return Picked{Name: Direct, Source: src}
	}
	if tooDeep(o, host, z) {
		return Picked{Name: Direct, Why: TooDeep, Source: src}
	}
	return Picked{Name: def, Why: why, Source: src}
}

// Check refuses a name that is not on offer, and an explicit ingress the
// name is too deep for.
func Check(explicit, host string, z Zone, offered []connectors.Ingress) error {
	if explicit == "" || explicit == Direct {
		return nil
	}
	o, ok := find(offered, explicit)
	if !ok {
		names := []string{Direct}
		for _, o := range offered {
			names = append(names, o.Name)
		}
		return errs.Invalidf("tile_ingress", "Unknown tile ingress %q. Choose one of: %s.", explicit, strings.Join(names, ", "))
	}
	if tooDeep(o, host, z) {
		return errs.Invalidf("tile_ingress", "%s", TooDeep)
	}
	return nil
}
