package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// Every road that can open a private address, one table: refused with the
// address named and nothing written, refused again for a wrong code, done
// with the right one, and, for the roads that cover a whole tier, refused
// again with the longer list when the set grew after the code was handed out.
func TestGuardRoads(t *testing.T) {
	t.Parallel()
	const host = "www.acme.dev"
	type road struct {
		name  string
		grows bool // covers every host of the tier, so another host can join the set
		open  bool // the change makes the host public (else private)
		do    func(r cutRig, domainID, confirm string) error
	}
	ctx := context.Background()
	roads := []road{
		{"tier ingress", true, true, func(r cutRig, _, c string) error {
			_, err := r.env.Orch.SetTierIngress(ctx, r.org, "prod", "direct", c)
			return err
		}},
		{"tier defaults", true, true, func(r cutRig, _, c string) error {
			_, err := r.env.Orch.SetTierDefaults(ctx, nil, r.org, "prod", "direct", "", c)
			return err
		}},
		{"tier patch", true, true, func(r cutRig, _, c string) error {
			_, _, err := r.env.Orch.PatchTier(ctx, nil, r.org, "prod", service.TierEdit{TileIngress: strp("direct"), Confirm: c})
			return err
		}},
		{"tier delete", true, true, func(r cutRig, _, c string) error {
			_, err := r.env.Orch.DeleteTierMove(ctx, nil, r.org, "prod", c)
			return err
		}},
		{"env rename", true, true, func(r cutRig, _, c string) error {
			_, _, _, err := r.env.Orch.RenameEnvMove(ctx, nil, r.prod.Env, "qa", c)
			return err
		}},
		{"row names an ingress", false, true, func(r cutRig, _, c string) error {
			_, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: host, Path: "/api", TileIngress: "direct", Confirm: c})
			return err
		}},
		{"row edited", false, true, func(r cutRig, id, c string) error {
			_, err := r.env.Orch.SetDomainTileIngress(ctx, id, "direct", c)
			return err
		}},
	}
	for _, rd := range roads {
		t.Run(rd.name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t)
			d, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: host})
			must(t, err)
			_, err = r.env.Orch.SetTierIngress(ctx, r.org, "prod", "tailscale", flipCode(&r, "prod", "tailscale"))
			must(t, err)
			if !r.want(t, host).Private {
				t.Fatal("setup: the host is not private")
			}
			asked := func(c string) *service.ConfirmNeeded {
				t.Helper()
				err := rd.do(r, d.ID, c)
				var cn *service.ConfirmNeeded
				if !errors.As(err, &cn) {
					t.Fatalf("confirm %q: err = %v, want the list", c, err)
				}
				if !r.want(t, host).Private {
					t.Fatalf("confirm %q: a refused change opened %s", c, host)
				}
				return cn
			}
			cn := asked("")
			if len(cn.Flips) == 0 || cn.Flips[0].Host != host || cn.Flips[0].ToPrivate == rd.open {
				t.Fatalf("flips = %+v, want %s named", cn.Flips, host)
			}
			_ = asked("00000000")
			if rd.grows {
				// another private host joins the set after the code was handed out
				_, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: "api.acme.dev"})
				must(t, err)
				again := asked(cn.Code)
				if again.Code == cn.Code || len(again.Flips) != len(cn.Flips)+1 {
					t.Fatalf("grown set: %d flips, code %s then %s", len(again.Flips), cn.Code, again.Code)
				}
				cn = again
			}
			must(t, rd.do(r, d.ID, cn.Code))
			if r.want(t, host).Private == rd.open {
				t.Errorf("after the right code the host is still %v", r.want(t, host).Private)
			}
		})
	}
}
