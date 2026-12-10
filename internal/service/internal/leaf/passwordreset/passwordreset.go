// Package passwordreset owns password_resets: the single use, short lived
// links mailed to an account so its owner can set a new password. Only a hash
// of a token is stored.
package passwordreset

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Leaf struct{ rows store.PasswordResetStore }

func New(rows store.PasswordResetStore) *Leaf { return &Leaf{rows} }

// Hash is what is stored for a token.
func Hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Mint stores a new token for a user, good for ttl, and returns the token,
// which exists nowhere else.
func (l *Leaf) Mint(ctx context.Context, userID string, ttl time.Duration) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b)
	now := time.Now().UTC()
	return token, l.rows.Create(ctx, store.PasswordReset{
		ID: uuid.NewString(), UserID: userID, Hash: Hash(token), CreatedAt: now, ExpiresAt: now.Add(ttl),
	})
}

// Live is the row of a token that could still be spent: unused and
// unexpired. Anything else is ErrNotFound, one answer for every miss. It
// spends nothing.
func (l *Leaf) Live(ctx context.Context, token string) (store.PasswordReset, error) {
	r, err := l.rows.GetByHash(ctx, Hash(token))
	if err != nil {
		return store.PasswordReset{}, err
	}
	if r.UsedAt != nil || !time.Now().UTC().Before(r.ExpiresAt) {
		return store.PasswordReset{}, errs.ErrNotFound
	}
	return r, nil
}

// Spend uses the token up, so it works exactly once: the store flips it in
// one conditional update. An unknown, expired or used token is ErrNotFound.
func (l *Leaf) Spend(ctx context.Context, token string) error {
	return l.rows.Spend(ctx, Hash(token), time.Now().UTC())
}

// PruneBefore drops tokens that expired or were spent before t.
func (l *Leaf) PruneBefore(ctx context.Context, t time.Time) error {
	return l.rows.DeleteDeadBefore(ctx, t)
}

// EndAllFor ends every open token of a user.
func (l *Leaf) EndAllFor(ctx context.Context, userID string) error {
	return l.rows.SpendAllFor(ctx, userID, time.Now().UTC())
}
