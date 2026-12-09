package store

import (
	"context"
	"time"
)

// PasswordReset is a row of password_resets. Hash is the SHA-256 of the
// token, which only the mail holds.
type PasswordReset struct {
	ID        string     `db:"id"`
	UserID    string     `db:"user_id"`
	Hash      string     `db:"hash"`
	CreatedAt time.Time  `db:"created_at"`
	ExpiresAt time.Time  `db:"expires_at"`
	UsedAt    *time.Time `db:"used_at"`
}

type PasswordResetStore interface {
	Create(ctx context.Context, r PasswordReset) error
	// GetByHash reads a token that is unspent and unexpired at now; any
	// other is ErrNotFound.
	GetByHash(ctx context.Context, hash string, now time.Time) (PasswordReset, error)
	// Spend stamps used_at on an unused, unexpired token and reports
	// ErrNotFound when there is none, so a token works exactly once.
	Spend(ctx context.Context, hash string, now time.Time) error
	// SpendAllFor ends every open token of a user.
	SpendAllFor(ctx context.Context, userID string, now time.Time) error
	// DeleteDeadBefore drops tokens that expired or were spent before t.
	DeleteDeadBefore(ctx context.Context, t time.Time) error
}

var passwordResetsT = newTable[PasswordReset]("password_resets", nil)

type passwordResets struct{ crud[PasswordReset] }

func (s passwordResets) GetByHash(ctx context.Context, hash string, now time.Time) (PasswordReset, error) {
	return s.one(ctx, "hash = ? AND used_at IS NULL AND expires_at > ?", hash, now)
}

func (s passwordResets) Spend(ctx context.Context, hash string, now time.Time) error {
	res, err := s.q.ExecContext(ctx,
		"UPDATE password_resets SET used_at = ? WHERE hash = ? AND used_at IS NULL AND expires_at > ?", now, hash, now)
	return affected(res, err)
}

func (s passwordResets) SpendAllFor(ctx context.Context, userID string, now time.Time) error {
	_, err := s.q.ExecContext(ctx, "UPDATE password_resets SET used_at = ? WHERE user_id = ? AND used_at IS NULL", now, userID)
	return mapErr(err)
}

func (s passwordResets) DeleteDeadBefore(ctx context.Context, t time.Time) error {
	_, err := s.q.ExecContext(ctx, "DELETE FROM password_resets WHERE expires_at < ? OR used_at < ?", t, t)
	return mapErr(err)
}
