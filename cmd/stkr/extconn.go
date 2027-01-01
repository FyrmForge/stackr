package main

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
)

var installCols = []string{"id", "label", "version", "node", "running", "connections", "digest"}

// installVerbs are the verbs on installed connectors of one level: the
// server's (`stkr server connectors`, admin; base /admin/connector-installs,
// ops admin.xconn-*) or an org's (`stkr org connectors`, owner; ops xconn.*).
// An install is an outside connector that stackr runs as a container.
func (a *app) installVerbs(server bool, base func(c *cobra.Command) (string, error)) []*cobra.Command {
	op := func(name string) string {
		if server {
			return "admin.xconn-" + name
		}
		return "xconn." + name
	}
	var user, upUser, node, list string
	var installPublic, updatePublic []string
	var memory int
	var cpu float64
	login := func(user string) (string, string, error) {
		if user == "" {
			return "", "", nil
		}
		pass, err := a.secret("", "STACKR_REGISTRY_PASSWORD", "Registry password for "+user)
		return user, pass, err
	}
	const userHelp = "registry user, for a private image (the password: STACKR_REGISTRY_PASSWORD or a prompt)"

	install := leaf("install <image>", op("plan")+","+op("install"),
		"Install a connector from an image: shows what it asks for, then installs it", exact(1),
		func(c *cobra.Command, args []string) error {
			b, err := base(c)
			if err != nil {
				return err
			}
			u, pass, err := login(user)
			if err != nil {
				return err
			}
			req := map[string]any{"image": args[0], "user": u, "password": pass}
			if list != "" {
				req["list"] = list
			}
			v, err := a.call(POST, b+"/plan", req)
			if err != nil {
				return err
			}
			plan := asMap(v)
			a.sayReview(plan)
			approved, err := connectorApprovals(plan, installPublic)
			if err != nil {
				return err
			}
			if err := a.confirm("Install " + cell(plan["label"]) + " " + cell(plan["version"]) + "?"); err != nil {
				return err
			}
			if node != "" {
				if node, err = a.installNode(plan, node); err != nil {
					return err
				}
			}
			// a catalog name installs the plan's image, not the name typed: a list
			// that changed since the review cannot swap the image in between. The
			// alias "tailscale" stays as typed; the server picks its own connector.
			image := args[0]
			if planned, _ := plan["image"].(string); planned != "" && args[0] != "tailscale" {
				image = planned
			}
			body := map[string]any{
				"image": image, "source": args[0], "digest": plan["digest"], "approved": approved, "user": u, "password": pass,
			}
			if list != "" {
				body["list"] = list
			}
			if node != "" {
				body["node_id"] = node
			}
			if memory > 0 {
				body["memory_mb"] = memory
			}
			if cpu > 0 {
				body["cpu"] = cpu
			}
			if len(asList(plan["lifecycle"])) == 0 {
				a.say("Installing. This waits up to a minute for it to answer.")
			}
			v, err = a.call(POST, b, body)
			if err != nil {
				return err
			}
			return a.showConnectorInstall(v)
		})
	install.Flags().StringVar(&user, "user", "", userHelp)
	install.Flags().StringVar(&node, "node", "", "the node it runs on, by name or id (default: the controller)")
	install.Flags().IntVar(&memory, "memory", 0, "memory limit in MB (default: what the connector asks for)")
	install.Flags().Float64Var(&cpu, "cpu", 0, "CPU limit in cores (default: what the connector asks for)")
	install.Flags().StringSliceVar(&installPublic, "approve-public-internet", nil, connectorPublicHelp)
	install.Flags().StringVar(&list, "list", "", "the connector list to take a name from, by name or id (needed when two lists have it)")

	ls := leaf("installs", op("list"), "List the installed connectors", exact(0),
		func(c *cobra.Command, _ []string) error {
			b, err := base(c)
			if err != nil {
				return err
			}
			v, err := a.call(GET, b, nil)
			if err != nil {
				return err
			}
			if err := a.show(v, installCols...); err != nil || a.json {
				return err
			}
			for _, x := range asList(v) {
				a.sayCatalogMatch(asMap(x))
			}
			return nil
		})

	inspect := leaf("inspect <install>", op("show"), "Show an installed connector: status, node, limits, permissions", exact(1),
		func(c *cobra.Command, args []string) error {
			b, err := base(c)
			if err != nil {
				return err
			}
			v, err := a.call(GET, b+"/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			if a.json {
				return a.show(v)
			}
			m := asMap(v)
			a.say("%s %s on %s: %s", cell(m["label"]), cell(m["version"]), cell(m["node"]), cell(m["status"]))
			if src, _ := m["source"].(string); src != "" {
				a.say("source %s", plainText(src))
			}
			a.say("image %s", cell(m["digest"]))
			a.say("limits %v MB, %v CPU; %s", cell(m["memory_mb"]), cell(m["cpu"]), plural(int(num(m["connections"])), "connection", "connections"))
			a.sayCatalogMatch(m)
			for _, p := range asList(m["permissions"]) {
				pm := asMap(p)
				a.say("  may %s: %s", cell(pm["name"]), cell(pm["reason"]))
			}
			for _, p := range asList(m["problems"]) {
				pm := asMap(p)
				a.say("  warning: %s", cell(pm["message"]))
			}
			a.sayConnectorLifecycle(asMap(m["lifecycle"]))
			if outcome := asMap(m["last_lifecycle"]); outcome != nil {
				a.say("%s", plainText(cell(outcome["message"])))
			}
			return nil
		})

	update := leaf("update <install> [image]", op("update-plan")+","+op("update")+","+op("show"),
		"Move an installed connector to a new image, or to the update its connector list offers: shows what changes, then updates it", cobra.RangeArgs(1, 2),
		func(c *cobra.Command, args []string) error {
			b, err := base(c)
			if err != nil {
				return err
			}
			u, pass, err := login(upUser)
			if err != nil {
				return err
			}
			id := url.PathEscape(args[0])
			image := ""
			if len(args) == 2 {
				image = args[1]
			} else {
				v, err := a.call(GET, b+"/"+id, nil)
				if err != nil {
					return err
				}
				image, _ = asMap(asMap(v)["catalog"])["update_image"].(string)
				if image == "" {
					a.say("No update is listed for %s.", args[0])
					return nil
				}
			}
			v, err := a.call(POST, b+"/"+id+"/update-plan", map[string]any{"image": image, "user": u, "password": pass})
			if err != nil {
				return err
			}
			plan := asMap(v)
			a.sayReview(plan)
			a.sayChange(asMap(plan["change"]))
			approved, err := connectorApprovals(plan, updatePublic)
			if err != nil {
				return err
			}
			if err := a.confirm("Update to " + cell(plan["version"]) + "? The token is replaced and it restarts."); err != nil {
				return err
			}
			body := map[string]any{
				"image": image, "digest": plan["digest"], "approved": approved, "user": u, "password": pass,
			}
			if rev, _ := plan["settings_revision"].(string); rev != "" {
				body["settings_revision"] = rev
			} else if len(asList(plan["lifecycle"])) != 0 {
				return fmt.Errorf("the update plan did not include a settings revision")
			} else {
				a.say("Updating. This waits up to a minute for it to answer.")
			}
			v, err = a.call(POST, b+"/"+id+"/update", body)
			if err != nil {
				return err
			}
			return a.showConnectorInstall(v)
		})
	update.Flags().StringVar(&upUser, "user", "", userHelp)
	update.Flags().StringSliceVar(&updatePublic, "approve-public-internet", nil, connectorPublicHelp)

	move := leaf("move <install> <node>", op("nodes")+","+op("move"), "Run an installed connector on another node (name or id)", exact(2),
		func(c *cobra.Command, args []string) error {
			b, err := base(c)
			if err != nil {
				return err
			}
			id := url.PathEscape(args[0])
			v, err := a.call(GET, b+"/nodes?install="+id, nil)
			if err != nil {
				return err
			}
			to, err := a.installNode(map[string]any{"nodes": v}, args[1])
			if err != nil {
				return err
			}
			v, err = a.call(PUT, b+"/"+id+"/node", map[string]any{"node_id": to})
			if err != nil {
				return err
			}
			return a.show(v, installCols...)
		})

	var mem int
	var cores float64
	limits := leaf("limits <install>", op("limits"), "Set an installed connector's memory (MB) and CPU (cores)", exact(1),
		func(c *cobra.Command, args []string) error {
			if mem <= 0 || cores <= 0 {
				return usage("give both --memory (MB) and --cpu (cores)")
			}
			b, err := base(c)
			if err != nil {
				return err
			}
			v, err := a.call(PUT, b+"/"+url.PathEscape(args[0])+"/limits", map[string]any{"memory_mb": mem, "cpu": cores})
			if err != nil {
				return err
			}
			return a.show(v, installCols...)
		})
	limits.Flags().IntVar(&mem, "memory", 0, "memory limit in MB")
	limits.Flags().Float64Var(&cores, "cpu", 0, "CPU limit in cores")

	cmds := append([]*cobra.Command{install, ls, inspect, update, move, limits, a.catalogSearchVerb(server, base)}, a.connectorLifecycleVerbs(base, op)...)
	if !server {
		return cmds
	}
	ts := leaf("tailscale", "admin.tailscale", "Show the Tailscale connector: status, access rules and the Headscale records file", exact(0),
		func(c *cobra.Command, args []string) error {
			v, err := a.call(GET, "/admin/tailscale", nil)
			if err != nil {
				return err
			}
			if err := a.show(v, "installable", "installed", "connected", "mode", "phase", "tailnet_ip", "listener", "listener_ok", "dns_in_sync"); err != nil || a.json {
				return err
			}
			m := asMap(v)
			if s := cell(m["snippet"]); s != "" && s != "n/a" {
				a.say("\nAccess rules:\n%s", s)
			}
			if h := asMap(m["headscale"]); len(h) > 0 {
				a.say("\nHeadscale records (dns.extra_records_path), hash %s, applied: %s:\n%s", cell(h["hash"]), cell(h["applied"]), cell(h["file"]))
				if ch := cell(h["check"]); ch != "" && ch != "n/a" {
					a.say("Check from a client: %s", ch)
				}
			}
			return nil
		})
	applied := leaf("tailscale-applied <hash>", "admin.tailscale-applied", "Say the Headscale records file with this hash is in place", exact(1),
		func(c *cobra.Command, args []string) error {
			_, err := a.call(POST, "/admin/tailscale/headscale-applied", map[string]any{"hash": args[0]})
			return err
		})
	return append(cmds, ts, applied)
}

// installNode is the id of the node a person named by name or id, from the
// nodes a plan or the nodes call listed; one that is not offered is a usage
// error naming those that are.
func (a *app) installNode(plan map[string]any, want string) (string, error) {
	var names []string
	for _, n := range asList(plan["nodes"]) {
		nm := asMap(n)
		if cell(nm["id"]) == want || cell(nm["name"]) == want {
			if why := cell(nm["why"]); why != "(none)" {
				return "", fmt.Errorf("%s cannot run it now: %s", want, why)
			}
			return cell(nm["id"]), nil
		}
		names = append(names, cell(nm["name"]))
	}
	return "", usage("no node %q to run it on; the choices are: %s", want, strings.Join(names, ", "))
}

// sayReview prints what a plan shows: who it is, what it does, what it asks
// for, what it wants to reach, what will run.
func (a *app) sayReview(p map[string]any) {
	a.say("%s %s (%s)", cell(p["label"]), cell(p["version"]), cell(p["name"]))
	if h := cell(p["hint"]); h != "(none)" {
		a.say("  %s", h)
	}
	for _, j := range asList(p["jobs"]) {
		a.say("  does: %s", cell(asMap(j)["words"]))
	}
	if ps := asList(p["permissions"]); len(ps) == 0 {
		a.say("  asks for no permissions")
	} else {
		for _, x := range ps {
			pm := asMap(x)
			flag := ""
			if pm["dangerous"] == true {
				flag = " (dangerous)"
			}
			a.say("  asks for %s%s: %s", cell(pm["name"]), flag, cell(pm["words"]))
			a.say("    its reason: %s", cell(pm["reason"]))
		}
	}
	for _, x := range asList(p["hosts"]) {
		h := asMap(x)
		a.say("  wants to reach %s: %s", cell(h["host"]), cell(h["reason"]))
	}
	if p["stackr_proxy"] == true {
		a.say("  wants to reach stackr's private listener, which serves the private sites of every org")
	}
	if len(asList(p["hosts"])) > 0 {
		a.say("  stackr does not hold it to those hosts yet")
	}
	if p["sees_provider_logins"] == true {
		a.say("  it will see the provider logins of every org its connections are shared with")
	}
	a.say("  runs %s, %v MB, %v CPU", cell(p["image"]), cell(p["memory_mb"]), cell(p["cpu"]))
	var ok []string
	for _, n := range asList(p["nodes"]) {
		nm := asMap(n)
		if cell(nm["why"]) != "(none)" {
			continue
		}
		name := cell(nm["name"])
		if nm["default"] == true {
			name += " (default)"
		}
		ok = append(ok, name)
	}
	if len(ok) > 0 {
		a.say("  nodes: %s", strings.Join(ok, ", "))
	}
	for _, item := range asList(p["lifecycle"]) {
		stage := asMap(item)
		if stage["declared"] != true {
			continue
		}
		a.say("  lifecycle stage %s", plainText(cell(stage["stage"])))
		a.sayConnectorSteps(stage)
	}
}

// sayChange prints what an update changes.
func (a *app) sayChange(c map[string]any) {
	if c == nil {
		return
	}
	a.say("Update: %s to %s", cell(c["version_from"]), cell(c["version_to"]))
	for _, p := range asList(c["permissions_added"]) {
		a.say("  now asks for %s: %s", cell(asMap(p)["name"]), cell(asMap(p)["reason"]))
	}
	for _, p := range asList(c["permissions_removed"]) {
		a.say("  no longer asks for %s", cell(asMap(p)["name"]))
	}
	for _, h := range asList(c["hosts_added"]) {
		a.say("  now wants to reach %s", cell(asMap(h)["host"]))
	}
	for _, h := range asList(c["hosts_removed"]) {
		a.say("  no longer reaches %s", cell(asMap(h)["host"]))
	}
	if c["limits_changed"] == true {
		a.say("  it asks for %v MB and %v CPU (was %v MB, %v CPU); your limits stay as they are",
			cell(c["memory_to_mb"]), cell(c["cpu_to"]), cell(c["memory_from_mb"]), cell(c["cpu_from"]))
	}
}

// plainText drops control characters, so text a connector's author or an
// admin typed cannot move the cursor or recolour the terminal.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
