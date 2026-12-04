// Package extconn owns the installed connectors: connector_installs, their
// grants and their storage box. The install is the row; running its container
// is the caller's job. A token is shown once, at Create, and stored sealed.
package extconn

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Prefix marks a connector token, so a leaked one is recognisable.
const Prefix = "stkconn_"

// Caps of the storage box.
const (
	MaxValue   = 1 << 20  // bytes in one value
	MaxInstall = 10 << 20 // bytes in one install's box
	MaxKey     = 256      // characters in a key
	// MaxKeys keeps the key list answer (at worst 6 bytes of JSON a character)
	// under the worker forward's answer cap.
	MaxKeys = 5000
)

type Leaf struct {
	installs store.ConnectorInstallStore
	grants   store.ConnectorGrantStore
	kv       store.ConnectorKVStore
}

func New(i store.ConnectorInstallStore, g store.ConnectorGrantStore, kv store.ConnectorKVStore) *Leaf {
	return &Leaf{i, g, kv}
}

// Hash is what is stored beside a token for the lookup.
func Hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Create stores the install under a new id with a new token and returns it,
// token included (also readable later through Get, for the container's env).
func (l *Leaf) Create(ctx context.Context, in store.ConnectorInstall) (store.ConnectorInstall, error) {
	var err error
	if in, err = withNewToken(in); err != nil {
		return in, err
	}
	if in.ID == "" {
		in.ID = uuid.NewString()
	}
	if in.CreatedAt.IsZero() {
		in.CreatedAt = time.Now().UTC()
	}
	return in, l.installs.Create(ctx, in)
}

func withNewToken(in store.ConnectorInstall) (store.ConnectorInstall, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return in, err
	}
	in.Token = Prefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	in.TokenHash = Hash(in.Token)
	return in, nil
}

// NewToken replaces an install's token with a new one and returns the row,
// token included. The old token stops working at once.
func (l *Leaf) NewToken(ctx context.Context, id string) (store.ConnectorInstall, error) {
	cur, err := l.installs.Get(ctx, id)
	if err != nil {
		return cur, err
	}
	if cur, err = withNewToken(cur); err != nil {
		return cur, err
	}
	return cur, l.installs.SetToken(ctx, id, cur.Token, cur.TokenHash)
}

func (l *Leaf) Get(ctx context.Context, id string) (store.ConnectorInstall, error) {
	return l.installs.Get(ctx, id)
}

// ByToken is the install a presented token belongs to. A malformed, unknown
// or wrong token is one answer, ErrNotFound.
func (l *Leaf) ByToken(ctx context.Context, token string) (store.ConnectorInstall, error) {
	if !strings.HasPrefix(token, Prefix) || len(token) > 128 {
		return store.ConnectorInstall{}, errs.ErrNotFound
	}
	h := Hash(token)
	in, err := l.installs.GetByTokenHash(ctx, h)
	if err != nil {
		return store.ConnectorInstall{}, err
	}
	if subtle.ConstantTimeCompare([]byte(in.TokenHash), []byte(h)) != 1 {
		return store.ConnectorInstall{}, errs.ErrNotFound
	}
	return in, nil
}

// ListByOrg are an org's installs; ListServer the server level ones.
func (l *Leaf) ListByOrg(ctx context.Context, orgID string) ([]store.ConnectorInstall, error) {
	return l.installs.ListByOrg(ctx, orgID)
}

func (l *Leaf) ListServer(ctx context.Context) ([]store.ConnectorInstall, error) {
	return l.installs.ListServer(ctx)
}

func (l *Leaf) ListAll(ctx context.Context) ([]store.ConnectorInstall, error) {
	return l.installs.ListAll(ctx)
}

func (l *Leaf) ListByNode(ctx context.Context, nodeID string) ([]store.ConnectorInstall, error) {
	return l.installs.ListByNode(ctx, nodeID)
}

// Update writes what a re-install or a limit change changes: image, digest,
// manifest, label, port, limits and node. The id, level, name, token,
// subnet and creation time stay as stored: only SetSubnet writes the subnet,
// so a copy read earlier never puts an old one back.
func (l *Leaf) Update(ctx context.Context, in store.ConnectorInstall) (store.ConnectorInstall, error) {
	cur, err := l.installs.Get(ctx, in.ID)
	if err != nil {
		return cur, err
	}
	cur.Label, cur.Digest, cur.Manifest = in.Label, in.Digest, in.Manifest
	if in.Image != "" {
		cur.Image = in.Image
	}
	cur.Source = in.Source
	cur.NodeID, cur.Port, cur.MemoryMB, cur.CPULimit = in.NodeID, in.Port, in.MemoryMB, in.CPULimit
	return cur, l.installs.Update(ctx, cur)
}

// SetSubnet writes the install's subnet and nothing else.
func (l *Leaf) SetSubnet(ctx context.Context, id, subnet string) error {
	return l.installs.SetSubnet(ctx, id, subnet)
}

// Delete removes the install; its grants and storage box go with it.
func (l *Leaf) Delete(ctx context.Context, id string) error {
	return l.installs.Delete(ctx, id)
}

// Grants is the permissions approved for an install.
func (l *Leaf) Grants(ctx context.Context, id string) ([]store.ConnectorGrant, error) {
	return l.grants.List(ctx, id)
}

// SetGrants replaces the approved permissions.
func (l *Leaf) SetGrants(ctx context.Context, id string, grants []store.ConnectorGrant) error {
	for i := range grants {
		grants[i].InstallID = id
	}
	return l.grants.Set(ctx, id, grants)
}

// HasGrant says whether the install was approved for a permission.
func (l *Leaf) HasGrant(ctx context.Context, id, permission string) (bool, error) {
	gs, err := l.grants.List(ctx, id)
	if err != nil {
		return false, err
	}
	for _, g := range gs {
		if g.Permission == permission {
			return true, nil
		}
	}
	return false, nil
}

func checkKey(key string) error {
	if strings.ContainsRune(key, 0) { // the prefix match of a list stops at a NUL
		return errs.Invalidf("key", "A key cannot hold a NUL character.")
	}
	if key == "" {
		return errs.Invalidf("key", "A key cannot be empty.")
	}
	if utf8.RuneCountInString(key) > MaxKey {
		return errs.Invalidf("key", "A key is at most %d characters.", MaxKey)
	}
	return nil
}

// KVGet is ErrNotFound for a key that is not there.
func (l *Leaf) KVGet(ctx context.Context, id, key string) ([]byte, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	r, err := l.kv.Get(ctx, id, key)
	return r.Value, err
}

// KVPut stores a value, refusing one over MaxValue or one that takes the
// install's box over MaxInstall.
func (l *Leaf) KVPut(ctx context.Context, id, key string, value []byte) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if len(value) > MaxValue {
		return errs.TooLarge{Msg: "A value is at most 1 MB."}
	}
	err := l.kv.PutWithin(ctx, id, key, value, MaxInstall, MaxKeys)
	switch {
	case errors.Is(err, store.ErrBoxFull):
		return errs.TooLarge{Msg: "The storage box is full (10 MB, keys count too)."}
	case errors.Is(err, store.ErrTooManyKeys):
		return errs.TooLarge{Msg: "The storage box has too many keys (5000)."}
	}
	return err
}

func (l *Leaf) KVDelete(ctx context.Context, id, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	return l.kv.Delete(ctx, id, key)
}

// KVList is the keys that start with prefix, by key.
func (l *Leaf) KVList(ctx context.Context, id, prefix string) ([]string, error) {
	if strings.ContainsRune(prefix, 0) {
		return nil, errs.Invalidf("prefix", "A prefix cannot hold a NUL character.")
	}
	rows, err := l.kv.List(ctx, id, prefix)
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, r.Key)
	}
	return keys, err
}
