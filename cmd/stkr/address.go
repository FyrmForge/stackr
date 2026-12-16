package main

import (
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

var addressCols = []string{"id", "old", "new", "state", "why", "moved", "not_moved", "done_at"}

// serverAddress is `stkr server address`: the public address changes the
// server saw, and the two verbs that act on one.
func (a *app) serverAddress() *cobra.Command {
	c := leaf("address", "admin.address-changes", "List the server's public address changes (admin)", exact(0),
		func(*cobra.Command, []string) error {
			v, err := a.call(GET, "/admin/address-changes", nil)
			if err != nil {
				return err
			}
			if !a.json {
				for _, r := range asList(v) { // done, but by the admin's no: nothing moved
					if m := asMap(r); m["dismissed"] == true {
						m["state"] = "dismissed"
					}
				}
			}
			return a.show(v, addressCols...)
		})
	c.Long = "When a node's public address changes, stackr moves the DNS records that pointed at the old one.\n" +
		"A change waits for you when only one source found the new address or the new address does not answer; the why column says which.\n" +
		"The state is moving, partly (some domains moved, one could not be updated), failed (nothing could be done), waits_you, waits_node, done or dismissed. A failed update is tried again every 5 minutes. A change cannot be dismissed while it is moving."
	c.AddCommand(
		leaf("move-now <id>", "admin.address-move-now", "Let a change that waits for you go", exact(1),
			func(_ *cobra.Command, args []string) error {
				if _, err := a.call(POST, "/admin/address-changes/"+url.PathEscape(args[0])+"/move-now", nil); err != nil {
					return err
				}
				a.say("%s: records are being updated, see: stkr server address", args[0])
				return nil
			}),
		leaf("dismiss <id>", "admin.address-dismiss", "Drop a change; its records stay where they are", exact(1),
			func(_ *cobra.Command, args []string) error {
				if _, err := a.call(POST, "/admin/address-changes/"+url.PathEscape(args[0])+"/dismiss", nil); err != nil {
					return err
				}
				a.say("%s: dismissed", args[0])
				return nil
			}),
		leaf("keep-typed <node>", "admin.node-address-keep", "Say a node's typed address is meant (also when the internet sees another, e.g. a load balancer)", exact(1),
			func(_ *cobra.Command, args []string) error {
				if _, err := a.call(POST, "/admin/nodes/"+url.PathEscape(args[0])+"/keep-address", nil); err != nil {
					return err
				}
				a.say("%s: its typed address is kept", args[0])
				return nil
			}),
	)
	c.Example = "  stkr server address\n  stkr server address move-now 7c1e0c1a"
	return c
}

// confirmAutomatic shows what switching a node from its typed address to
// Automatic moves and asks first. Nothing typed, or nothing to show, asks
// nothing. Without force, a node that is not watched asks nothing either:
// clearing its typed address leaves it Off.
func (a *app) confirmAutomatic(node string, force bool) error {
	v, err := a.call(GET, "/admin/nodes/"+url.PathEscape(node)+"/address-plan", nil)
	if err != nil {
		return err
	}
	p := asMap(v)
	typed, found := cell(p["typed"]), p["found"]
	if typed == "(none)" || (!force && p["watched"] == false) {
		return nil
	}
	moved := 0
	for _, z := range asList(p["zones"]) {
		for _, r := range asList(asMap(z)["records"]) {
			moved++
			a.say("moves  %s %s%s  (%s)", cell(asMap(r)["type"]), cell(asMap(r)["host"]), foreignMark(asMap(r)), cell(asMap(z)["zone"]))
		}
	}
	for _, r := range asList(p["left"]) {
		a.say("stays  %s %s  (outside what stackr manages)", cell(asMap(r)["type"]), cell(asMap(r)["host"]))
	}
	for _, f := range asList(p["files"]) {
		a.say("stays  %s  (declared in a stack file; edit the file)", cell(f))
	}
	for _, z := range asList(p["unread"]) {
		a.say("could not read zone %s: its records are not listed", cell(z))
	}
	others := strs(p["others"])
	if len(others) > 0 {
		a.say("Records at %s move too.", strings.Join(others, ", "))
	}
	left := len(asList(p["left"])) + len(asList(p["files"]))
	if moved == 0 && left == 0 && len(others) == 0 && found != nil && found != "" {
		return nil
	}
	stay, move := "stay", "move"
	if moved == 1 {
		stay, move = "stays", "moves"
	}
	q := "Switch " + cell(p["node"]) + " to Automatic? "
	if found == nil || found == "" {
		q += "No address has been found yet, so " + plural(moved, "record", "records") + " pointing at " + typed + " " + stay + " there until a new address is found and answers, or you confirm it."
	} else {
		q += plural(moved, "record", "records") + " pointing at " + typed + " " + move + " to " + cell(found) + " once it answers from outside, or when you confirm it."
	}
	return a.confirm(q)
}

func foreignMark(r map[string]any) string {
	if r["foreign"] == true {
		return " (not made by stackr)"
	}
	return ""
}
