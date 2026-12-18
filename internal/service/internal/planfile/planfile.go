// Package planfile is what the org file and the server file share: the
// plan's shape (Change, Plan), the approve contract (impact lines, removal
// ticks), the strict YAML decode and the params grammar. A sibling of slug:
// flows and the service import it, it imports no leaf and no flow.
// flow/promote's stack file uses the decode, Entry and CheckParams.
package planfile

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
)

// Change is one line of a plan. Kind is the flow's own vocabulary; Tile
// names the thing the line is about (a stack, a host, a dest).
//
// Impact is the human line for a risky change ("panel moves to X; point DNS
// first"); a plan with any Impact is risky and its approve needs a confirm.
// Optional marks a removal row: the file no longer names something live. It
// applies only when the approver ticks it, by Key, a stable "<kind>:<key>"
// (route:<host>, dest:<name>, domain:<host>, share:<slug>,
// connector-share:<conn>/<org>, org-binding:<slug>).
type Change struct {
	Kind     string `json:"kind"`
	Tile     string `json:"tile,omitempty"`
	Field    string `json:"field,omitempty"`
	Old      string `json:"old,omitempty"`
	New      string `json:"new,omitempty"`
	Note     string `json:"note,omitempty"`
	Impact   string `json:"impact,omitempty"`
	Optional bool   `json:"optional,omitempty"`
	Key      string `json:"key,omitempty"`
	// Details are what a create row will make, one "Label: value" per line,
	// for the review to open. A string, so a Change stays comparable.
	Details string `json:"details,omitempty"`
}

// Line is the change as one job-log line: "update api port: 80 -> 8080 (note)".
// An empty old, new or field leaves no gap: "create c -> image", "volume data".
func (c Change) Line() string {
	s := c.Kind
	if c.Tile != "" {
		s += " " + c.Tile
	}
	if c.Field != "" {
		s += " " + c.Field
		if c.Old != "" {
			s += ":"
		}
	}
	switch {
	case c.Old != "" && c.New != "", (c.Old != "" || c.New != "") && (c.Tile != "" || c.Field != ""):
		s += " " + strings.TrimSpace(c.Old+" -> "+c.New)
	case c.Old != "" || c.New != "":
		s += " " + c.Old + c.New
	}
	if c.Note != "" {
		s += " (" + c.Note + ")"
	}
	return s
}

// Plan is what applying a file would do. Blockers refuse the apply; Notes
// do not. Gaps are what the plan can fill in place; they render and never
// gate AutoOK. A flow embeds it and adds its Summary kinds.
type Plan struct {
	Changes  []Change `json:"changes"`
	Blockers []string `json:"blockers,omitempty"`
	Notes    []string `json:"notes,omitempty"`
	Gaps     []Gap    `json:"gaps,omitempty"`
}

func (p Plan) Blocked() bool { return len(p.Blockers) > 0 }

// Block adds a blocker.
func (p *Plan) Block(format string, a ...any) {
	p.Blockers = append(p.Blockers, fmt.Sprintf(format, a...))
}

// Add appends a change.
func (p *Plan) Add(c Change) { p.Changes = append(p.Changes, c) }

// Risky says a change carries an impact line.
func (p Plan) Risky() bool {
	return slices.ContainsFunc(p.Changes, func(c Change) bool { return c.Impact != "" })
}

// Impacts are the impact lines, in plan order.
func (p Plan) Impacts() []string {
	var out []string
	for _, c := range p.Changes {
		if c.Impact != "" {
			out = append(out, c.Impact)
		}
	}
	return out
}

// Removals are the removal rows, in plan order.
func (p Plan) Removals() []Change {
	var out []Change
	for _, c := range p.Changes {
		if c.Optional {
			out = append(out, c)
		}
	}
	return out
}

// CanApprove says a person may approve the plan: no blocker, and something
// to apply besides gaps (those are filled in place).
func (p Plan) CanApprove() bool { return !p.Blocked() && len(p.Changes) > 0 }

// AutoOK says the plan may apply by itself: no blocker, no impact line, no
// removal row, and something to apply besides gaps. An empty plan is.
func (p Plan) AutoOK() bool {
	return !p.Blocked() && !p.Risky() && len(p.Removals()) == 0 && (len(p.Changes) > 0 || len(p.Gaps) == 0)
}

// TickedRemovals are the removal rows keys tick, in plan order. A key the
// plan no longer holds (the re-diff dropped it) is not there.
func (p Plan) TickedRemovals(keys []string) []Change {
	var out []Change
	for _, c := range p.Removals() {
		if slices.Contains(keys, c.Key) {
			out = append(out, c)
		}
	}
	return out
}

// OnlyTicked is the plan an apply walks: every plain change, and of the
// removal rows only the ticked ones. Unticked removals never apply, so an
// apply that forgets to filter cannot delete.
func (p Plan) OnlyTicked(keys []string) Plan {
	out := p
	out.Changes = nil
	for _, c := range p.Changes {
		if !c.Optional || slices.Contains(keys, c.Key) {
			out.Changes = append(out.Changes, c)
		}
	}
	return out
}

// Approvable is the approve contract, one rule for the org plan and the
// server plan: a risky plan needs confirm, and every ticked key must be a
// removal row of this plan. The service calls it; no surface decides alone.
func (p Plan) Approvable(ticked []string, confirm bool) error {
	removals := map[string]bool{}
	for _, c := range p.Removals() {
		removals[c.Key] = true
	}
	for _, k := range ticked {
		if !removals[k] {
			return errs.Invalidf("ticked", "%q is not a removal in this plan.", k)
		}
	}
	if p.Risky() && !confirm {
		return errs.Conflictf("This plan has impact lines; confirm to approve.")
	}
	return nil
}

// Summary is "2 to add, 1 to change, 2 removals to review, needs confirm, 1
// blocker". isAdd says which kinds add; removal rows count only as removals.
// A rebind's rows (repo, branch, path, connector) are one change of its stack.
func (p Plan) Summary(isAdd func(kind string) bool) string {
	var add, change, remove int
	rebound := map[string]bool{}
	for _, c := range p.Changes {
		switch {
		case c.Kind == "rebind" && !c.Optional:
			if !rebound[c.Tile] {
				rebound[c.Tile] = true
				change++
			}
		case c.Optional:
			remove++
		case isAdd(c.Kind):
			add++
		default:
			change++
		}
	}
	var parts []string
	if add > 0 {
		parts = append(parts, fmt.Sprintf("%d to add", add))
	}
	if change > 0 {
		parts = append(parts, fmt.Sprintf("%d to change", change))
	}
	switch remove {
	case 0:
	case 1:
		parts = append(parts, "1 removal to review")
	default:
		parts = append(parts, fmt.Sprintf("%d removals to review", remove))
	}
	if len(parts) == 0 {
		parts = append(parts, "no changes")
	}
	if p.Risky() {
		parts = append(parts, "needs confirm")
	}
	switch n := len(p.Blockers); {
	case n == 1:
		parts = append(parts, "1 blocker")
	case n > 1:
		parts = append(parts, fmt.Sprintf("%d blockers", n))
	}
	return strings.Join(parts, ", ")
}

// Param is one params: declaration. A secret is name and type only: the
// file is in git.
type Param struct {
	Type  string  `yaml:"type"` // param | secret
	Value *string `yaml:"value,omitempty"`
	// Generate is a secret's length: stackr makes the value once, the first
	// time the env has none, and never changes it.
	Generate int `yaml:"generate,omitempty"`
}

// IsRef reports whether s is exactly one ${{ ... }} reference and nothing
// else; a mixed value like "${{ a.b }}x" carries a literal and is not.
func IsRef(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "${{") && strings.HasSuffix(s, "}}") && strings.Count(s, "${{") == 1 && strings.Count(s, "}}") == 1
}

// CheckWide is the one-value-per-name params: grammar (the server file only;
// org files use CheckParams). generate: is acted on only by the stack file
// (allowGenerate).
func CheckWide(ps map[string]map[string]Param, allowGenerate bool) error {
	for c, entries := range ps {
		if !slug.ValidName(c) {
			return fmt.Errorf("params: collection %q is letters, digits and _, starting with a letter or _", c)
		}
		for n, p := range entries {
			switch {
			case !slug.ValidName(n):
				return fmt.Errorf("params: %s.%s: a name is letters, digits and _, starting with a letter or _", c, n)
			case p.Generate != 0 && !allowGenerate:
				return fmt.Errorf("params: %s.%s: generate is only read in a stack file", c, n)
			case p.Generate != 0 && p.Type != "secret":
				return fmt.Errorf("params: %s.%s: generate is only for type: secret", c, n)
			case p.Generate != 0 && p.Value != nil:
				return fmt.Errorf("params: %s.%s: generate and value are exclusive", c, n)
			case p.Generate != 0 && (p.Generate < 16 || p.Generate > 128):
				return fmt.Errorf("params: %s.%s: generate is a length from 16 to 128", c, n)
			case p.Type == "secret" && p.Value != nil:
				return fmt.Errorf("params: %s.%s is a secret; its value never goes in the file", c, n)
			case p.Type != "secret" && p.Type != "param":
				return fmt.Errorf("params: %s.%s: type must be param or secret", c, n)
			}
		}
	}
	return nil
}

var unknownField = regexp.MustCompile(`^(line \d+: )?field (\S+) not found in type \S+$`)

// StrictYAML decodes refusing unknown keys, top level included. removed
// tells an old file what replaced a key (nil = no hints).
func StrictYAML(data []byte, out any, removed map[string]string) error {
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil && err != io.EOF {
		return humanYAML(err, removed)
	}
	return nil
}

// ParseFile is StrictYAML for a whole file a person edits (the org and
// server files): every problem the decode finds is listed, one per line,
// each with its line number, and the file's lines around them follow, the
// bad one marked with >.
func ParseFile(data []byte, out any, removed map[string]string) error {
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	err := dec.Decode(out)
	if err == nil || err == io.EOF {
		return nil
	}
	msg := err.Error()
	if te, ok := err.(*yaml.TypeError); ok {
		msg = humanLines(te, removed, true)
	}
	return fmt.Errorf("%s", msg+excerpt(data, msg))
}

// LineError is a custom unmarshaler's complaint about the node at line. It
// is a yaml.TypeError, so the decode goes on and ParseFile lists the rest
// of the file's problems with it rather than stopping at the first.
func LineError(line int, format string, a ...any) error {
	return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: ", line) + fmt.Sprintf(format, a...)}}
}

var (
	lineRef      = regexp.MustCompile(`line (\d+)`)
	fragmentLine = regexp.MustCompile(`^line \d+: `) // counts lines of a re-marshalled fragment, not the file
)

// excerpt is the file's lines around each line msg names: one before, the
// line itself marked with >, one after. Display only, never a decision.
// ponytail: first 5 lines named, the rest are still listed in msg.
func excerpt(data []byte, msg string) string {
	src := strings.Split(string(data), "\n")
	var b strings.Builder
	seen := map[int]bool{}
	for _, m := range lineRef.FindAllStringSubmatch(msg, 5) {
		var n int
		if _, err := fmt.Sscan(m[1], &n); err != nil || n < 1 || n > len(src) || seen[n] {
			continue
		}
		seen[n] = true
		b.WriteString("\n")
		for i := max(n-1, 1); i <= min(n+1, len(src)); i++ {
			mark := "  "
			if i == n {
				mark = "> "
			}
			fmt.Fprintf(&b, "\n%s%4d | %s", mark, i, src[i-1])
		}
	}
	return b.String()
}

// humanYAML rewrites yaml.v3's unknown-key errors: they name a Go type and
// count lines in a re-marshalled fragment, which means nothing to the
// person editing the file.
func humanYAML(err error, removed map[string]string) error {
	te, ok := err.(*yaml.TypeError)
	if !ok {
		return err
	}
	return fmt.Errorf("%s", humanLines(te, removed, false))
}

// humanLines is humanYAML's rewrite; lines keeps the line numbers, which
// are true only when data is the whole file, and lists one per line.
func humanLines(te *yaml.TypeError, removed map[string]string, lines bool) string {
	msgs := make([]string, 0, len(te.Errors))
	for _, e := range te.Errors {
		m := unknownField.FindStringSubmatch(e)
		if m == nil {
			if !lines {
				e = fragmentLine.ReplaceAllString(e, "")
			}
			msgs = append(msgs, e)
			continue
		}
		s := "unknown key " + m[2]
		if hint := removed[m[2]]; hint != "" {
			s += " (no longer supported: " + hint + ")"
		}
		if lines && m[1] != "" {
			s = m[1] + s
		}
		msgs = append(msgs, s)
	}
	if lines {
		return strings.Join(msgs, "\n")
	}
	return strings.Join(msgs, "; ")
}

// KeepSecretPair settles protect_user + protect_password of a file's defaults
// rung against live. Exports leave a literal password out, so a file that
// omits the pair means "untouched": both are taken from live. An explicit
// empty pair means "clear": both become nil, the form a cleared rung has.
func KeepSecretPair(user, pass **string, liveUser, livePass *string) {
	switch {
	case *user == nil && *pass == nil:
		*user, *pass = liveUser, livePass
	case *user != nil && *pass != nil && **user == "" && **pass == "":
		*user, *pass = nil, nil
	}
}

// Defaults is one rung of the settings cascade in an org or server file:
// leaf/settings.Settings with yaml keys (a conversion relies on the fields).
// The stack file keeps its own, whose yaml keys are not omitempty.
type Defaults struct {
	CPULimit        *float64 `yaml:"cpu_limit,omitempty" json:"cpu_limit,omitempty"`
	MemLimitMB      *int     `yaml:"mem_limit_mb,omitempty" json:"mem_limit_mb,omitempty"`
	Protect         *bool    `yaml:"protect,omitempty" json:"protect,omitempty"`
	ProtectUser     *string  `yaml:"protect_user,omitempty" json:"protect_user,omitempty"`
	ProtectPassword *string  `yaml:"protect_password,omitempty" json:"protect_password,omitempty"`
	Internet        *string  `yaml:"internet,omitempty" json:"internet,omitempty"`
}

// CheckSecretRef refuses a credential that is a literal: it must be one
// ${{ }} reference, since the file goes in git. "" is allowed (it clears).
func CheckSecretRef(what, v string) error {
	if v != "" && !IsRef(v) {
		return fmt.Errorf("%s is a ${{ ... }} reference, never the value (the file goes in git)", what)
	}
	return nil
}

// CheckProtect is CheckSecretRef for a defaults block's protect_password.
func (d Defaults) CheckProtect() error {
	if d.ProtectPassword == nil {
		return nil
	}
	return CheckSecretRef("protect_password", *d.ProtectPassword)
}

// Check is one line of a move's CI-style checks.
type Check struct {
	Name   string `json:"name"` // "target online", "mesh link", "tags", "disk", "memory", "cpu arch", "source online"
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"` // "h4 free 12 GB, needs 9.4 GB + 10%"
	// Overridable: failed, but the move may go on when the caller
	// acknowledges it (a restore whose volumes have no backup start empty).
	Overridable bool `json:"overridable,omitempty"`
}

// Gap is something a plan can fill in place.
type Gap struct {
	Kind  string   `json:"kind"`            // "secret" | "node"
	Scope string   `json:"scope,omitempty"` // secret: server | org | stack | env
	Env   string   `json:"env,omitempty"`   // secret at env scope: the env slug
	Key   string   `json:"key"`             // secret: collection.name; node: the node name
	Tags  []string `json:"tags,omitempty"`  // node: tags from the file
}

// Needs is what an env, or a placement used as an override, asks of the node
// it lands on.
type Needs struct {
	Storage bool // volumes or an operated tile
	Ingress bool // an ingress override names the placement
	Egress  bool // an exit rung names the placement
}

// PlacementFacts are the placements an org or stack plan checks its pin,
// ingress and exits against.
type PlacementFacts struct {
	Known map[string]PlacementFact // by placement name
}

// PlacementFact is one placement as one org sees it.
type PlacementFact struct {
	Open, HasNode, Online bool
	Tags                  []string
}

// MoveFact is the move a pin change would cause for one existing env.
type MoveFact struct {
	From, To string // placement names
	Checks   []Check
	Downtime string
	// Empty: nothing runs and no data is on the env (the service decides). It
	// takes the pin with no move and no question; only the target's checks
	// are in Checks.
	Empty bool
	// Busy is why the env cannot take the pin now: a move of it did not
	// finish. A blocker, never a move to confirm.
	Busy string
	// Mark ties a confirm to this move: the env, both nodes and both
	// placements. A confirm that carries another mark is for another move.
	Mark string
	// ToID is the target placement's id: a confirmed move goes to that row,
	// never to whatever a name means later.
	ToID string
	// Env, Volumes, Tiles and Bytes (-1 unknown) say what a move of a filled
	// env takes along.
	Env            string
	Volumes, Tiles int
	Bytes          int64
	// Warnings are facts to read before confirming: host folders not copied.
	Warnings []string
}

// Fits is why a node with tags does not fit n; nil = it fits. This is the
// one tag rule: service and flows call it, never a copy.
func Fits(tags []string, n Needs) []string {
	var out []string
	for _, w := range []struct {
		need bool
		tag  string
	}{{n.Storage, "storage"}, {n.Ingress, "ingress"}, {n.Egress, "egress"}} {
		if w.need && !slices.Contains(tags, w.tag) {
			out = append(out, "needs "+w.tag)
		}
	}
	return out
}
