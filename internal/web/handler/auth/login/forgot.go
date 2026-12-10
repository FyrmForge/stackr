package login

import (
	"errors"
	"net/http"
	"strings"
	"time"

	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/FyrmForge/hamr/pkg/validate"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// Forgot password asks per window. Every ask counts, known email or not,
// so the limit says nothing about which emails have an account; the per
// email cap keeps anyone from mail-bombing an inbox.
const (
	resetWindow     = time.Hour
	resetsPerAddr   = 10
	resetsPerEmail  = 3
	resetNeutralMsg = "If that email has an account, we sent a link. It works once, for 1 hour."
)

// ForgotForm is the forgot password form.
type ForgotForm struct {
	Email string `form:"email"`
	Sent  bool   `form:"-"`
}

// newForgotRules is the forgot password form's shape check.
func newForgotRules() validate.Form {
	return validate.NewForm(
		validate.WithOOBRenderer(components.OOBValidator),
		validate.WithTrim(true),
		validate.Field("email",
			validate.WithMsg(validate.Required, "Enter your email."),
			validate.WithMsg(validate.Email, "Enter an email like name@example.com.")),
	)
}

// mailOff is the 404 of both pages while the panel cannot send mail.
func (h *handler) mailOff(c *echo.Context) error {
	if h.orch.MailOn(c.Request().Context()) {
		return nil
	}
	return echo.NewHTTPError(http.StatusNotFound, "not found")
}

// ForgotLimit guards POST /login/forgot: past a limit the neutral answer
// comes back and nothing is sent, so the limit says nothing about which
// emails have an account. A blank email is the form's to refuse, not the
// limit's.
func (h *handler) ForgotLimit() echo.MiddlewareFunc {
	t := &tries{m: map[string]window{}, win: resetWindow}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if err := h.mailOff(c); err != nil {
				return err
			}
			addr := strings.TrimSpace(c.FormValue("email"))
			keys := []struct {
				key   string
				limit int
			}{{"addr:" + bucket(c.RealIP()), resetsPerAddr}}
			if addr != "" {
				keys = append(keys, struct {
					key   string
					limit int
				}{"email:" + strings.ToLower(addr), resetsPerEmail})
			}
			for _, k := range keys {
				if ok, _ := t.take(k.key, k.limit); ok {
					continue
				}
				if t.first(k.key) {
					if err := h.orch.PasswordResetLimited(c.Request().Context(), addr, meta(c)); err != nil {
						return middleware.HTTPError(err)
					}
				}
				return respond.HTML(c, http.StatusOK, forgotForm(ForgotForm{Sent: true}, nil))
			}
			return next(c)
		}
	}
}

// GET /login/forgot
func (h *handler) ForgotPage(c *echo.Context) error {
	if err := h.mailOff(c); err != nil {
		return err
	}
	return render.Page(c, http.StatusOK, "Reset password", forgotPage(ForgotForm{}, nil))
}

// POST /login/forgot
func (h *handler) ForgotSubmit(c *echo.Context) error {
	var f ForgotForm
	if err := c.Bind(&f); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid form data")
	}
	if errs := h.ForgotRules.Validate(c); errs != nil {
		return respond.HTML(c, http.StatusUnprocessableEntity, forgotForm(f, errs))
	}
	if err := h.orch.RequestPasswordReset(c.Request().Context(), f.Email, meta(c)); err != nil {
		return middleware.HTTPError(err)
	}
	// On purpose not a redirect: every outcome renders this same page in place.
	f.Sent = true
	return respond.HTML(c, http.StatusOK, forgotForm(f, nil))
}

// GET /login/reset/:token shows the form and spends nothing.
func (h *handler) ResetPage(c *echo.Context) error {
	if err := h.mailOff(c); err != nil {
		return err
	}
	token := c.Param("token")
	err := h.orch.CheckPasswordReset(c.Request().Context(), token)
	if errors.Is(err, errs.ErrNotFound) {
		return render.Page(c, http.StatusNotFound, "Reset password", resetPage(token, true, nil))
	}
	if err != nil {
		return middleware.HTTPError(err)
	}
	return render.Page(c, http.StatusOK, "Reset password", resetPage(token, false, nil))
}

// POST /login/reset/:token (password, confirm_password)
func (h *handler) ResetSubmit(c *echo.Context) error {
	if err := h.mailOff(c); err != nil {
		return err
	}
	token := c.Param("token")
	if c.FormValue("confirm_password") != c.FormValue("password") {
		return respond.HTML(c, http.StatusUnprocessableEntity, resetForm(token, map[string]string{"confirm_password": "The two passwords do not match."}))
	}
	err := h.orch.ResetPassword(c.Request().Context(), token, c.FormValue("password"), meta(c))
	if bad, ok := errs.IsInvalid(err); ok && bad.Field != "" {
		return respond.HTML(c, http.StatusUnprocessableEntity, resetForm(token, map[string]string{bad.Field: bad.Msg}))
	}
	if errors.Is(err, errs.ErrNotFound) {
		return respond.HTML(c, http.StatusUnprocessableEntity, resetGone())
	}
	if err != nil {
		return middleware.HTTPError(err)
	}
	hamrmw.SetFlash(c, "Password changed. Log in with your new password.", hamrmw.FlashSuccess)
	return respond.Redirect(c, "/login")
}
