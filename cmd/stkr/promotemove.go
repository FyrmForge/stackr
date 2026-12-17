package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// sayMoves prints each move a plan lists and returns their paths, exactly the
// ones --move sends.
func (a *app) sayMoves(moves []any) []string {
	var paths []string
	for _, x := range moves {
		m := asMap(x)
		path := cell(m["path"])
		paths = append(paths, path)
		if a.json {
			continue
		}
		data := plural(int(num(m["volumes"])), "volume", "volumes")
		if b := num(m["bytes"]); b >= 0 && num(m["volumes"]) > 0 {
			data += ", " + gb(b)
		}
		a.say("move   %s: %s to %s, stops for %s, %s", path, cell(m["from"]), cell(m["to"]), cell(m["downtime"]), data)
		for _, w := range asList(m["warnings"]) {
			_, _ = fmt.Fprintf(a.errw, "warning: %s\n", cell(w))
		}
	}
	return paths
}

// followMoves prints each move's steps until the promote starts, and stops
// with the reason when a move did not finish.
func (a *app) followMoves(p, release string) error {
	said := map[string]string{}
	for {
		v, err := a.call(GET, p+"/promote-move/"+release, nil)
		if err != nil {
			return err
		}
		m := asMap(v)
		for _, x := range asList(m["envs"]) {
			e := asMap(x)
			line := cell(e["state"])
			if n := int(num(e["steps"])); n > 0 {
				line = fmt.Sprintf("%s, step %d of %d", line, int(num(e["step"])), n)
			}
			if !a.json && said[cell(e["path"])] != line {
				said[cell(e["path"])] = line
				a.say("move   %s to %s: %s", cell(e["path"]), cell(e["target"]), line)
			}
		}
		switch cell(m["state"]) {
		case "failed":
			also := ""
			for _, x := range asList(m["envs"]) {
				if e := asMap(x); cell(e["state"]) == "done" {
					also += fmt.Sprintf(" %s already moved and runs on %s.", cell(e["path"]), cell(e["target"]))
				}
			}
			if f, _ := m["failed"].(string); f != "" { // cell() reads a missing one as "(none)"
				return fmt.Errorf("%s did not move, so nothing was promoted: %s.%s Run the same command again to retry", f, strings.TrimRight(cell(m["reason"]), ". "), also)
			}
			if m["moves_stopped"] == true {
				return fmt.Errorf("nothing was promoted, a move was cut off.%s Run the same command again", also)
			}
			return fmt.Errorf("the promote failed: %s", cell(m["reason"]))
		case "promoting", "done":
			return nil
		}
		time.Sleep(2 * time.Second)
	}
}

// moveCmd is `stkr move`: the ways out of a move that did not finish.
func (a *app) moveCmd() *cobra.Command {
	var retry, oldCopy bool
	var confirm string
	c := waits(leaf("move", "env.move-retry,env.copy-back,env.move-old-copy",
		"Try a move that did not finish again, or start the old copy of a failed one (owner)", exact(0),
		a.at(atEnv, func(c *cobra.Command, p string, _ []string) error {
			if retry == oldCopy {
				return usage("pass --retry or --start-old-copy")
			}
			if retry {
				return a.orgJob(c, POST, p+"/move/retry", nil, "move")
			}
			v, err := a.call(GET, p+"/move/copy-back", nil)
			if err != nil {
				return err
			}
			m := asMap(v)
			if m["held"] != true {
				return fmt.Errorf("%s is not waiting on a copy back", last(p))
			}
			if cell(m["since"]) != "" {
				a.say("Changes made on the new placement since %s are lost.", cell(m["since"]))
			}
			word, err := a.typedWord(confirm, last(p), "Start the old copy of "+last(p)+"? The new placement's data is not copied back.")
			if err != nil {
				return err
			}
			return a.orgJob(c, POST, p+"/move/old-copy", map[string]string{"confirm": word}, "move")
		})))
	c.Example = "  stkr move --stack shop --env prod --retry\n  stkr move --stack shop --env prod --start-old-copy"
	c.Flags().BoolVar(&retry, "retry", false, "take the move up again")
	c.Flags().BoolVar(&oldCopy, "start-old-copy", false, "start the env from the old placement's data; -y does not answer it")
	c.Flags().StringVar(&confirm, "confirm", "", "with --start-old-copy: the env's slug, to skip the prompt")
	return scoped(c, false)
}
