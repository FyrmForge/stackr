package promote

import "slices"

// OtherBlockers are the plan's blockers that are not a filled env's move: what
// still blocks a promote once the caller has agreed to the moves.
func (p *Plan) OtherBlockers() []string {
	var out []string
	for _, b := range p.Blockers {
		if !slices.Contains(p.MoveBlockers, b) {
			out = append(out, b)
		}
	}
	return out
}
