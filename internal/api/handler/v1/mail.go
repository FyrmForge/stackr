package v1

import (
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/service"
)

// MailTestIn is where the test email goes.
type MailTestIn struct {
	To string `json:"to"`
}

// Mail is the server's mail connector and whether account mail is on.
func (h *H) Mail() Endpoint {
	return Get(func(c *echo.Context) (service.MailStatus, error) { return h.Orch.MailState(rc(c)) })
}

// TestMail sends a test email now; a refusal from the mail server is a 409
// that says why.
func (h *H) TestMail() Endpoint {
	return Done(func(c *echo.Context, in MailTestIn) error {
		return h.Orch.SendServerTestMail(rc(c), in.To)
	})
}
