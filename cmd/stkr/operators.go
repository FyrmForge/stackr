package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
)

// operatorFileMax is the largest operator file the CLI reads; the server
// refuses anything bigger with the same limit.
const operatorFileMax = 64 << 10

var operatorCols = []string{"name", "label", "version", "revision", "all_orgs", "org_ids"}

// serverOperators is `stkr server operators`: the engines defined by an operator
// file, and who may use them (admin).
func (a *app) serverOperators() *cobra.Command {
	var orgs []string
	var all bool
	ls := leaf("list", "admin.operator-list", "List the imported operators, their revision and who may use them", exact(0),
		func(*cobra.Command, []string) error {
			v, err := a.call(GET, "/admin/operators", nil)
			if err != nil {
				return err
			}
			return a.show(v, operatorCols...)
		})
	var revision int
	show := leaf("show <name>", "admin.operator-show", "Show an operator's file, its revisions and the instances that run each", exact(1),
		func(_ *cobra.Command, args []string) error {
			p := "/admin/operators/" + url.PathEscape(args[0])
			if revision > 0 {
				p += "?revision=" + strconv.Itoa(revision)
			}
			v, err := a.call(GET, p, nil)
			if err != nil {
				return err
			}
			m := asMap(v)
			a.sayOperatorDetail(m)
			file := asMap(m["shown"])
			if file == nil {
				file = asMap(m["current"])
			}
			if file == nil {
				a.say("  no file can be read for it")
				return nil
			}
			a.sayOperatorFile(file)
			return nil
		})
	show.Flags().IntVar(&revision, "revision", 0, "show this revision's file (default: the one that runs)")
	imp := leaf("import <file|link|->", "admin.operator-review,admin.operator-import",
		"Import an operator from a file, a link or stdin: shows what it does, then imports it", exact(1), a.operatorRunner(false))
	upd := leaf("update <file|link|->", "admin.operator-review,admin.operator-import",
		"Make an imported operator run a new file: shows what changes, then updates it", exact(1), a.operatorRunner(true))
	share := leaf("share <name>", "admin.operator-share",
		"Set who may use an operator: --org slugs or ids (repeatable), --all-orgs, or neither to stop sharing", exact(1),
		func(_ *cobra.Command, args []string) error {
			switch {
			case all && len(orgs) > 0:
				return usage("--all-orgs shares with every organization; drop --org")
			case all:
				if err := a.confirm("Share operator " + args[0] + " with every organization?"); err != nil {
					return err
				}
			case len(orgs) == 0:
				if err := a.confirm("Stop sharing operator " + args[0] + " with any organization?"); err != nil {
					return err
				}
			}
			v, err := a.call(PUT, "/admin/operators/"+url.PathEscape(args[0])+"/sharing", map[string]any{
				"org_ids": append([]string{}, orgs...),
				"all":     all,
			})
			if err != nil {
				return err
			}
			return a.show(v, operatorCols...)
		})
	share.Flags().StringArrayVar(&orgs, "org", nil, "share with this organization, by slug or id (repeatable)")
	share.Flags().BoolVar(&all, "all-orgs", false, "share with every organization")
	rm := leaf("remove <name>", "admin.operator-remove", "Remove an operator and its revisions; refused while an instance runs one", exact(1),
		func(_ *cobra.Command, args []string) error {
			if err := a.confirm("Remove operator " + args[0] + " and all its revisions?"); err != nil {
				return err
			}
			_, err := a.call(DELETE, "/admin/operators/"+url.PathEscape(args[0]), nil)
			return err
		})
	return noun("operators", "Engines defined by an operator file, and who may use them (admin)", ls, show, imp, upd, share, rm)
}

// operatorRunner reviews a file, prints the whole review, asks, then imports it
// (or, with update, makes it a new revision). The server reads a link; the CLI
// reads a local file or stdin itself.
func (a *app) operatorRunner(update bool) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
		body, err := a.operatorSource(args[0])
		if err != nil {
			return err
		}
		v, err := a.call(POST, "/admin/operators/review", body)
		if err != nil {
			return operatorErr(err)
		}
		rv := asMap(v)
		name, version := showText(cell(rv["name"])), showText(cell(rv["version"]))
		cur := num(rv["current_revision"])
		if !update && cur > 0 {
			return fmt.Errorf("%s already exists: use update to make it run this file", name)
		}
		if update && cur == 0 {
			return fmt.Errorf("%s is not imported yet: import it first", name)
		}
		a.sayOperatorReview(rv)
		q := "Import " + name + " " + version + "?"
		if update {
			q = "Update " + name + " to " + version + "? Instances keep the revision they run; new ones use this one."
		}
		if err := a.confirm(q); err != nil {
			return err
		}
		out, err := a.call(POST, "/admin/operators", map[string]any{
			"yaml": rv["yaml"], "hash": rv["hash"], "digest": rv["digest"], "source": rv["source"], "update": update,
			"current_revision": cur,
		})
		if err != nil {
			return operatorErr(err)
		}
		return a.show(out, operatorCols...)
	}
}

// operatorErr words a refused operator file for the command line. request puts
// tile flag names on a refused field (--volumes, --yaml); those flags do not set
// a file, so the field is named as the API named it. A refusal about the whole
// file, named yaml or link, is its reason alone.
func operatorErr(err error) error {
	var e *apiErr
	if !errors.As(err, &e) || e.Field == "" {
		return err
	}
	if f := fieldFlags()[e.Field]; f != "" {
		e.Msg = e.Field + ": " + strings.TrimPrefix(e.Msg, "--"+f+": ")
	}
	if e.Field == "yaml" || e.Field == "link" {
		e.Msg = strings.TrimPrefix(e.Msg, e.Field+": ")
	}
	return err
}

// operatorSource is the request body for a review: a link, or the text of a
// local file or of stdin.
func (a *app) operatorSource(src string) (map[string]any, error) {
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return map[string]any{"link": src}, nil
	}
	var r io.Reader = a.in
	if src != "-" {
		f, err := os.Open(src)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, operatorFileMax+1))
	if err != nil {
		return nil, err
	}
	if len(b) > operatorFileMax {
		return nil, usage("the file is larger than %d KB", operatorFileMax>>10)
	}
	return map[string]any{"yaml": string(b), "source": "cli"}, nil
}

// sayOperatorReview prints a review as plain text: what the file runs, each
// action in full, what it is given, the warnings and what changes.
func (a *app) sayOperatorReview(rv map[string]any) {
	a.sayOperatorFile(rv)
	if cur := num(rv["current_revision"]); cur > 0 {
		a.say("  changes from revision %v:", cur)
		for _, c := range asList(rv["changes"]) {
			a.say("    %s", showText(cell(c)))
		}
	}
}

// sayOperatorFile prints one file in full: the same text for a review and for
// show, without the changes.
func (a *app) sayOperatorFile(rv map[string]any) {
	a.say("%s %s (%s)", showText(cell(rv["label"])), showText(cell(rv["version"])), showText(cell(rv["name"])))
	if d := cell(rv["description"]); d != "(none)" {
		a.say("  %s", showText(d))
	}
	a.say("  image: %s", showText(cell(rv["image"])))
	a.say("  pinned to: %s", showText(cell(rv["pinned"])))
	a.say("  port %v, restart %s", num(rv["port"]), showText(cell(rv["restart"])))
	a.say("  volumes: %s", joinText(asList(rv["volumes"])))
	if env := asList(rv["env"]); len(env) == 0 {
		a.say("  env: none")
	} else {
		a.say("  env:")
		for _, e := range env {
			a.say("    %s=%s", showText(cell(asMap(e)["name"])), showText(cell(asMap(e)["value"])))
		}
	}
	if s := asMap(rv["start"]); s == nil {
		a.say("  start: the image's own entrypoint and command")
	} else {
		a.sayRun("start", s)
	}
	for _, x := range asList(rv["actions"]) {
		a.sayRun("", asMap(x))
	}
	for _, x := range asList(rv["outputs"]) {
		o := asMap(x)
		secret := ""
		if o["secret"] == true {
			secret = " (secret)"
		}
		a.say("  output %s: %s%s", showText(cell(o["name"])), showText(cell(o["template"])), secret)
	}
	sl := asMap(rv["slices"])
	if sl["numbered"] == true {
		a.say("  slices: %s, slots %v to %v", showText(cell(sl["noun"])), num(sl["first"]), num(sl["last"]))
	} else {
		a.say("  slices: %s, no slot numbers", showText(cell(sl["noun"])))
	}
	if note := cell(sl["note"]); note != "(none)" {
		a.say("  Note to users: %s", showText(note))
	}
	for _, w := range asList(rv["warnings"]) {
		a.say("  warning: %s", showText(cell(w)))
	}
	if src := cell(rv["source"]); src != "(none)" {
		a.say("  from %s", sourceWords(src))
	}
	a.say("  hash: %s", showText(cell(rv["hash"])))
}

// sourceWords says where a file came from: a text source in words, a link as it
// is stored (without login or query).
func sourceWords(src string) string {
	switch src {
	case "paste":
		return "a pasted file"
	case "upload":
		return "an uploaded file"
	case "cli":
		return "the CLI"
	}
	return showText(src)
}

// sayRun prints one start or action: its script or command in full, its limit
// and how the password reaches it. name "" takes the action's own name.
func (a *app) sayRun(name string, r map[string]any) {
	if name == "" {
		name = showText(cell(r["name"]))
	}
	how := "command"
	if s := cell(r["script"]); s != "(none)" {
		how = "script"
	}
	extra := ""
	if p := cell(r["password"]); p != "(none)" {
		extra = ", password in " + showText(p)
	}
	timeout := ""
	if t := num(r["timeout_seconds"]); t > 0 {
		timeout = fmt.Sprintf(", %v s", t)
	}
	a.say("  %s (%s%s%s):", showText(name), how, timeout, extra)
	if how == "script" {
		a.sayBlock(cell(r["script"]), "      ")
		return
	}
	var argv []string
	for _, w := range asList(r["command"]) {
		word, _ := w.(string) // a command word is text, and "" is an empty word
		argv = append(argv, showText(word))
	}
	a.say("      %s", quoteWords(argv))
}

// quoteWords is a command's argv as one line, quoted the way the panel quotes
// it (quoteArgs in internal/web/handler/admin/operators.go): a word with a space
// or tab, or an empty word, is in double quotes so the line shows where it ends.
func quoteWords(argv []string) string {
	out := make([]string, 0, len(argv))
	for _, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t") {
			a = `"` + strings.ReplaceAll(a, `"`, `\"`) + `"`
		}
		out = append(out, a)
	}
	return strings.Join(out, " ")
}

// sayOperatorDetail prints an operator with its shares, revisions and users.
func (a *app) sayOperatorDetail(m map[string]any) {
	a.say("%s (%s) %s, revision %v", showText(cell(m["name"])), showText(cell(m["label"])), showText(cell(m["version"])), num(m["revision"]))
	switch {
	case m["all_orgs"] == true:
		a.say("shared with every organization")
	case len(asList(m["org_slugs"])) == 0:
		a.say("not shared with any organization")
	default:
		a.say("shared with orgs: %s", joinText(asList(m["org_slugs"])))
	}
	for _, x := range asList(m["revisions"]) {
		r := asMap(x)
		cur := ""
		if r["current"] == true {
			cur = ", runs now"
		}
		approver := showText(cell(r["approved_by_name"]))
		a.say("revision %v: %s from %s, approved by %s, %v in use%s",
			num(r["number"]), showText(cell(r["version"])), sourceWords(cell(r["source"])), approver, num(r["uses"]), cur)
	}
	for _, x := range asList(m["users"]) {
		u := asMap(x)
		a.say("  used by %s on revision %v", showText(cell(u["path"])), num(u["revision"]))
	}
}

// sayBlock prints text line by line under indent.
func (a *app) sayBlock(text, indent string) {
	for _, line := range strings.Split(strings.TrimRight(showText(text), "\n"), "\n") {
		a.say("%s%s", indent, line)
	}
}

// joinText is the list's entries as one comma separated line, "none" for none.
func joinText(xs []any) string {
	if len(xs) == 0 {
		return "none"
	}
	var s []string
	for _, x := range xs {
		s = append(s, showText(cell(x)))
	}
	return strings.Join(s, ", ")
}

// showText keeps what the terminal should show of text an admin or a file
// wrote: line breaks and tabs stay, every other character that is not printable
// is dropped. That covers control characters and the bidirectional marks that
// would reorder what an admin reads.
func showText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
}
