package main

import (
	"net/url"

	"github.com/spf13/cobra"
)

var tierCols = []string{"slug", "position", "locked", "tile_ingress", "pin", "id"}

// tiers is the org's env ladder: a stack env whose slug is a tier's takes
// its lock and its org param block.
func (a *app) tiers() *cobra.Command {
	// org runs f with the org path.
	org := func(f func(p string, args []string) error) func(*cobra.Command, []string) error {
		return func(_ *cobra.Command, args []string) error {
			p, err := a.orgPath()
			if err != nil {
				return err
			}
			return f(p+"/tiers", args)
		}
	}
	lock := func(use, short string, locked bool) *cobra.Command {
		return leaf(use+" <slug>", "tier.update", short, exact(1), org(func(p string, args []string) error {
			v, err := a.call(PATCH, p+"/"+url.PathEscape(args[0]), map[string]bool{"locked": locked})
			if err != nil {
				return err
			}
			return a.show(v, tierCols...)
		}))
	}
	set := leaf("set <slug|pr>", "tier.update,tier.pr", "Set a tier's tile ingress default and pin", exact(1), func(c *cobra.Command, args []string) error {
		return org(func(p string, args []string) error {
			slug := args[0]
			fl := c.Flags()
			body := map[string]any{}
			if a.yes {
				body["confirm"] = slug
			}
			if fl.Changed("tile-ingress") {
				body["tile_ingress"], _ = fl.GetString("tile-ingress")
			}
			if fl.Changed("pin") {
				body["pin"], _ = fl.GetString("pin")
			}
			if _, ok := body["tile_ingress"]; !ok && body["pin"] == nil {
				return usage("give --tile-ingress, --pin or both")
			}
			if slug == "pr" {
				if body["pin"] != nil {
					return usage("pr has no pin: PR envs follow their base env")
				}
				v, err := a.call(PUT, p+"/pr", body)
				if err != nil {
					return err
				}
				return a.show(v, "tile_ingress")
			}
			v, err := a.call(PATCH, p+"/"+url.PathEscape(slug), body)
			if err != nil {
				return err
			}
			return a.show(v, tierCols...)
		})(c, args)
	})
	set.Flags().String("tile-ingress", "", "the ingress the tier's addresses use unless they name their own (direct, a connector's name; empty clears it)")
	set.Flags().String("pin", "", "the placement the tier's envs run on (empty clears it)")
	set.Example = "  stkr tier set prod --tile-ingress proxy --pin eu-prod --yes\n  stkr tier set pr --tile-ingress direct"
	return noun("tier", "The org's env tiers, bottom first",
		leaf("ls", "tier.list", "List tiers", exact(0), org(func(p string, _ []string) error {
			v, err := a.call(GET, p, nil)
			if err != nil {
				return err
			}
			return a.show(v, tierCols...)
		})),
		leaf("add <slug>", "tier.create", "Add a locked tier on top of the ladder", exact(1), org(func(p string, args []string) error {
			v, err := a.call(POST, p, map[string]string{"slug": args[0]})
			if err != nil {
				return err
			}
			return a.show(v, tierCols...)
		})),
		leaf("rename <slug> <new>", "tier.update", "Rename a tier; stack envs keep their slugs and leave it", exact(2), org(func(p string, args []string) error {
			v, err := a.call(PATCH, p+"/"+url.PathEscape(args[0]), map[string]string{"slug": args[1]})
			if err != nil {
				return err
			}
			return a.show(v, tierCols...)
		})),
		leaf("order <slug>...", "tier.order", "Set the ladder, bottom first: every tier once", atLeast(1), org(func(p string, args []string) error {
			_, err := a.call(PUT, p+"/order", map[string][]string{"slugs": args})
			return err
		})),
		leaf("rm <slug>", "tier.delete", "Delete a tier no stack env is in", exact(1), org(func(p string, args []string) error {
			if err := a.confirm("Delete tier " + args[0] + "? Its org params are deleted with it."); err != nil {
				return err
			}
			_, err := a.call(DELETE, p+"/"+url.PathEscape(args[0]), nil)
			return err
		})),
		lock("lock", "Lock a tier: other envs cannot read its org params", true),
		lock("unlock", "Unlock a tier", false),
		set,
	)
}
