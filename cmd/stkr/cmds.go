package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/FyrmForge/stackr/internal/cliconfig"
)

const (
	GET    = http.MethodGet
	POST   = http.MethodPost
	PUT    = http.MethodPut
	PATCH  = http.MethodPatch
	DELETE = http.MethodDelete
)

var (
	jobCols   = []string{"id", "kind", "scope", "line", "state", "waits", "error", "created_at"}
	keyCols   = []string{"id", "name", "org_id", "level", "stack", "created_at"}
	destCols  = []string{"id", "name", "kind", "endpoint", "bucket", "shared", "org_id"}
	orgCols   = []string{"slug", "name", "id"}
	userCols  = []string{"email", "name", "role", "active", "id"}
	imageCols = []string{"ref", "digest", "last_tag", "last_error", "id"}
	resCols   = []string{"host", "level", "include_env_on_default", "acme_email", "org_id", "stack_id", "id"}
)

// skipped are the API operations with no CLI verb, and why. The coverage
// test holds every other route to a command.
var skipped = map[string]string{
	"admin.tailscale-uninstall": "legacy compatibility refusal; use the reviewed connector lifecycle removal",
	"join.request":              "the new machine's installer posts it (stackr-install join)",
	"join.status":               "the new machine's installer polls it (stackr-install join)",
	"node.recover":              "a worker whose controller went quiet calls it itself (stackrd worker)",
	"node.cert_renew":           "a worker renews its own certificate (stackrd worker)",
	"key.cli_code":              "the panel's CLI authorize page calls it; stkr login waits for its code",
	"invite.get":                "an invite link is opened in a browser",
	"invite.accept":             "an invite link is accepted in a browser",
	"env.events":                "the env canvas's live stream; stkr env traffic reads the same lanes",
	"org.finish":                "stkr org create names and finishes an org in one call; the panel's wizard calls it",
}

func (a *app) commands() []*cobra.Command {
	return append([]*cobra.Command{
		a.login(),
		a.logout(),
		a.profiles(),
		a.linkCmd(),
		a.unlink(),
		a.status(),
		a.password(),
		a.knobs(),
		a.keys(),
		a.orgs(),
		a.tiers(),
		a.dests(),
		a.domainResources(),
		a.shares(),
		a.hostGrant(),
		a.jobs(),
		a.admin(),
		a.nodes(),
		a.cluster(),
		a.placements(),
		a.pin(),
		a.ingress(),
		a.exits(),
		a.registry(),
		a.serverConfig(),
		a.forward(),
		a.ssh(),
	}, a.stackCommands()...)
}

// ---- session ----

func (a *app) login() *cobra.Command {
	var key, org, name string
	c := leaf("login <url>", "key.exchange,org.list", "Log in to a stackr server", exact(1),
		func(c *cobra.Command, args []string) error {
			a.noEnv = true
			old := a.cfg // this profile's login before this one replaces it
			server := strings.TrimRight(args[0], "/")
			if !strings.HasPrefix(server, "http://") && !strings.HasPrefix(server, "https://") {
				return usage("the server is a URL: https://stackr.example.com")
			}
			a.cfg.Server = server
			// An empty --with-key (an unset $KEY) used to fall through to the
			// browser flow and wait for an approval nobody was asked for.
			if c.Flags().Changed("with-key") && key == "" {
				return usage("--with-key is empty")
			}
			if key == "" {
				key = os.Getenv("STACKR_KEY")
			}
			if key == "" {
				code, err := a.browserLogin(server, name)
				if err != nil {
					return err
				}
				a.cfg.Key = ""
				v, err := a.call(POST, "/auth/exchange", map[string]string{"code": code})
				if err != nil {
					return err
				}
				m, _ := v.(map[string]any)
				a.cfg.Key, _ = m["token"].(string)
				k, _ := m["key"].(map[string]any)
				a.cfg.KeyID, _ = k["id"].(string) // logout revokes this one
			} else {
				a.cfg.Key, a.cfg.KeyID = key, "" // the user's own key: logout keeps it
			}
			v, err := a.call(GET, "/orgs", nil)
			if err != nil {
				return err
			}
			orgs, _ := v.([]any)
			a.cfg.Org = ""
			for _, o := range orgs {
				m, _ := o.(map[string]any)
				if slug := cell(m["slug"]); slug == org || (org == "" && len(orgs) == 1) {
					a.cfg.Org = slug
				}
			}
			// the key is saved either way: a browser login minted it already
			if err := a.save(); err != nil {
				return err
			}
			if old.KeyID != "" && old.Key != "" && old.Server != "" && old.KeyID != a.cfg.KeyID {
				// the key an earlier browser login minted would outlive its login
				now := a.cfg
				a.cfg = old
				_, _ = a.call(DELETE, "/me/keys/"+url.PathEscape(old.KeyID), nil)
				a.cfg = now
			}
			if a.cfg.Org == "" && org != "" {
				return usage("logged in, but you are in no org %q (stkr org ls lists yours)", org)
			}
			if a.cfg.Org == "" && len(orgs) > 0 {
				a.say("logged in to %s; which org? stkr org use <slug> (stkr org ls lists them)", server)
				return nil
			}
			a.say("logged in to %s, org %s", server, cell(a.cfg.Org))
			return nil
		})
	c.Long = `Log in to a stackr server.

Without --with-key it opens the panel in your browser to approve the login;
set STACKR_NO_BROWSER to print the link only. --with-key (or STACKR_KEY, which
keeps it off argv) saves a key made in the panel instead. --profile saves the
login under a name, to keep several servers.`
	c.Example = "  stkr login https://stackr.example.com\n  stkr login https://stackr.example.com --with-key $KEY --org acme"
	c.Flags().StringVar(&key, "with-key", "", "an API key made in the panel, instead of the browser flow (or STACKR_KEY, which keeps it off argv)")
	c.Flags().StringVar(&org, "org", "", "the org to work in (its slug)")
	host, _ := os.Hostname()
	c.Flags().StringVar(&name, "name", "cli@"+host, "the key's name, as the panel lists it")
	return c
}

func (a *app) logout() *cobra.Command {
	return leaf("logout", "key.revoke", "Forget the stored key; a browser login's key is revoked", exact(0),
		func(*cobra.Command, []string) error {
			a.noEnv = true // the stored login, not STACKR_*
			if a.cfg.KeyID != "" && a.cfg.Key != "" && a.cfg.Server != "" {
				var e *apiErr
				_, err := a.call(DELETE, "/me/keys/"+url.PathEscape(a.cfg.KeyID), nil)
				gone := errors.As(err, &e) && (e.Status == http.StatusUnauthorized || e.Status == http.StatusNotFound)
				if err != nil && !gone { // a 401 or 404 means the key is already gone
					_, _ = fmt.Fprintf(a.errw, "warning: the key was not revoked (%v); revoke it in the panel\n", err)
				}
			}
			a.cfg.Key, a.cfg.KeyID = "", ""
			return a.save()
		})
}

// profiles are the saved logins: one server each, one current.
func (a *app) profiles() *cobra.Command {
	return noun("profile", "Saved logins, one per server",
		leaf("ls", "", "List the saved logins", exact(0), func(*cobra.Command, []string) error {
			row := func(name, server, org string) any {
				cur := ""
				if name == a.base.Name() {
					cur = "*"
				}
				return map[string]any{"profile": name, "server": server, "org": org, "current": cur}
			}
			rows := []any{row(a.base.Name(), a.base.Server, a.base.Org)}
			for _, n := range a.base.Names()[1:] {
				p := a.base.Profiles[n]
				rows = append(rows, row(n, p.Server, p.Org))
			}
			return a.show(rows, "profile", "server", "org", "current")
		}),
		leaf("use <name>", "", "Make a saved login the current one", exact(1), func(_ *cobra.Command, args []string) error {
			v, ok := a.base.Use(args[0], false)
			if !ok {
				return usage("no profile %q; stkr profile ls lists them", args[0])
			}
			return cliconfig.Save(a.cfgPath, v)
		}),
	)
}

func (a *app) linkCmd() *cobra.Command {
	c := leaf("link", "", "Bind this directory to a stack, env and tile", exact(0),
		func(c *cobra.Command, _ []string) error {
			dir, l := a.here()
			if wd, err := os.Getwd(); err == nil {
				dir = wd
			}
			for _, f := range []struct {
				name string
				to   *string
			}{
				{"stack", &l.Stack},
				{"env", &l.Env},
				{"tile", &l.Tile},
			} {
				if v := flag(c, f.name); v != "" {
					*f.to = v
				}
			}
			if l == (link{}) {
				return usage("nothing to link; pass --stack, --env and/or --tile")
			}
			if a.cfg.Links == nil {
				a.cfg.Links = map[string]link{}
			}
			a.cfg.Links[dir] = l
			return a.save()
		})
	// ponytail: flags only; a picker for the missing level when asked for.
	return scoped(c, true)
}

func (a *app) unlink() *cobra.Command {
	return leaf("unlink", "", "Drop this directory's link", exact(0), func(*cobra.Command, []string) error {
		dir, _ := a.here()
		delete(a.cfg.Links, dir)
		return a.save()
	})
}

func (a *app) status() *cobra.Command {
	return leaf("status", "me.get", "Show the server, the user and this directory's link", exact(0),
		func(*cobra.Command, []string) error {
			me, err := a.call(GET, "/me", nil)
			if err != nil {
				return err
			}
			m, _ := me.(map[string]any)
			_, l := a.here()
			return a.show(map[string]any{
				"server": a.server(),
				"org":    a.env("ORG", a.cfg.Org),
				"user":   m["email"],
				"stack":  l.Stack,
				"env":    l.Env,
				"tile":   l.Tile,
			}, "server", "org", "user", "stack", "env", "tile")
		})
}

func (a *app) password() *cobra.Command {
	c := leaf("password", "me.password", "Change your password", exact(0), func(*cobra.Command, []string) error {
		cur, err := a.secret("", "STACKR_PASSWORD", "Current password")
		if err != nil {
			return err
		}
		next, err := a.secret("", "STACKR_NEW_PASSWORD", "New password")
		if err != nil {
			return err
		}
		_, err = a.call(PUT, "/me/password", map[string]string{"current": cur, "next": next})
		return err
	})
	c.Long = `Change your password.

Each password comes from its environment variable, else a masked prompt, else
one line of stdin. The current password comes first, then the new one:
  STACKR_PASSWORD      the current password
  STACKR_NEW_PASSWORD  the new password`
	return c
}

func (a *app) knobs() *cobra.Command {
	return leaf("knobs", "settings.catalogue", "List the settings knobs every defaults level takes", exact(0),
		func(*cobra.Command, []string) error {
			v, err := a.call(GET, "/settings", nil)
			if err != nil {
				return err
			}
			return a.show(v, "key", "type", "default", "scopes", "desc")
		})
}

func (a *app) keys() *cobra.Command {
	var level, stack string
	add := leaf("add <name>", "key.mint", "Make a key for this org; the token is shown once", exact(1),
		func(_ *cobra.Command, args []string) error {
			op, err := a.orgPath()
			if err != nil {
				return err
			}
			body := map[string]string{"name": args[0]}
			if level != "" {
				body["level"] = level
			}
			if stack != "" {
				body["stack"] = stack
			}
			return a.token(a.call(POST, op+"/keys", body))
		})
	add.Aliases = []string{"create"}
	add.Flags().StringVar(&level, "role", "", "viewer, member or owner: the most the key may do (default: your own rights)")
	add.Flags().StringVar(&stack, "stack", "", "limit the key to one stack, by slug (default: the whole org)")
	return noun("key", "Your API keys",
		leaf("ls", "key.list", "List your API keys", exact(0), func(*cobra.Command, []string) error {
			v, err := a.call(GET, "/me/keys", nil)
			if err != nil {
				return err
			}
			return a.show(v, keyCols...)
		}),
		add,
		leaf("rotate <name|id>", "key.rotate", "Give a key a new secret; the old one stops working", exact(1), func(_ *cobra.Command, args []string) error {
			k, err := a.find("/me/keys", "key", args[0], "id", "name")
			if err != nil {
				return err
			}
			if err := a.confirm("Rotate API key " + cell(k["name"]) + "? The old secret stops working."); err != nil {
				return err
			}
			id := cell(k["id"])
			v, err := a.call(POST, "/me/keys/"+url.PathEscape(id)+"/rotate", nil)
			if err != nil {
				return err
			}
			m, _ := v.(map[string]any)
			tok, _ := m["token"].(string)
			// The stored key is the one rotated when its id matches; a login
			// made with --with-key has no id, so ask the server: a 401 means
			// the stored secret just died. STACKR_KEY is never the stored one.
			own := a.env("KEY", a.cfg.Key) == a.cfg.Key && a.cfg.Key != ""
			if own && a.cfg.KeyID == "" {
				var e *apiErr
				_, perr := a.call(GET, "/me", nil)
				own = errors.As(perr, &e) && e.Status == http.StatusUnauthorized
			} else if own {
				own = a.cfg.KeyID == id
			}
			if !own {
				return a.token(v, nil)
			}
			a.cfg.Key = tok
			if err := a.save(); err != nil {
				return err
			}
			if a.json {
				return a.show(map[string]any{"key": m["key"], "stored": true})
			}
			a.say("key id: %s (the new secret is saved in this profile)", id)
			return nil
		}),
		leaf("rm <name|id>", "key.revoke", "Revoke a key", exact(1), func(_ *cobra.Command, args []string) error {
			k, err := a.find("/me/keys", "key", args[0], "id", "name")
			if err != nil {
				return err
			}
			if err := a.confirm("Revoke API key " + cell(k["name"]) + "? Anything using it stops working."); err != nil {
				return err
			}
			_, err = a.call(DELETE, "/me/keys/"+url.PathEscape(cell(k["id"])), nil)
			return err
		}),
	)
}

// token prints a minted key: the token once, labelled.
func (a *app) token(v any, err error) error {
	if err != nil || a.json {
		if err == nil {
			err = a.show(v)
		}
		return err
	}
	m, _ := v.(map[string]any)
	k, _ := m["key"].(map[string]any)
	a.say("token (shown once, not stored): %s", cell(m["token"]))
	a.say("key id: %s", cell(k["id"]))
	return nil
}

// ---- org ----

func (a *app) orgs() *cobra.Command {
	org := func(f func(p string) error) error {
		p, err := a.orgPath()
		if err != nil {
			return err
		}
		return f(p)
	}
	get := func(path string, cols ...string) func(*cobra.Command, []string) error {
		return func(*cobra.Command, []string) error {
			return org(func(p string) error {
				v, err := a.call(GET, p+path, nil)
				if err != nil {
					return err
				}
				return a.show(v, cols...)
			})
		}
	}
	var allInvites bool
	invitesLs := leaf("ls", "invite.list", "List pending invites; --all adds used and expired ones", exact(0),
		func(c *cobra.Command, args []string) error {
			if allInvites {
				return get("/invites?all=true", "email", "role", "expires_at", "used_at", "id")(c, args)
			}
			return get("/invites", "email", "role", "expires_at", "id")(c, args)
		})
	invitesLs.Flags().BoolVar(&allInvites, "all", false, "add used and expired invites")
	// Each verb has its own role: one shared var let set's flag wipe add's default.
	var inviteRole, setRoleTo, email, regURL, user string
	invite := leaf("add", "invite.create", "Invite someone; the link is a credential", exact(0),
		func(*cobra.Command, []string) error {
			return org(func(p string) error {
				v, err := a.call(POST, p+"/invites", map[string]string{"email": email, "role": inviteRole})
				if err != nil {
					return err
				}
				m, _ := v.(map[string]any)
				m["link"] = strings.TrimRight(a.server(), "/") + "/invite/" + cell(m["id"])
				return a.show(m, "id", "email", "role", "expires_at", "link")
			})
		})
	invite.Flags().StringVar(&email, "email", "", "who it is for (required)")
	invite.Flags().StringVar(&inviteRole, "role", "member", "viewer, member or owner: viewer sees, member deploys and edits stacks, owner also manages people and settings")
	setRole := leaf("set <user-id>", "member.role", "Change a member's role", exact(1),
		func(_ *cobra.Command, args []string) error {
			return org(func(p string) error {
				_, err := a.call(PUT, p+"/members/"+args[0], map[string]string{"role": setRoleTo})
				return err
			})
		})
	setRole.Flags().StringVar(&setRoleTo, "role", "", "viewer, member or owner")
	_ = setRole.MarkFlagRequired("role")

	credAdd := leaf("add <name>", "credential.create", "Add a registry credential", exact(1),
		func(c *cobra.Command, args []string) error {
			return org(func(p string) error {
				pw, err := a.secret(flag(c, "password"), "STACKR_REGISTRY_PASSWORD", "Registry password")
				if err != nil {
					return err
				}
				v, err := a.call(POST, p+"/credentials", map[string]string{
					"name":     args[0],
					"url":      regURL,
					"username": user,
					"password": pw,
				})
				if err != nil {
					return err
				}
				return a.show(v, "id", "name", "url", "username")
			})
		})
	credSet := leaf(
		"set <id>",
		"credential.list,credential.update",
		"Change a registry credential; unset flags keep their value",
		exact(1),
		func(c *cobra.Command, args []string) error {
			return org(func(p string) error {
				cur, err := a.find(p+"/credentials", "credential", args[0], "id", "name")
				if err != nil {
					return err
				}
				ch, err := changed(c, map[string]string{
					"name":     "name",
					"url":      "url",
					"username": "username",
					"password": "password",
				})
				if err != nil || ch == nil {
					if err == nil {
						err = usage("nothing to set; pass --name, --url, --username or --password")
					}
					return err
				}
				body := map[string]any{
					"name":     cur["name"],
					"url":      cur["url"],
					"username": cur["username"],
					"password": "",
				}
				for k, v := range ch {
					body[k] = v
				}
				v, err := a.call(PUT, p+"/credentials/"+cell(cur["id"]), body)
				if err != nil {
					return err
				}
				return a.show(v, "id", "name", "url", "username")
			})
		},
	)
	for _, c := range []*cobra.Command{credAdd, credSet} {
		c.Flags().StringVar(&regURL, "url", "", "the registry host, e.g. ghcr.io")
		c.Flags().StringVar(&user, "username", "", "the registry user")
		c.Flags().String("password", "", "the password (prefer the prompt or STACKR_REGISTRY_PASSWORD)")
	}
	credSet.Flags().String("name", "", "a new name")

	create := leaf("create <name>", "org.create", "Make an org and switch to it", exact(1),
		func(_ *cobra.Command, args []string) error {
			v, err := a.call(POST, "/orgs", map[string]string{"name": args[0]})
			if err != nil {
				return err
			}
			m, _ := v.(map[string]any)
			a.cfg.Org = cell(m["slug"])
			if err := a.save(); err != nil {
				return err
			}
			return a.show(v, orgCols...)
		})

	domains := a.managedDomains("dns.managed-list,dns.managed-get", func() (string, error) {
		p, err := a.orgPath()
		return p + "/managed-domains", err
	})
	a.orgFlag(domains)

	n := noun("org", "Orgs, members, invites, credentials, connectors, the org's config file",
		leaf("ls", "org.list", "List your orgs", exact(0), func(*cobra.Command, []string) error {
			v, err := a.call(GET, "/orgs", nil)
			if err != nil {
				return err
			}
			return a.show(v, orgCols...)
		}),
		leaf("get", "org.get", "Show this org", exact(0), get("", orgCols...)),
		create,
		a.orgSettings(),
		leaf("use <slug>", "org.get", "Work in another org (the key must reach it)", exact(1),
			func(_ *cobra.Command, args []string) error {
				v, err := a.call(GET, "/orgs/"+url.PathEscape(args[0]), nil)
				var e *apiErr
				if errors.As(err, &e) && e.Status == http.StatusNotFound {
					return fmt.Errorf("no org %q you are a member of; stkr org ls lists yours", args[0])
				}
				if err != nil {
					return err
				}
				a.cfg.Org = args[0]
				if s, _ := asMap(v)["slug"].(string); s != "" {
					a.cfg.Org = s
				}
				return a.save()
			}),
		leaf("rename <name>", "org.update", "Rename this org", exact(1), func(_ *cobra.Command, args []string) error {
			return org(func(p string) error {
				v, err := a.call(PATCH, p, map[string]string{"name": args[0]})
				if err == nil {
					m, _ := v.(map[string]any)
					a.cfg.Org = cell(m["slug"])
					err = a.save()
				}
				return a.renamed(v, err)
			})
		}),
		leaf("rm", "org.delete", "Delete this org", exact(0), func(*cobra.Command, []string) error {
			return org(func(p string) error {
				if err := a.confirm("Delete org " + a.cfg.Org + "? It must be empty of stacks first."); err != nil {
					return err
				}
				_, err := a.call(DELETE, p, nil)
				return err
			})
		}),
		noun("members", "Org members",
			leaf("ls", "member.list", "List members", exact(0), get("/members", "email", "user_id", "role", "created_at")),
			setRole,
			leaf("rm <user-id>", "member.list,member.remove", "Remove a member", exact(1),
				func(_ *cobra.Command, args []string) error {
					return org(func(p string) error {
						m, err := a.find(p+"/members", "member", args[0], "user_id")
						if err != nil {
							return err
						}
						if err := a.confirm("Remove member " + cell(m["email"]) + " from " + a.cfg.Org + "? Their keys for it stop working."); err != nil {
							return err
						}
						_, err = a.call(DELETE, p+"/members/"+args[0], nil)
						return err
					})
				}),
		),
		noun("invites", "Pending invites",
			invitesLs,
			invite,
			leaf("rm <id>", "invite.list,invite.revoke", "Revoke an invite; its link stops working", exact(1),
				func(_ *cobra.Command, args []string) error {
					return org(func(p string) error {
						m, err := a.find(p+"/invites", "invite", args[0], "id")
						if err != nil {
							return err
						}
						who := cell(m["email"])
						if who == "" {
							who = "anyone with the link"
						}
						if err := a.confirm("Revoke the invite for " + who + "?"); err != nil {
							return err
						}
						_, err = a.call(DELETE, p+"/invites/"+args[0], nil)
						return err
					})
				}),
		),
		noun("creds", "Registry credentials",
			leaf(
				"ls",
				"credential.list",
				"List registry credentials",
				exact(0),
				get("/credentials", "id", "name", "url", "username"),
			),
			credAdd,
			credSet,
			leaf("rm <id>", "credential.list,credential.delete", "Delete a registry credential", exact(1),
				func(_ *cobra.Command, args []string) error {
					return org(func(p string) error {
						cur, err := a.find(p+"/credentials", "credential", args[0], "id", "name")
						if err != nil {
							return err
						}
						if err := a.confirm("Delete registry credential " + cell(cur["name"]) + "? Pulls that need it will fail."); err != nil {
							return err
						}
						_, err = a.call(DELETE, p+"/credentials/"+cell(cur["id"]), nil)
						return err
					})
				}),
		),
		a.orgConnectors(org),
		domains,
	)
	n.AddCommand(a.orgConfig(org)...)
	return n
}

// orgConnectors is `stkr org connectors`: git connectors,
// and the org's DNS connectors (owner; --dns on ls and rm).
func (a *app) orgConnectors(org func(func(p string) error) error) *cobra.Command {
	var dns bool
	ls := leaf("ls", "connector.list,dns.list", "List git connectors; --dns the org's DNS connectors (owner)", exact(0),
		func(*cobra.Command, []string) error {
			return org(func(p string) error {
				if dns {
					v, err := a.call(GET, p+"/dns-connectors", nil)
					if err != nil {
						return err
					}
					return a.show(v, dnsConnCols...)
				}
				v, err := a.call(GET, p+"/connectors", nil)
				if err != nil {
					return err
				}
				return a.show(v, "id", "name", "kind", "host", "shared", "pending", "check_error")
			})
		})
	ls.Flags().BoolVar(&dns, "dns", false, "list the org's DNS connectors")
	var rmDNS bool
	rm := leaf("rm <id>", "connector.delete,dns.delete", "Remove a connector; --dns a DNS one (owner)", exact(1),
		func(_ *cobra.Command, args []string) error {
			return org(func(p string) error {
				if rmDNS {
					if err := a.confirm("Remove DNS connector " + args[0] + "? stackr stops managing its domains."); err != nil {
						return err
					}
					_, err := a.call(DELETE, p+"/dns-connectors/"+args[0], nil)
					return err
				}
				if err := a.confirm("Remove connector " + args[0] + "? Stacks cloning through it stop getting pushes."); err != nil {
					return err
				}
				_, err := a.call(DELETE, p+"/connectors/"+args[0], nil)
				return err
			})
		})
	rm.Flags().BoolVar(&rmDNS, "dns", false, "the connector is a DNS one")
	dnsVerbs := a.dnsVerbs(false, func(*cobra.Command) (string, error) {
		p, err := a.orgPath()
		return p + "/dns-connectors", err
	})
	installs := a.installVerbs(false, func(*cobra.Command) (string, error) {
		p, err := a.orgPath()
		return p + "/connector-installs", err
	})
	a.orgFlag(append(append([]*cobra.Command{ls, rm}, dnsVerbs...), installs...)...)
	n := noun("connectors", "Git connectors, the org's DNS connectors and the connectors it installed",
		ls,
		leaf("rename <id> <name>", "connector.update", "Rename a connector", exact(2),
			func(_ *cobra.Command, args []string) error {
				return org(func(p string) error {
					_, err := a.call(PATCH, p+"/connectors/"+args[0], map[string]string{"name": args[1]})
					return err
				})
			}),
		rm,
	)
	n.AddCommand(dnsVerbs...)
	n.AddCommand(installs...)
	return n
}

// dests is backup destinations: the org's, or with --server the shared
// ones an admin keeps.
func (a *app) dests() *cobra.Command {
	var server bool
	base := func() (string, error) {
		if server {
			return "/admin", nil
		}
		return a.orgPath()
	}
	var name, endpoint, region, bucket string
	var shared, force bool
	add := leaf(
		"add <name>",
		"dest.create,admin.dest-create",
		"Add an S3 destination",
		exact(1),
		func(c *cobra.Command, args []string) error {
			if shared && !server {
				return errors.New("--shared is for a server destination; add --server")
			}
			p, err := base()
			if err != nil {
				return err
			}
			ak, err := a.secret(flag(c, "access-key"), "STACKR_BACKUP_ACCESS_KEY", "Access key")
			if err != nil {
				return err
			}
			sk, err := a.secret(flag(c, "secret-key"), "STACKR_BACKUP_SECRET_KEY", "Secret key")
			if err != nil {
				return err
			}
			v, err := a.call(POST, p+"/backup-dests", map[string]any{
				"name":       args[0],
				"endpoint":   endpoint,
				"region":     region,
				"bucket":     bucket,
				"access_key": ak,
				"secret_key": sk,
				"shared":     shared,
			})
			if err != nil {
				return err
			}
			return a.show(v, destCols...)
		},
	)
	add.Flags().StringVar(&endpoint, "endpoint", "", "the S3 endpoint URL")
	add.Flags().StringVar(&region, "region", "", "the region")
	add.Flags().StringVar(&bucket, "bucket", "", "the bucket")
	add.Flags().BoolVar(&shared, "shared", false, "every org may use it (server destinations)")
	add.Flags().String("access-key", "", "prefer the prompt or STACKR_BACKUP_ACCESS_KEY")
	add.Flags().String("secret-key", "", "prefer the prompt or STACKR_BACKUP_SECRET_KEY")
	set := leaf("set <id>", "dest.list,dest.update,admin.dest-list,admin.dest-update",
		"Rename or share a destination (endpoint, bucket and keys stay: archives were written with them)", exact(1),
		func(c *cobra.Command, args []string) error {
			p, err := base()
			if err != nil {
				return err
			}
			cur, err := a.find(p+"/backup-dests", "destination", args[0], "id", "name")
			if err != nil {
				return err
			}
			ch, err := changed(c, map[string]string{"name": "name", "shared": "shared"})
			if err != nil || ch == nil {
				if err == nil {
					err = usage("nothing to set; pass --name or --shared")
				}
				return err
			}
			body := map[string]any{
				"name":       cur["name"],
				"endpoint":   cur["endpoint"],
				"region":     cur["region"],
				"bucket":     cur["bucket"],
				"shared":     cur["shared"],
				"access_key": "",
				"secret_key": "",
			}
			for k, v := range ch {
				body[k] = v
			}
			v, err := a.call(PUT, p+"/backup-dests/"+cell(cur["id"]), body)
			if err != nil {
				return err
			}
			return a.show(v, destCols...)
		})
	set.Flags().StringVar(&name, "name", "", "a new name")
	set.Flags().BoolVar(&shared, "shared", false, "every org may use it")
	rm := leaf(
		"rm <id>",
		"dest.list,dest.delete,admin.dest-list,admin.dest-delete",
		"Remove a destination; archives in the bucket are kept",
		exact(1),
		func(_ *cobra.Command, args []string) error {
			p, err := base()
			if err != nil {
				return err
			}
			cur, err := a.find(p+"/backup-dests", "destination", args[0], "id", "name")
			if err != nil {
				return err
			}
			q := ""
			if force {
				if !server {
					return errors.New("--force is for a server destination; add --server")
				}
				q = "?force=true"
			}
			if err := a.confirm("Remove backup destination " + cell(cur["name"]) + "? Archives already in the bucket are kept."); err != nil {
				return err
			}
			_, err = a.call(DELETE, p+"/backup-dests/"+cell(cur["id"])+q, nil)
			return err
		})
	rm.Flags().BoolVar(&force, "force", false, "a deleted org's destination: drop its records without touching the bucket (use when the bucket or credentials are gone)")
	c := noun("dest", "Backup destinations",
		leaf("ls", "dest.list,admin.dest-list", "List destinations", exact(0), func(*cobra.Command, []string) error {
			p, err := base()
			if err != nil {
				return err
			}
			v, err := a.call(GET, p+"/backup-dests", nil)
			if err != nil {
				return err
			}
			return a.show(v, destCols...)
		}),
		add,
		set,
		rm,
	)
	c.PersistentFlags().BoolVar(&server, "server", false, "the server-wide destinations (admin)")
	return c
}

// domainResources are the hosts stackr names tiles under. ls and rm work in
// --org, or with none on every resource on the server (admin).
func (a *app) domainResources() *cobra.Command {
	var org, level, owner, host, acme string
	var includeEnv bool
	base := func() string {
		if org == "" {
			return "/admin/domain-resources"
		}
		return "/orgs/" + url.PathEscape(org) + "/domain-resources"
	}
	ls := leaf(
		"ls",
		"domain-resource.list,admin.domain-resource-list",
		"List domain resources: the org's and the instance's, or with no --org every one (admin)",
		exact(0),
		func(*cobra.Command, []string) error {
			v, err := a.call(GET, base(), nil)
			if err != nil {
				return err
			}
			if a.json {
				return a.show(v)
			}
			rs, _ := v.([]any)
			rows := make([][]string, 0, len(rs))
			for _, it := range rs {
				r, _ := it.(map[string]any)
				owner := r["org_id"]
				if owner == nil {
					owner = r["stack_id"]
				}
				rows = append(rows, []string{
					cell(r["id"]),
					cell(r["level"]),
					cell(owner),
					cell(r["host"]),
					cell(r["include_env_on_default"]),
					cell(r["acme_email"]),
					cell(r["declared"]),
				})
			}
			header := []string{
				"id",
				"level",
				"owner",
				"host",
				"include-env",
				"acme",
				"declared",
			}
			a.table(header, rows)
			return nil
		},
	)
	add := leaf(
		"add [host]",
		"domain-resource.create,domain-resource.create-stack,admin.domain-resource-create",
		"Add a host tiles get names under, at instance, org or stack level; one the owner already has is kept",
		upTo(1),
		func(_ *cobra.Command, args []string) error {
			if len(args) == 1 {
				if host != "" && host != args[0] {
					return usage("give the host once: as the argument or as --host")
				}
				host = args[0]
			}
			p, err := a.resourceOwner(level, owner)
			if err != nil {
				return err
			}
			v, err := a.call(POST, p+"/domain-resources", map[string]any{
				"host":                   host,
				"include_env_on_default": includeEnv,
				"acme_email":             acme,
			})
			if err != nil {
				return err
			}
			return a.show(v, resCols...)
		},
	)
	add.Flags().StringVar(&level, "level", "", "instance (admin), org or stack (default: org, or stack for an org/stack owner)")
	add.Flags().StringVar(&owner, "owner", "", "the org's slug, or the stack as org/stack (default: the logged-in org)")
	add.Flags().StringVar(&host, "host", "", "a bare hostname, e.g. example.com")
	add.Flags().BoolVar(&includeEnv, "include-env", false, "keep the env label on the default env (api.prod.shop, not api.shop)")
	add.Flags().StringVar(&acme, "acme-email", "", "the ACME account its certificates are issued on (default: the instance's)")
	rm := leaf(
		"rm <id or host>",
		"domain-resource.list,domain-resource.delete,admin.domain-resource-list,admin.domain-resource-delete",
		"Remove a domain resource; refused while tile domains carry its name",
		exact(1),
		func(_ *cobra.Command, args []string) error {
			// ponytail: an org's stack rows are not in its list; one goes by
			// the id as given, and the server 404s a wrong one.
			id := args[0]
			cur, err := a.find(base(), "domain resource", args[0], "id", "host")
			if err == nil {
				id = cell(cur["id"])
			}
			if err := a.confirm("Remove domain resource " + args[0] + "? New auto hostnames stop nesting under it."); err != nil {
				return err
			}
			_, err = a.call(DELETE, base()+"/"+url.PathEscape(id), nil)
			return err
		},
	)
	rename := leaf(
		"rename <id or host> <new host>",
		"domain-resource.list,domain-resource.update,admin.domain-resource-list,admin.domain-resource-update",
		"Move a domain resource to a new host: its auto hosts follow, and each old host redirects to its new one",
		exact(2),
		func(_ *cobra.Command, args []string) error {
			id := args[0]
			cur, err := a.find(base(), "domain resource", args[0], "id", "host")
			if err == nil {
				id = cell(cur["id"])
			}
			if err := a.confirm("Rename domain resource " + args[0] + " to " + args[1] + "? Every hostname under it moves and the old one redirects. Point DNS at the new name first."); err != nil {
				return err
			}
			v, err := a.callAsk(PATCH, base()+"/"+url.PathEscape(id), map[string]any{"host": args[1]})
			if err != nil {
				return err
			}
			return a.show(v, resCols...)
		},
	)
	for _, c := range []*cobra.Command{ls, rm, rename} {
		c.Flags().StringVar(&org, "org", "", "the org (its slug); without it, every resource on the server (admin)")
	}
	return noun("domain", "Domain resources: the hosts tiles get names under", ls, add, rm, rename)
}

// resourceOwner is where a new domain resource is posted: /admin for the
// instance, the org, or the stack (org/stack; a bare stack, or no owner at
// org level, is in the logged-in org).
func (a *app) resourceOwner(level, owner string) (string, error) {
	if level == "" { // org, or the stack an org/stack owner names
		level = "org"
		if strings.Contains(owner, "/") {
			level = "stack"
		}
	}
	switch level {
	case "instance":
		return "/admin", nil
	case "org":
		org := owner
		if org == "" {
			org = a.cfg.Org
		}
		if org == "" {
			return "", usage("no org; pass --owner <org slug>")
		}
		return "/orgs/" + url.PathEscape(org), nil
	case "stack":
		org, stack, ok := strings.Cut(owner, "/")
		if !ok {
			org = a.cfg.Org
			stack = owner
		}
		if org == "" || stack == "" {
			return "", usage("no stack; pass --owner <org>/<stack>")
		}
		return "/orgs/" + url.PathEscape(org) + "/stacks/" + url.PathEscape(stack), nil
	}
	return "", usage("--level is instance, org or stack, not %q", level)
}

// jobs reads jobs in the org, or with --admin anywhere. A job the org
// does not have is looked for under /admin too, so a server admin reads a
// server job (it has no org) without --admin.
func (a *app) jobs() *cobra.Command {
	var admin, follow bool
	// onJob sends method to the job's path (suffix after its id) in one
	// request: under /admin with --admin, else in the org, falling back to
	// /admin on the org's 404. It answers where the job was found.
	onJob := func(method, id, suffix string) (any, string, error) {
		if admin {
			v, err := a.call(method, "/admin/jobs/"+id+suffix, nil)
			return v, "/admin", err
		}
		p, err := a.orgPath()
		if err == nil {
			var v any
			var e *apiErr
			if v, err = a.call(method, p+"/jobs/"+id+suffix, nil); err == nil || !errors.As(err, &e) || e.Status != http.StatusNotFound {
				return v, p, err
			}
		}
		if v, aerr := a.call(method, "/admin/jobs/"+id+suffix, nil); aerr == nil {
			return v, "/admin", nil
		}
		return nil, "", err
	}
	// jobID is a full job id for an id prefix (4+ characters), found over the
	// job list the API returns: the org's, else the admin's. Anything that
	// does not resolve goes on as typed, so the server words the 404.
	// ponytail: a job older than the list's newest page needs the full id.
	jobID := func(ref string) (string, error) {
		if len(ref) >= 36 {
			return ref, nil
		}
		paths := []string{"/admin"}
		if !admin {
			p, err := a.orgPath()
			if err != nil {
				return ref, nil
			}
			paths = []string{p, "/admin"}
		}
		for _, p := range paths {
			m, err := a.find(p+"/jobs?limit=0", "job", ref, "id")
			var nm noMatch
			switch {
			case err == nil:
				return str(m["id"]), nil
			case errors.As(err, &nm):
			case errors.Is(err, errAmbiguous):
				return "", err
			}
		}
		return ref, nil
	}
	log := leaf(
		"log <id>",
		"job.log,job.events,admin.job-log,admin.job-events",
		"Print a job's log; --follow waits for its end",
		exact(1),
		func(c *cobra.Command, args []string) error {
			id, err := jobID(args[0])
			if err != nil {
				return err
			}
			args = []string{id}
			if follow {
				_, b, err := onJob(GET, args[0], "")
				if err != nil {
					return err
				}
				return a.follow(b, map[string]any{"id": args[0]}, "job")
			}
			v, _, err := onJob(GET, args[0], "/log")
			if err != nil || a.json {
				if err == nil {
					err = a.show(v)
				}
				return err
			}
			m, _ := v.(map[string]any)
			text := str(m["log"])
			if _, err = fmt.Fprint(a.out, text); err != nil {
				return err
			}
			// the log can stop short of the reason: end it with the job's error
			if jm, _ := m["job"].(map[string]any); jm["state"] == "failed" {
				_, err = fmt.Fprint(a.out, errTail(text, str(jm["error"])))
			}
			return err
		},
	)
	log.Example = "  stkr job log j1\n  stkr job log j1 --follow"
	log.Flags().BoolVarP(&follow, "follow", "f", false, "stream until the job ends")
	var states []string
	var limit int
	var stack, env string
	ls := leaf("ls", "job.list,stack.jobs,env.jobs,admin.jobs", "List the org's jobs, newest first", exact(0),
		func(c *cobra.Command, _ []string) error {
			path := "/admin"
			if !admin {
				lv := atOrg
				if stack != "" {
					lv = atStack
				}
				if env != "" {
					lv = atEnv
				}
				var err error
				if path, err = a.path(c, lv, ""); err != nil {
					return err
				}
			}
			q := fmt.Sprintf("limit=%d", limit)
			for _, s := range states {
				q += "&state=" + url.QueryEscape(s)
			}
			v, err := a.call(GET, path+"/jobs?"+q, nil)
			if err != nil {
				return err
			}
			if xs, _ := v.([]any); !a.json { // 8 characters are enough to pass back to any job verb
				for _, x := range xs {
					if m, _ := x.(map[string]any); m != nil {
						if id := str(m["id"]); len(id) > 8 {
							m["id"] = id[:8]
						}
					}
				}
			}
			return a.show(v, jobCols...)
		})
	ls.Flags().StringSliceVar(&states, "state", nil, "only these states (queued, running, waiting, done, failed, ...)")
	ls.Flags().IntVar(&limit, "limit", 20, "at most this many (0: all)")
	ls.Flags().StringVar(&stack, "stack", "", "only this stack's jobs")
	ls.Flags().StringVar(&env, "env", "", "only this env's jobs (with --stack, or the linked stack)")
	c := noun("job", "Jobs: deploys, promotes, backups, everything queued",
		ls,
		leaf("get <id>", "job.get,admin.job-get", "Show a job", exact(1), func(_ *cobra.Command, args []string) error {
			id, err := jobID(args[0])
			if err != nil {
				return err
			}
			v, _, err := onJob(GET, id, "")
			if err != nil {
				return err
			}
			return a.show(v, jobCols...)
		}),
		log,
		leaf("cancel <id>", "job.cancel,admin.job-cancel", "Cancel a queued or running job", exact(1),
			func(_ *cobra.Command, args []string) error {
				id, err := jobID(args[0])
				if err != nil {
					return err
				}
				if err := a.confirm("Cancel job " + id + "? Work it already did stays done."); err != nil {
					return err
				}
				_, _, err = onJob(POST, id, "/cancel")
				return err
			}),
	)
	c.PersistentFlags().BoolVar(&admin, "admin", false, "a job of any org (admin)")
	return c
}

// ---- admin ----

func (a *app) admin() *cobra.Command {
	list := func(use, op, short, path string, cols ...string) *cobra.Command {
		return leaf(use, op, short, exact(0), func(*cobra.Command, []string) error {
			v, err := a.call(GET, path, nil)
			if err != nil {
				return err
			}
			return a.show(v, cols...)
		})
	}
	adminJob := func(use, op, short, path, what, q string) *cobra.Command {
		return waits(leaf(use, op, short, exact(0), func(c *cobra.Command, _ []string) error {
			if q != "" {
				if err := a.confirm(q); err != nil {
					return err
				}
			}
			var body any
			if t := flag(c, "tag"); t != "" {
				body = map[string]string{"tag": t}
			}
			if d := flag(c, "dest"); d != "" {
				body = map[string]string{"dest": d}
			}
			return a.job(c, "/admin", POST, path, body, what)
		}))
	}
	var on bool
	setAdmin := leaf("admin <user-id>", "admin.user-admin", "Make a user a stackr admin, or not (--on=false)", exact(1),
		func(_ *cobra.Command, args []string) error {
			_, err := a.call(PUT, "/admin/users/"+args[0]+"/admin", map[string]bool{"admin": on})
			return err
		})
	setAdmin.Flags().BoolVar(&on, "on", true, "admin or not")
	upgrade := adminJob("upgrade", "admin.upgrade", "Upgrade stackr to a release", "/admin/upgrade", "upgrade",
		"Upgrade this stackr server? The panel restarts; tiles keep running.")
	upgrade.Flags().String("tag", "", "the release tag (stkr admin upgrade-check names the newest)")
	_ = upgrade.MarkFlagRequired("tag")
	// the job ends as the panel restarts: wait until it serves the new tag
	runUpgrade := upgrade.RunE
	upgrade.RunE = func(c *cobra.Command, args []string) error {
		if err := runUpgrade(c, args); err != nil {
			return err
		}
		if nw, _ := c.Flags().GetBool("no-wait"); nw {
			return nil
		}
		return a.awaitVersion(flag(c, "tag"))
	}
	panelBackup := adminJob("panel-backup", "admin.panel-backup", "Back up stackr's own database now", "/admin/panel-backups", "panel backup", "")
	panelBackup.Flags().String("dest", "", "a server destination's name, or local (default: the scheduled destination)")
	var set, clear []string
	defaults := leaf(
		"defaults",
		"admin.defaults,admin.defaults-set",
		"Show or change the server's settings defaults",
		exact(0),
		func(*cobra.Command, []string) error {
			if len(set)+len(clear) == 0 {
				v, err := a.call(GET, "/admin/defaults", nil)
				if err != nil {
					return err
				}
				return a.show(v)
			}
			body := map[string]string{}
			for _, s := range set {
				k, v, err := kv(s)
				if err != nil {
					return err
				}
				body[k] = v
			}
			for _, k := range clear {
				body[k] = ""
			}
			_, err := a.call(PATCH, "/admin/defaults", body)
			return err
		},
	)
	defaults.Flags().StringArrayVar(&set, "set", nil, "knob=value (stkr knobs lists them)")
	defaults.Flags().StringArrayVar(&clear, "clear", nil, "give a knob back to the built-in default")
	return noun("admin", "Server administration (stackr admins)",
		list("orgs", "admin.orgs", "List every org", "/admin/orgs", orgCols...),
		list("users", "admin.users", "List users", "/admin/users", userCols...),
		a.adminPlacement(),
		setAdmin,
		leaf("disable <user-id>", "admin.user-disable", "Disable a user; their sessions and keys close", exact(1),
			func(_ *cobra.Command, args []string) error {
				if err := a.confirm("Disable user " + args[0] + "? Their sessions and API keys stop working; their orgs stay."); err != nil {
					return err
				}
				_, err := a.call(POST, "/admin/users/"+args[0]+"/disable", nil)
				return err
			}),
		leaf("enable <user-id>", "admin.user-enable", "Enable a user; closed sessions and keys stay closed", exact(1),
			func(_ *cobra.Command, args []string) error {
				if err := a.confirm("Enable user " + args[0] + "? Their old sessions and API keys stay revoked."); err != nil {
					return err
				}
				_, err := a.call(POST, "/admin/users/"+args[0]+"/enable", nil)
				return err
			}),
		leaf("password <user-id>", "admin.user-password", "Set a user's password", exact(1),
			func(_ *cobra.Command, args []string) error {
				pw, err := a.secret("", "STACKR_NEW_PASSWORD", "New password")
				if err != nil {
					return err
				}
				_, err = a.call(PUT, "/admin/users/"+args[0]+"/password", map[string]string{"password": pw})
				return err
			}),
		leaf("key <name>", "admin.key-mint", "Make an admin key bound to no org; the token is shown once", exact(1),
			func(_ *cobra.Command, args []string) error {
				return a.token(a.call(POST, "/admin/keys", map[string]string{"name": args[0]}))
			}),
		list("host-grants", "admin.host-grants", "List every stack's elevated access and what waits for approval", "/admin/host-grants", "stack_id", "lines", "approved_by", "pending"),
		list("dest-grants", "admin.dest-grants", "List the org backup destinations on a private address and whether they wait for approval", "/admin/dest-grants", "dest_id", "org", "name", "addr", "pending", "approved_by"),
		leaf("dest-grant-approve <dest>", "admin.dest-grants,admin.dest-grant-approve", "Let an org's backup destination reach its private address (id or name)", exact(1),
			func(_ *cobra.Command, args []string) error {
				cur, err := a.find("/admin/dest-grants", "destination", args[0], "dest_id", "name")
				if err != nil {
					return err
				}
				if err := a.confirm("Let " + cell(cur["org"]) + "'s destination " + cell(cur["name"]) + " reach " + cell(cur["addr"]) + " on this server's network?"); err != nil {
					return err
				}
				v, err := a.call(POST, "/admin/dest-grants/"+cell(cur["dest_id"])+"/approve", map[string]string{"addr": cell(cur["addr"])})
				if err != nil {
					return err
				}
				return a.show(v, "dest_id", "name", "addr", "approved_by")
			}),
		leaf("dest-grant-revoke <dest>", "admin.dest-grants,admin.dest-grant-revoke", "Take back an org backup destination's access to its private address (id or name)", exact(1),
			func(_ *cobra.Command, args []string) error {
				cur, err := a.find("/admin/dest-grants", "destination", args[0], "dest_id", "name")
				if err != nil {
					return err
				}
				if err := a.confirm("Revoke " + cell(cur["org"]) + "'s destination " + cell(cur["name"]) + " access to " + cell(cur["addr"]) + "? Its backups wait for approval again."); err != nil {
					return err
				}
				v, err := a.call(POST, "/admin/dest-grants/"+cell(cur["dest_id"])+"/revoke", nil)
				if err != nil {
					return err
				}
				return a.show(v, "dest_id", "name", "addr", "pending")
			}),
		list("images", "admin.images", "List the images stackr knows", "/admin/images", imageCols...),
		a.observeStatus(),
		a.registryAdmin(adminJob(
			"clean",
			"admin.registry-clean",
			"Delete the versions no env runs beyond the newest, then free the disk",
			"/admin/registry/clean",
			"registry cleanup",
			"Clean up the registry now? Pushes pause for a few seconds.",
		)),
		adminJob(
			"image-check",
			"admin.image-check",
			"Check every image for a newer tag; a moved tag writes a release",
			"/admin/image-check",
			"image check",
			"",
		),
		leaf("version", "admin.version", "Show the server's version", exact(0), func(*cobra.Command, []string) error {
			v, err := a.call(GET, "/admin/version", nil)
			if err != nil {
				return err
			}
			return a.show(v)
		}),
		leaf("upgrade-check", "admin.upgrade-check", "Is there a newer stackr?", exact(0),
			func(*cobra.Command, []string) error {
				v, err := a.call(GET, "/admin/upgrade", nil)
				if err != nil {
					return err
				}
				return a.show(v)
			}),
		upgrade,
		waits(leaf(
			"upgrade-workers",
			"admin.upgrade-workers",
			"Upgrade every worker to this server's version, one at a time",
			exact(0), a.upgradeWorkers,
		)),
		list(
			"panel-backups",
			"admin.panel-backups",
			"List backups of stackr's own database",
			"/admin/panel-backups",
			"id",
			"status",
			"dest",
			"created_at",
			"size_bytes",
			"error",
		),
		panelBackup,
		leaf("proxy-sync", "admin.proxy-sync", "Push the routing table to Caddy again", exact(0),
			func(*cobra.Command, []string) error {
				_, err := a.call(POST, "/admin/proxy/sync", nil)
				return err
			}),
		leaf(
			"setting <key> [value]",
			"admin.setting-get,admin.setting-set",
			"Read or write one server setting",
			atLeast(1),
			func(_ *cobra.Command, args []string) error {
				if len(args) > 2 {
					return usage("setting takes a key and at most one value")
				}
				if len(args) == 1 {
					v, err := a.call(GET, "/admin/settings/"+args[0], nil)
					if err != nil {
						return err
					}
					m, _ := v.(map[string]any)
					return a.show(m["value"])
				}
				_, err := a.callAsk(PUT, "/admin/settings/"+args[0], map[string]any{"value": args[1]})
				return err
			},
		),
		defaults,
		a.adminAudit(),
		a.routes(),
		a.alerts(),
	)
}

// orgSettings is settingsCmd at the org, named settings.
func (a *app) orgSettings() *cobra.Command {
	c := a.settingsCmd("org.get,org.settings", "Show or change the org's settings defaults", atOrg)
	c.Use = "settings"
	return c
}

// knobValue types a --set value for a rung, which is a JSON object: JSON
// when it parses (5, true), a bare word as the string it is. A string knob
// keeps what looks like a number or a bool as text, by the catalogue. (The
// server rung is sent as strings, which the server parses by the same types.)
func (a *app) knobValue(key, v string) (any, error) {
	var x any
	if json.Unmarshal([]byte(v), &x) != nil {
		return v, nil
	}
	if _, ok := x.(string); ok {
		return x, nil
	}
	cat, err := a.call(GET, "/settings", nil)
	if err != nil {
		return nil, err
	}
	ks, _ := cat.([]any)
	for _, k := range ks {
		if m, _ := k.(map[string]any); m["key"] == key && m["type"] == "string" {
			return v, nil
		}
	}
	return x, nil
}

// settingsCmd is `defaults` at a stack or env: the rung is a JSON object,
// read from getPath's "settings" and written whole to putPath; --set and
// --clear change only the knobs named.
func (a *app) settingsCmd(op, short string, lv level) *cobra.Command {
	var set, clear []string
	c := leaf("defaults", op, short, exact(0), func(c *cobra.Command, _ []string) error {
		p, err := a.path(c, lv, "")
		if err != nil {
			return err
		}
		v, err := a.call(GET, p, nil)
		if err != nil {
			return err
		}
		m, _ := v.(map[string]any)
		rung := map[string]any{}
		if s, _ := m["settings"].(string); s != "" {
			if err := json.Unmarshal([]byte(s), &rung); err != nil {
				return errors.New("the stored settings are not an object: " + s)
			}
		}
		if len(set)+len(clear) == 0 {
			return a.show(rung)
		}
		for _, s := range set {
			k, v, err := kv(s)
			if err != nil {
				return err
			}
			x, err := a.knobValue(k, v)
			if err != nil {
				return err
			}
			rung[k] = x
		}
		for _, k := range clear {
			delete(rung, k)
		}
		_, err = a.call(PUT, p+"/settings", rung)
		return err
	})
	c.Flags().StringArrayVar(&set, "set", nil, "knob=value (stkr knobs lists them)")
	c.Flags().StringArrayVar(&clear, "clear", nil, "give a knob back to the level above")
	return c
}

// str is v as a string, "" when it is not one.
func str(v any) string {
	s, _ := v.(string)
	return s
}

// errTail is what ends a failed job's log with its error: nothing when the
// trimmed log already ends with it, else a line break (if the log stops
// mid-line) and "error: <e>".
func errTail(log, e string) string {
	e = strings.TrimSpace(e)
	if e == "" || strings.HasSuffix(strings.TrimSpace(log), e) {
		return ""
	}
	if log != "" && !strings.HasSuffix(log, "\n") {
		return "\nerror: " + e + "\n"
	}
	return "error: " + e + "\n"
}

// Polling the server's version after an upgrade; vars so a test can shrink them.
var (
	versionPoll    = 2 * time.Second
	versionPollCap = 3 * time.Minute
)

// upgradeWorkers follows the rollout the panel queued at boot if one is
// already active. The API still refuses to queue a duplicate.
func (a *app) upgradeWorkers(c *cobra.Command, _ []string) error {
	noWait, _ := c.Flags().GetBool("no-wait")
	j, err := a.call(POST, "/admin/upgrade/workers", nil)
	if noWait {
		if err != nil {
			return err
		}
		return a.show(j, "id", "kind", "state")
	}
	if err != nil {
		var conflict *apiErr
		if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
			return err
		}
		id, ok := strings.CutPrefix(conflict.location, "/api/v1/admin/jobs/")
		parsed, parseErr := uuid.Parse(id)
		if !ok || parseErr != nil || parsed.String() != id {
			return err
		}
		j = map[string]any{"id": id}
	}
	return a.followJob("/admin", j, "worker upgrade", true)
}

// awaitVersion polls GET /admin/version until it reports tag. The panel is
// down while it restarts, so a failed call is just another wait.
func (a *app) awaitVersion(tag string) error {
	deadline := time.Now().Add(versionPollCap)
	for {
		if err := a.ctx.Err(); err != nil {
			return err
		}
		if v, err := a.call(GET, "/admin/version", nil); err == nil && cell(asMap(v)["version"]) == tag {
			if !a.json {
				a.say("stackr is now %s", tag)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the upgrade job is done but the server does not report %s yet; check stkr admin version", tag)
		}
		select {
		case <-a.ctx.Done():
			return a.ctx.Err()
		case <-time.After(versionPoll):
		}
	}
}
