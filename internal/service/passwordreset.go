package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"
	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// resetTTL is how long a reset link works.
const resetTTL = time.Hour

func (o *Orchestrator) auditReset(ctx context.Context, addr, detail string, meta RequestMeta) error {
	addr = strings.ToValidUTF8(clipBytes(strings.ToLower(strings.TrimSpace(addr)), 254), "")
	return o.store.Tx(ctx, func(tx store.Tx) error {
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.PasswordResetAsk, TargetKind: "email", TargetID: addr,
			Detail: detail, IP: meta.IP, UserAgent: meta.agent(),
		})
	})
}

// PasswordResetLimited records a reset request the rate limit held back.
// Nothing is sent, and it does not check that mail is on.
func (o *Orchestrator) PasswordResetLimited(ctx context.Context, addr string, meta RequestMeta) error {
	return o.auditReset(ctx, addr, "limited", meta)
}

// RequestPasswordReset mails a reset link to the account behind addr. It
// answers nil for an address with no active account, so the form cannot
// tell which exist. ErrNotFound while account mail is off.
func (o *Orchestrator) RequestPasswordReset(ctx context.Context, addr string, meta RequestMeta) error {
	if !o.MailOn(ctx) {
		return errs.ErrNotFound
	}
	if err := o.auditReset(ctx, addr, "", meta); err != nil {
		return err
	}
	// The lookup, mint and send all run after the answer, for a known
	// address or not, so the response takes the same time either way.
	o.mailDetach(ctx, func(bg context.Context) {
		if o.cfg.MailDone != nil {
			defer o.cfg.MailDone()
		}
		if err := o.mintAndMailReset(bg, addr); err != nil {
			slog.Warn("password reset: not sent", "err", err)
		}
	})
	return nil
}

func (o *Orchestrator) mintAndMailReset(ctx context.Context, addr string) error {
	u, err := o.store.Users.GetByEmail(ctx, strings.ToLower(strings.TrimSpace(addr)))
	if err != nil || !u.Active {
		return nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	token := hex.EncodeToString(b)
	now := time.Now().UTC()
	if err := o.store.PasswordResets.Create(ctx, store.PasswordReset{
		ID: uuid.NewString(), UserID: u.ID, Hash: user.HashToken(token), CreatedAt: now, ExpiresAt: now.Add(resetTTL),
	}); err != nil {
		return err
	}
	if conn, ok := o.openMail(ctx); ok {
		return o.deliver(ctx, conn, email.Addr(u.Name, u.Email), o.resetMail(ctx, token))
	}
	return nil
}

// CheckPasswordReset says a reset link is still good, and spends nothing.
// ErrNotFound for an unknown, used or expired link, or while mail is off.
func (o *Orchestrator) CheckPasswordReset(ctx context.Context, token string) error {
	if !o.MailOn(ctx) {
		return errs.ErrNotFound
	}
	_, err := o.store.PasswordResets.GetByHash(ctx, user.HashToken(token), time.Now().UTC())
	return err
}

// ResetPassword spends a reset link and sets the password it was mailed
// for. Like any password set it ends every session and API key of the
// user, and it ends their other open reset links. ErrNotFound for an
// unknown, used or expired link; a weak password is a refusal on the field
// and spends nothing.
func (o *Orchestrator) ResetPassword(ctx context.Context, token, next string, meta RequestMeta) error {
	if !o.MailOn(ctx) {
		return errs.ErrNotFound
	}
	h := user.HashToken(token)
	// A dead link or a disabled account is refused before the slow hash.
	r, err := o.store.PasswordResets.GetByHash(ctx, h, time.Now().UTC())
	if err != nil {
		return err
	}
	if cu, err := o.store.Users.Get(ctx, r.UserID); err != nil || !cu.Active {
		return errs.ErrNotFound
	}
	hash, err := user.HashPassword(next)
	if err != nil {
		return err
	}
	var u store.User
	var now time.Time
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		now = time.Now().UTC()
		r, err := tx.PasswordResets.GetByHash(ctx, h, now)
		if err != nil {
			return err
		}
		if cu, err := tx.Users.Get(ctx, r.UserID); err != nil || !cu.Active {
			return errs.ErrNotFound
		}
		if err := tx.PasswordResets.Spend(ctx, h, now); err != nil {
			return err
		}
		if err := tx.PasswordResets.SpendAllFor(ctx, r.UserID, now); err != nil {
			return err
		}
		if err := user.New(tx.Users, tx.Sessions, tx.APIKeys).SetHash(ctx, r.UserID, hash); err != nil {
			return err
		}
		if u, err = tx.Users.Get(ctx, r.UserID); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.PasswordReset, ActorID: u.ID, TargetKind: "user", TargetID: u.ID,
			IP: meta.IP, UserAgent: meta.agent(),
		})
	})
	if err != nil {
		return err
	}
	o.sendMail(ctx, email.Addr(u.Name, u.Email), o.afterResetMail(ctx, now))
	return nil
}
