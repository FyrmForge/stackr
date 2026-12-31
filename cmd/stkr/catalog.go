package main

import (
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

var catalogCols = []string{"id", "name", "url", "entries", "enabled", "age", "error", "baked_in"}

// serverCatalogs is `stkr server catalogs`: the connector lists the server
// reads connectors from (admin). A list is named by its name or its id.
func (a *app) serverCatalogs() *cobra.Command {
	ls := leaf("ls", "admin.catalog-list", "List the connector lists and when each was last read", exact(0),
		func(*cobra.Command, []string) error {
			v, err := a.call(GET, "/admin/catalogs", nil)
			if err != nil {
				return err
			}
			return a.show(v, catalogCols...)
		})
	add := leaf("add <url>", "admin.catalog-add", "Add a connector list from its https address; it is read and checked first", exact(1),
		func(_ *cobra.Command, args []string) error {
			v, err := a.call(POST, "/admin/catalogs", map[string]string{"url": args[0]})
			if err != nil {
				return err
			}
			return a.show(v, catalogCols...)
		})
	edit := leaf("edit <list> <url>", "admin.catalog-edit", "Change a connector list's address; the new one is read and checked first", exact(2),
		func(_ *cobra.Command, args []string) error {
			id, err := a.catalogID(args[0])
			if err != nil {
				return err
			}
			v, err := a.call(PATCH, "/admin/catalogs/"+id, map[string]string{"url": args[1]})
			if err != nil {
				return err
			}
			return a.show(v, catalogCols...)
		})
	toggle := func(use, short string, on bool) *cobra.Command {
		return leaf(use, "admin.catalog-edit", short, exact(1),
			func(_ *cobra.Command, args []string) error {
				id, err := a.catalogID(args[0])
				if err != nil {
					return err
				}
				v, err := a.call(PATCH, "/admin/catalogs/"+id, map[string]bool{"enabled": on})
				if err != nil {
					return err
				}
				return a.show(v, catalogCols...)
			})
	}
	refresh := leaf("refresh [list]", "admin.catalog-list,admin.catalog-refresh", "Read a connector list now; with no list, every enabled one", cobra.RangeArgs(0, 1),
		func(_ *cobra.Command, args []string) error {
			var ids []string
			if len(args) == 1 {
				id, err := a.catalogID(args[0])
				if err != nil {
					return err
				}
				ids = append(ids, id)
			} else {
				v, err := a.call(GET, "/admin/catalogs", nil)
				if err != nil {
					return err
				}
				for _, x := range asList(v) {
					if m := asMap(x); m["enabled"] == true {
						ids = append(ids, cell(m["id"]))
					}
				}
			}
			out := []any{}
			for _, id := range ids {
				v, err := a.call(POST, "/admin/catalogs/"+id+"/refresh", nil)
				if err != nil {
					return err
				}
				out = append(out, v)
			}
			return a.show(out, catalogCols...)
		})
	rm := leaf("rm <list>", "admin.catalog-rm", "Remove a connector list; its connectors stop showing in searches", exact(1),
		func(_ *cobra.Command, args []string) error {
			if err := a.confirm("Remove connector list " + args[0] + "? Its connectors stop showing in searches."); err != nil {
				return err
			}
			id, err := a.catalogID(args[0])
			if err != nil {
				return err
			}
			_, err = a.call(DELETE, "/admin/catalogs/"+id, nil)
			return err
		})
	return noun("catalogs", "The connector lists the server offers connectors from (admin)",
		ls, add, edit,
		toggle("on <list>", "Turn a connector list on", true),
		toggle("off <list>", "Turn a connector list off; its connectors stop showing in searches", false),
		refresh, rm)
}

// catalogID is the id of the list a person named by name or by id. A name is
// matched without regard to case.
func (a *app) catalogID(want string) (string, error) {
	v, err := a.call(GET, "/admin/catalogs", nil)
	if err != nil {
		return "", err
	}
	var names []string
	for _, x := range asList(v) {
		m := asMap(x)
		if cell(m["id"]) == want || strings.EqualFold(cell(m["name"]), want) {
			return cell(m["id"]), nil
		}
		names = append(names, cell(m["name"]))
	}
	return "", usage("no connector list %q; the lists are: %s", want, strings.Join(names, ", "))
}

// catalogSearchVerb is `search [words]` at an installed connector's level: the
// server's (admin, /admin/catalog) or an org's (/orgs/:org/catalog). It matches
// every word against a connector's name, label, hint and publisher.
func (a *app) catalogSearchVerb(server bool, base func(c *cobra.Command) (string, error)) *cobra.Command {
	op := "xconn.catalog-search"
	if server {
		op = "admin.catalog-search"
	}
	var refresh bool
	s := leaf("search [words]", op, "Search the connector lists for connectors by name, label, hint or publisher", cobra.ArbitraryArgs,
		func(c *cobra.Command, args []string) error {
			b, err := base(c)
			if err != nil {
				return err
			}
			q := url.Values{"q": {strings.Join(args, " ")}}
			if refresh {
				q.Set("refresh", "true")
			}
			// base ends in connector-installs; the search sits beside it
			v, err := a.call(GET, strings.TrimSuffix(b, "connector-installs")+"catalog?"+q.Encode(), nil)
			if err != nil {
				return err
			}
			if a.json {
				return a.show(v)
			}
			m := asMap(v)
			for _, n := range asList(m["notes"]) {
				a.say("%s", plainText(cell(n)))
			}
			return a.show(m["results"], "name", "version", "publisher", "list", "installed", "why")
		})
	s.Flags().BoolVar(&refresh, "refresh", false, "read the lists that are due first")
	return s
}

// sayCatalogMatch prints what the connector lists say about one install: an
// update on offer, and a warning when a listed version has another digest.
func (a *app) sayCatalogMatch(m map[string]any) {
	c := asMap(m["catalog"])
	if img, _ := c["update_image"].(string); img != "" {
		if ver := cell(c["update"]); ver != "(none)" {
			a.say("update available: %s (see update %s)", ver, cell(m["id"]))
		} else {
			a.say("update available (see update %s)", cell(m["id"]))
		}
	}
	if w := cell(c["warning"]); w != "(none)" {
		a.say("  warning: %s", plainText(w))
	}
}
