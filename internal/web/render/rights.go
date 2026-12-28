package render

import (
	"context"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

// HoldRights is for a stream that draws with rights it read when it opened:
// once one of verbs the viewer had then is gone, the stream ends and the
// browser connects again with what it has now. Call it before the stream
// starts.
func HoldRights(c *echo.Context, verbs ...authz.Verb) {
	p, s := middleware.Principal(c), middleware.ScopeOf(c)
	if p == nil || s.Org == nil {
		return
	}
	r := authz.Resource{OrgID: s.Org.ID}
	var held []authz.Verb
	for _, v := range verbs {
		if authz.Can(p.Access, v, r) == nil {
			held = append(held, v)
		}
	}
	stream.Also(c, func(_ context.Context, who any) error {
		for _, v := range held {
			if authz.Can(who.(*service.Principal).Access, v, r) != nil {
				return stream.ErrRevoked
			}
		}
		return nil
	})
}
