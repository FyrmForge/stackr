package login

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/logging"
	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service/errs"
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
	Email string
	Sent  bool
}

// ResetForm is the new password form; Token is the link's.
type ResetForm struct{ Token string }

// mailOff is the 404 of both pages while the panel cannot send mail.
func (h *handler) mailOff(c *echo.Context) error {
	if h.orch.MailOn(c.Request().Context()) {
		return nil
	}
	return echo.NewHTTPError(http.StatusNotFound, "not found")
}

// held refuses a reset while an upgrade is on trial: a rollback would undo it.
func (h *handler) held() error {
	if h.orch.UpgradeHeld() {
		return echo.NewHTTPError(http.StatusServiceUnavailable, middleware.UpgradeHeldMsg)
	}
	return nil
}

// GET /login/forgot
func (h *handler) ForgotPage(c *echo.Context) error {
	if err := h.mailOff(c); err != nil {
		return err
	}
	return render.Page(c, http.StatusOK, "Reset password", forgotPage(ForgotForm{}, ""))
}

// POST /login/forgot
func (h *handler) ForgotSubmit(c *echo.Context) error {
	if err := h.held(); err != nil {
		return err
	}
	if err := h.mailOff(c); err != nil {
		return err
	}
	ctx := c.Request().Context()
	f := ForgotForm{Email: strings.TrimSpace(c.FormValue("email"))}
	if f.Email == "" || !strings.Contains(f.Email, "@") {
		return respond.HTML(c, http.StatusUnprocessableEntity, forgotForm(f, "Enter an email like name@example.com."))
	}
	key := strings.ToLower(f.Email)
	var err error
	addrKey, emailKey := "addr:"+bucket(c.RealIP()), "email:"+key
	if ok, _ := h.resets.take(addrKey, resetsPerAddr); !ok {
		if h.resets.first(addrKey) {
			err = h.orch.PasswordResetLimited(ctx, f.Email, meta(c))
		}
	} else if ok, _ := h.resets.take(emailKey, resetsPerEmail); !ok {
		if h.resets.first(emailKey) {
			err = h.orch.PasswordResetLimited(ctx, f.Email, meta(c))
		}
	} else {
		err = h.orch.RequestPasswordReset(ctx, f.Email, meta(c))
	}
	if errors.Is(err, errs.ErrNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "not found")
	}
	if err != nil {
		logging.FromContext(ctx).Error("password reset ask failed", "error", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "reset error")
	}
	f.Sent = true
	return respond.HTML(c, http.StatusOK, forgotForm(f, ""))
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
	if err := h.held(); err != nil {
		return err
	}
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
