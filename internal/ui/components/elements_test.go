package components

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The custom-element whitelist (docs/rewrite/tasks/step-6.md, ui-plan §3):
// one TS file per tag with its line budget, nothing else. Adding a tag is a
// plan item, not a build decision.
var elements = map[string]int{
	"confirm-dialog":  150,
	"fill-from":       150, // a guide line shows what a field holds while it passes the pattern, else a fallback
	"flash-toast":     150,
	"graph-canvas":    480, // the world layer, its dot grid, the label backings and touch pan over cards
	"graph-node":      170, // touch: hold to pick up
	"local-time":      150,
	"log-pane":        150,
	"metric-chart":    275, // its own 24-hour time format (local-time.ts cannot be imported) and round value axes
	"password-toggle": 150,
	"settings-find":   170, // opens nested details on a hit, redraws row heads after an in-row save
	"settings-read":   200, // read mode: rows are facts behind a pencil, edits held (against the stored value) until Apply
	"ref-hint":        150, // the popup over a field and the unknown-reference check
	"save-bar":        225, // the posts in turn, redirecting renames last: each answer redraws the drawer, so the next form is found and refilled
	"show-when":       150, // a field or guide shown while another field holds a value; hidden controls are disabled
	"side-drawer":     245, // dirty state: edited forms, filters and auto-saves skipped, recomputed on a child swap, a refused save keeps its form edited, a discard resets
	"tab-strip":       150,
	"term-pane":       150,
	"theme-toggle":    150,
	"waiting-select":  150,
}

// Page scripts without a tag of their own (plan C of work pack 25-12).
var pageScripts = []string{"live-socket", "wire.gen"}

// The contract each element keeps with its templ wrapper: the attribute,
// event and selector names the source must carry. Session C's templ
// renders against these (step-6.md "Element contract").
var contract = map[string][]string{
	"confirm-dialog": {`"confirmed"`, `"word"`, `"open"`, "[data-open]", "[data-cancel]", "[data-confirm]", "[data-word]", "[data-next]", "[data-back]", "[data-step]"},
	"flash-toast":    {`"kind"`, "htmx:responseError"},
	"graph-canvas": {
		`"selection-changed"`,
		"detail: { ids:",
		`"scale"`,
		`"snap"`,
		`"straight"`,
		`"fan-out"`,
		`"arrows"`,
		`"hover-focus"`,
		`"nooverlap"`,
		`"badges"`,
		`"boundary"`,
		`"legend"`,
		`"focus"`,
		`"selected"`,
		`"lit"`,
		`"data-lit"`,
		`"focusing"`,
		"svg[data-edges] path[data-from]",
		"svg[data-lanes] g[data-from]",
		"dataset.from",
		"dataset.to",
		`"node-id"`,
		"input[data-look]",
		"[data-zoom]",
		".graph-legend, [data-legend]",
		`"data-marquee"`,
		"[data-world]",
		"--s",
	},
	"graph-node": {
		`"node-moved"`,
		`"x"`,
		`"y"`,
		`"w"`,
		`"h"`,
		`"system"`,
		`"static"`,
		`"selected"`,
		`"dragging"`,
		`"snap"`,
		`"divider"`,
		`"nooverlap"`,
		":scope > input[name=${k}]",
		"stopImmediatePropagation",
		"--x",
		"--y",
	},
	"local-time": {`"fmt"`, `"zone"`, "time[datetime]", "dataset.tz", `"since"`},
	"log-pane":   {`"level"`, `"search"`, "[data-lines]", `"sse:reset"`},
	"side-drawer": {
		`"drawer-closed"`,
		`"open"`,
		`"tab"`,
		"#drawer-body",
		"[data-close]",
		"[data-backdrop]",
		"history.replaceState",
		`"drawer"`,
	},
	"term-pane":       {`"url"`, `"resize"`, `"exit"`},
	"metric-chart":    {`"measures"`, `"labels"`, `"unit"`, `"range"`, `"sse:points"`, `"metrics-refill"`, `script[type="application/json"]`, "No data yet."},
	"theme-toggle":    {`"theme"`},
	"password-toggle": {"[data-toggle]", `"aria-pressed"`},
	"ref-hint":        {"[data-refs]", "[data-menu]", "[data-warn]", `"htmx:afterSwap"`},
	"waiting-select":  {"[data-pick]", "[data-all]", "[data-count]", "[data-bulk]"},
	"settings-find": {
		`"open"`,
		`"toggle"`,
		`"name"`,
		"history.replaceState",
		"details[data-acc]",
		"[data-acc-title]",
		"[data-field]",
		"data-changed",
		"[data-find]",
		"[data-only-changed]",
		"[data-find-status]",
		"[data-find-skip]",
		"[data-acc-refresh]",
		"htmx:afterRequest",
	},
}

func TestElementWhitelist(t *testing.T) {
	files, err := filepath.Glob("../../../ui/ts/*.ts")
	if err != nil {
		t.Fatal(err)
	}
	files = slices.DeleteFunc(files, func(f string) bool {
		return slices.Contains(pageScripts, strings.TrimSuffix(filepath.Base(f), ".ts"))
	})
	var got []string
	for _, f := range files {
		got = append(got, strings.TrimSuffix(filepath.Base(f), ".ts"))
	}
	want := slices.Sorted(maps.Keys(elements))
	if !slices.Equal(got, want) {
		t.Fatalf("ui/ts holds %v, the whitelist is %v", got, want)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		tag := strings.TrimSuffix(filepath.Base(f), ".ts")
		if n := strings.Count(src, "\n"); n >= elements[tag] {
			t.Errorf("%s: %d lines, the budget is under %d", f, n, elements[tag])
		}
		for _, banned := range []string{
			"import ",
			"import(",
			"fetch(",
			"XMLHttpRequest",
			"attachShadow",
			"innerHTML",
			"outerHTML",
			"eval(",
		} {
			if strings.Contains(src, banned) {
				t.Errorf("%s contains %q", f, banned)
			}
		}
		if strings.Count(src, "customElements.define(") != 1 ||
			!strings.Contains(src, `customElements.define("`+tag+`"`) {
			t.Errorf("%s must define exactly one tag, %q", f, tag)
		}
		for _, name := range contract[tag] {
			if !strings.Contains(src, name) {
				t.Errorf("%s: contract name %q is missing", f, name)
			}
		}
	}
}

// Every element in ui/ts is loaded by some page: a script nobody loads never
// runs, whatever its own test says.
func TestEveryElementIsLoaded(t *testing.T) {
	files, _ := filepath.Glob("../../../ui/ts/*.ts")
	var templs []string
	if err := filepath.WalkDir("..", func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".templ") {
			b, _ := os.ReadFile(p)
			templs = append(templs, string(b))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(templs, "\n")
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".ts")
		if name == "theme-toggle" { // nothing draws it yet
			continue
		}
		if !strings.Contains(all, `"js/elements/`+name+`.js"`) {
			t.Errorf("no templ loads js/elements/%s.js", name)
		}
	}
}
