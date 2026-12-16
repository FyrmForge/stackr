package store

import (
	"context"
	"time"
)

// Node is a row of nodes: a machine stackr runs envs on. Tags is a JSON
// array of capabilities; RangeCIDR is the node's /16 of the cluster supernet.
type Node struct {
	ID          string `db:"id" json:"id"`
	Name        string `db:"name" json:"name"`
	Slug        string `db:"slug" json:"slug"`
	Role        string `db:"role" json:"role"` // controller | worker
	Tags        string `db:"tags" json:"tags"`
	RangeCIDR   string `db:"range_cidr" json:"range"`
	WGPublicKey string `db:"wg_public_key" json:"wg_public_key"`
	WGAddress   string `db:"wg_address" json:"wg_address"`
	Status      string `db:"status" json:"status"`
	PublicIP    string `db:"public_ip" json:"public_ip"` // records point here; "" = the detected address
	Address     string `db:"address" json:"-"`           // unused: the column stays
	// FoundIP is the public IPv4 the address watch found for a node behind a
	// router; read only while PublicIP is empty. Update never writes the
	// two: a row read earlier would undo what the watch saved since.
	FoundIP string     `db:"found_ip" upd:"no" json:"found_ip"`
	FoundAt *time.Time `db:"found_at" upd:"no" json:"found_at"`
	// AddressOff: stackr does not follow this node's address (nodes that
	// existed at the upgrade, until an admin picks Automatic). Only
	// SetAddressOff writes it after the row is made.
	AddressOff bool      `db:"address_off" upd:"no" json:"address_off"`
	CreatedAt  time.Time `db:"created_at" json:"created_at"`
}

type NodeStore interface {
	Create(ctx context.Context, n Node) error
	Get(ctx context.Context, id string) (Node, error)
	GetBySlug(ctx context.Context, slug string) (Node, error)
	// GetByRole is the first node of a role; the controller is the only one
	// of its role (a unique index).
	GetByRole(ctx context.Context, role string) (Node, error)
	List(ctx context.Context) ([]Node, error)
	Update(ctx context.Context, n Node) error
	Delete(ctx context.Context, id string) error
	// SetFound writes only the found address, so a stale row never undoes it.
	SetFound(ctx context.Context, id, ip string, at time.Time) error
	// ClearFound forgets the found address.
	ClearFound(ctx context.Context, id string) error
	// SetAddressOff sets the flag; switching it on also forgets the found
	// address, in the same statement.
	SetAddressOff(ctx context.Context, id string, off bool) error
}

var nodesT = newTable[Node]("nodes", nil)

type nodes struct{ crud[Node] }

func (s nodes) GetBySlug(ctx context.Context, slug string) (Node, error) {
	return s.one(ctx, "slug = ?", slug)
}

func (s nodes) GetByRole(ctx context.Context, role string) (Node, error) {
	return s.one(ctx, "role = ? LIMIT 1", role)
}

func (s nodes) List(ctx context.Context) ([]Node, error) { return s.many(ctx, "1 = 1") }

func (s nodes) SetFound(ctx context.Context, id, ip string, at time.Time) error {
	res, err := s.q.ExecContext(ctx, "UPDATE nodes SET found_ip = ?, found_at = ? WHERE id = ?", ip, at, id)
	return affected(res, err)
}

func (s nodes) ClearFound(ctx context.Context, id string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE nodes SET found_ip = '', found_at = NULL WHERE id = ?", id)
	return affected(res, err)
}

func (s nodes) SetAddressOff(ctx context.Context, id string, off bool) error {
	q := "UPDATE nodes SET address_off = ? WHERE id = ?"
	if off {
		q = "UPDATE nodes SET address_off = ?, found_ip = '', found_at = NULL WHERE id = ?"
	}
	res, err := s.q.ExecContext(ctx, q, off, id)
	return affected(res, err)
}
