package domain

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The tile ingress is one value per host, though it is stored on each row:
// DNS records are per host. A row that names none takes the host's value, and
// a row saved with a new value writes it to the other rows of the host.

// HostIngresses is the tile ingress of each host in ds: the value of the row
// with the lowest id among those that name one, so rows that still differ
// (old data) answer the same way everywhere. A host naming none is absent.
func HostIngresses(ds []store.Domain) map[string]string {
	out, from := map[string]string{}, map[string]string{}
	for _, d := range ds {
		if d.TileIngress == "" {
			continue
		}
		if id, ok := from[d.Host]; !ok || d.ID < id {
			out[d.Host], from[d.Host] = d.TileIngress, d.ID
		}
	}
	return out
}

// siblings are the other rows of d's host in d's org.
func (l *Leaf) siblings(ctx context.Context, d store.Domain) ([]store.Domain, error) {
	all, err := l.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	var org string
	if l.orgOf != nil {
		if org, err = l.orgOf(ctx, d.TileID); err != nil {
			return nil, err
		}
	}
	var out []store.Domain
	for _, o := range all {
		if o.ID == d.ID || o.Host != d.Host {
			continue
		}
		if l.orgOf != nil {
			oo, err := l.orgOf(ctx, o.TileID)
			if err != nil || oo != org {
				continue
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// JoinHost is d once it joins its host: a row that names no ingress takes the
// one the host already has (sibs: the other rows of the host in d's org).
// The write and the guard's simulation both come here.
func JoinHost(d store.Domain, sibs []store.Domain) store.Domain {
	if d.TileIngress != "" {
		return d
	}
	same := make([]store.Domain, len(sibs)) // a copy: the caller's rows stay as they are
	for i, o := range sibs {
		o.Host = d.Host // rows of one host, whatever the case they were stored in
		same[i] = o
	}
	d.TileIngress = HostIngresses(same)[d.Host]
	return d
}

// AlignHost is sibs once d's tile ingress is written to them.
func AlignHost(d store.Domain, sibs []store.Domain) []store.Domain {
	out := make([]store.Domain, len(sibs))
	for i, o := range sibs {
		o.TileIngress = d.TileIngress
		out[i] = o
	}
	return out
}

// joinHost gives a row that names no ingress the one its host already has.
func (l *Leaf) joinHost(ctx context.Context, d *store.Domain) error {
	if d.TileIngress != "" {
		return nil
	}
	sibs, err := l.siblings(ctx, *d)
	if err != nil {
		return err
	}
	*d = JoinHost(*d, sibs)
	return nil
}

// alignHost writes d's tile ingress to the other rows of its host.
func (l *Leaf) alignHost(ctx context.Context, d store.Domain) error {
	sibs, err := l.siblings(ctx, d)
	if err != nil {
		return err
	}
	for i, o := range AlignHost(d, sibs) {
		if sibs[i].TileIngress == o.TileIngress {
			continue
		}
		if err := l.domains.Update(ctx, o); err != nil {
			return err
		}
	}
	return nil
}
