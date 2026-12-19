package service

import (
	"crypto/subtle"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/panelmaint"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// PanelIngressMiddleware runs after the registry front. It keeps the panel
// closed if a proxy still has an older config, or a request reaches the
// panel socket directly. Only the private panel route inserts the token.
func (o *Orchestrator) PanelIngressMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			r := c.Request()
			tokens := r.Header.Values(domain.PanelIngressHeader)
			r.Header.Del(domain.PanelIngressHeader)
			if panelmaint.Local(r.Context()) {
				return next(c)
			}
			on, err := o.panelTailnetOnly(r.Context())
			if err != nil {
				return c.NoContent(http.StatusNotFound)
			}
			valid := len(tokens) == 1 && o.panelIngressToken != "" &&
				subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(o.panelIngressToken)) == 1
			if on && !valid || !on && len(tokens) != 0 {
				return c.NoContent(http.StatusNotFound)
			}
			return next(c)
		}
	}
}
