package admin

import (
	"context"
	"fmt"

	comp "github.com/FyrmForge/stackr/internal/ui/components"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
)

// rootMoveConfirm is the question a changed root_domain asks before the
// save renames hosts, nil when the save moves none (or the old root has no
// instance row to count). vals is the posted knobs.
func (h *handler) rootMoveConfirm(ctx context.Context, action string, vals map[string]string) *comp.ConfirmView {
	next, ok := vals["root_domain"]
	if !ok {
		return nil
	}
	m := h.orch.RootMoveOf(ctx, next)
	if m == nil {
		return nil
	}
	to := m.To
	if to == "" {
		to = "no root domain"
	}
	cv := &comp.ConfirmView{
		Button: "Move root domain", Title: "Move the root domain to " + to + "?",
		Warning: fmt.Sprintf("Renames %d domains and %d app hosts under %s, and issues %d certificates. Each old host redirects to its new one.", m.Impact.Resources, m.Impact.Hosts, m.Old, m.Impact.Certs),
		Action:  action, Target: "#admin-domains", Vals: `{"confirm_root":"1"}`, Open: true,
	}
	if len(m.Moves) > 0 {
		more := max(len(m.Moves)-8, 0)
		cv.Body = ui.HostMoves(m.Moves[:len(m.Moves)-more], more)
	}
	return cv
}
