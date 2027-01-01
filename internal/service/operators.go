package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operator"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Outside operators: an admin reviews an operator file, imports it, shares it
// with orgs and removes it. Review stores nothing; import stores exactly the
// text that was reviewed. Every write rebuilds the flow's registry.

const (
	auditOperatorImport = "operator.import"
	auditOperatorUpdate = "operator.update"
	auditOperatorShare  = "operator.share"
	auditOperatorRemove = "operator.remove"
)

// staleRevisionChange is the one change line a review gives when the current
// revision can no longer be read, so nothing can be compared with it.
const staleRevisionChange = "The current file can no longer be read, so nothing can be compared."

// imageMovedChange is the change line for a file that names the same image, when
// its tag now points at another build: new instances would run that build.
const imageMovedChange = "The image changes: the tag now points at another build."

// OperatorInput is what a review reads: the text of the file with where it came
// from (paste, upload or cli), or a link to it. Give one of the two.
type OperatorInput struct {
	YAML   string
	Source string
	Link   string
}

// OperatorReview is what an admin sees before a file is imported: every value
// the file sets, with the image pinned to the digest it runs.
type OperatorReview struct {
	Name        string           `json:"name"`
	Label       string           `json:"label"`
	Description string           `json:"description"`
	Version     string           `json:"version"`
	Image       string           `json:"image"`
	Pinned      string           `json:"pinned"`
	Digest      string           `json:"digest"`
	Port        int              `json:"port"`
	Volumes     []string         `json:"volumes"`
	Env         []OperatorEnv    `json:"env"`
	Restart     string           `json:"restart"`
	Start       *OperatorRun     `json:"start"`
	Actions     []OperatorRun    `json:"actions"`
	Outputs     []OperatorOutput `json:"outputs"`
	Slices      OperatorSlices   `json:"slices"`
	Warnings    []string         `json:"warnings"`
	Source      string           `json:"source"`
	Hash        string           `json:"hash"`
	YAML        string           `json:"yaml"`
	// CurrentRevision is the number of the revision that runs now, 0 when no
	// operator has this name yet; Changes says what differs from it.
	CurrentRevision int      `json:"current_revision"`
	Changes         []string `json:"changes"`
}

// OperatorRun is one script or command the operator runs, with its limit and
// how the password reaches it: "" for none, "env" or "stdin".
type OperatorRun struct {
	Name           string   `json:"name"`
	Script         string   `json:"script,omitempty"`
	Command        []string `json:"command,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	Password       string   `json:"password"`
}

// OperatorEnv is one literal environment variable of the operator.
type OperatorEnv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// OperatorOutput is one output template; Secret is true when it holds the
// password.
type OperatorOutput struct {
	Name     string `json:"name"`
	Template string `json:"template"`
	Secret   bool   `json:"secret"`
}

// OperatorSlices is what the engine's slices are called and numbered. Numbered
// is false when the engine uses no slot numbers; First and Last count only when
// it is true, and 0 is a real slot.
type OperatorSlices struct {
	Noun     string `json:"noun"`
	Note     string `json:"note,omitempty"`
	Numbered bool   `json:"numbered"`
	First    int    `json:"first"`
	Last     int    `json:"last"`
}

// OperatorImport is an import or an update: the text and the hash, image digest
// and source of the review it came from. Update says the caller means a new
// revision of an operator that exists.
type OperatorImport struct {
	YAML   string
	Hash   string
	Digest string
	Source string
	Update bool
	// Current is the revision number the review said runs now. An update is
	// refused unless it still runs.
	Current int
}

// OperatorView is an operator as the list and the share show it. OrgIDs and
// OrgSlugs list the same orgs, in the same order.
type OperatorView struct {
	Name     string   `json:"name"`
	Label    string   `json:"label"`
	Version  string   `json:"version"`
	Revision int      `json:"revision"`
	AllOrgs  bool     `json:"all_orgs"`
	OrgIDs   []string `json:"org_ids"`
	OrgSlugs []string `json:"org_slugs"`
}

// OperatorDetail is an operator with its current file in full, each revision
// with how many instances run it, and who runs it. Shown is the revision asked
// for by number, nil when none was asked.
type OperatorDetail struct {
	OperatorView
	Current   *OperatorReview        `json:"current"`
	Shown     *OperatorReview        `json:"shown,omitempty"`
	Revisions []OperatorRevisionView `json:"revisions"`
	Users     []OperatorUser         `json:"users"`
}

// OperatorRevisionView is one reviewed file of an operator, with how many
// instances run it. ApprovedByName is the approver's name, "" when none is set.
type OperatorRevisionView struct {
	ID             string    `json:"id"`
	Number         int       `json:"number"`
	Version        string    `json:"version"`
	Digest         string    `json:"digest"`
	Source         string    `json:"source"`
	ApprovedBy     string    `json:"approved_by"`
	ApprovedByName string    `json:"approved_by_name"`
	CreatedAt      time.Time `json:"created_at"`
	Current        bool      `json:"current"`
	Uses           int       `json:"uses"`
}

// OperatorUser is an instance that runs a revision, named org:stack:env:tile.
type OperatorUser struct {
	Path     string `json:"path"`
	Revision int    `json:"revision"`
}

// ReviewOperator reads the file (text, or the link it points at) and says what
// it does. It stores nothing.
func (o *Orchestrator) ReviewOperator(ctx context.Context, in OperatorInput) (OperatorReview, error) {
	text, source, err := operatorText(ctx, in)
	if err != nil {
		return OperatorReview{}, err
	}
	f, err := opfile.Parse([]byte(unixLines(text)), operatorBuiltin)
	if err != nil {
		return OperatorReview{}, err
	}
	digest, err := o.operatorDigest(ctx, f.Image)
	if err != nil {
		return OperatorReview{}, err
	}
	rv := reviewOf(f, digest, source)
	cur, err := o.operators.GetByName(ctx, f.Name)
	if errors.Is(err, errs.ErrNotFound) || (err == nil && cur.CurrentRevisionID == nil) {
		return rv, nil
	}
	if err != nil {
		return OperatorReview{}, err
	}
	run, err := o.operators.Revision(ctx, *cur.CurrentRevisionID)
	if err != nil {
		return OperatorReview{}, err
	}
	if run.Hash == f.Hash && run.ImageDigest == digest {
		return OperatorReview{}, errs.Conflictf("This is the file %s already runs.", f.Name)
	}
	rv.CurrentRevision = run.Number
	prev, err := opfile.Parse([]byte(run.YAML), operatorBuiltin)
	if err != nil {
		// an update must still be possible: say what is lost, compare nothing
		rv.Changes = []string{staleRevisionChange}
		return rv, nil
	}
	rv.Changes = opfile.Changes(prev, f)
	if prev.Image == f.Image && run.ImageDigest != digest {
		rv.Changes = append(rv.Changes, imageMovedChange)
	}
	return rv, nil
}

// unixLines is text with plain line ends: a browser form turns them into CRLF
// on one of its two trips, and the hash has to match across both.
func unixLines(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

// ImportOperator stores the reviewed file as a new operator (revision 1) or, with
// Update, as a new revision of an operator of that name.
func (o *Orchestrator) ImportOperator(ctx context.Context, by *Principal, in OperatorImport) (OperatorView, error) {
	in.YAML = unixLines(in.YAML)
	if sum := sha256.Sum256([]byte(in.YAML)); hex.EncodeToString(sum[:]) != in.Hash {
		return OperatorView{}, errs.Conflictf("This is not the file that was reviewed. Review it again.")
	}
	source, err := storedSource(in.Source)
	if err != nil {
		return OperatorView{}, err
	}
	f, err := opfile.Parse([]byte(in.YAML), operatorBuiltin)
	if err != nil {
		return OperatorView{}, err
	}
	digest, err := o.operatorDigest(ctx, f.Image)
	if err != nil {
		return OperatorView{}, err
	}
	if digest != in.Digest {
		return OperatorView{}, errs.Conflictf("The image tag now points at another digest. Review the file again.")
	}
	d := operator.Draft{
		Contract: f.Contract, Hash: f.Hash, Version: f.Version, ImageDigest: digest,
		Source: source, YAML: f.Raw, ApprovedBy: actorID(by),
	}
	var op store.Operator
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		l := operator.New(tx.Operators, tx.OperatorRevisions, tx.OperatorOrgs)
		cur, err := l.GetByName(ctx, f.Name)
		switch {
		case errors.Is(err, errs.ErrNotFound) && in.Update:
			return errs.Conflictf("%s is not imported yet. Import it first.", f.Name)
		case errors.Is(err, errs.ErrNotFound):
			var rev store.OperatorRevision
			op, rev, err = l.Create(ctx, f.Name, f.Label, d)
			if err != nil {
				return err
			}
			return o.auditOperator(ctx, tx, by, auditOperatorImport, op, fmt.Sprintf("revision=%d digest=%s", rev.Number, digest))
		case err != nil:
			return err
		}
		running := 0
		if cur.CurrentRevisionID != nil {
			run, err := l.Revision(ctx, *cur.CurrentRevisionID)
			if err != nil {
				return err
			}
			if run.Hash == f.Hash && run.ImageDigest == digest {
				return errs.Conflictf("This is the file %s already runs.", f.Name)
			}
			running = run.Number
		}
		if !in.Update {
			return errs.Conflictf("%s already exists. Use update to make it run this file.", f.Name)
		}
		// the review compared with the revision it named; another admin may
		// have approved a newer one since
		if in.Current != running {
			return errs.Conflictf("%s was updated since this review. Review the file again.", f.Name)
		}
		op = cur
		rev, err := l.AddRevision(ctx, cur.ID, f.Label, d)
		if err != nil {
			return err
		}
		return o.auditOperator(ctx, tx, by, auditOperatorUpdate, op, fmt.Sprintf("revision=%d digest=%s", rev.Number, digest))
	})
	if err != nil {
		return OperatorView{}, err
	}
	if err := o.refreshOutside(context.WithoutCancel(ctx)); err != nil {
		return OperatorView{}, err
	}
	op, err = o.operators.GetByName(ctx, f.Name)
	if err != nil {
		return OperatorView{}, err
	}
	return o.operatorView(ctx, op)
}

// Operators lists every imported operator, by name.
func (o *Orchestrator) Operators(ctx context.Context) ([]OperatorView, error) {
	ops, err := o.operators.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]OperatorView, 0, len(ops))
	for _, op := range ops {
		v, err := o.operatorView(ctx, op)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b OperatorView) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Operator is the named operator: its current file in full, each revision with
// how many instances run it and who runs it. revision 0 leaves Shown nil; any
// other number also fills Shown with that revision's file.
func (o *Orchestrator) Operator(ctx context.Context, name string, revision int) (OperatorDetail, error) {
	op, err := o.operators.GetByName(ctx, name)
	if err != nil {
		return OperatorDetail{}, err
	}
	v, err := o.operatorView(ctx, op)
	if err != nil {
		return OperatorDetail{}, err
	}
	d := OperatorDetail{OperatorView: v, Revisions: []OperatorRevisionView{}, Users: []OperatorUser{}}
	revs, err := o.operators.Revisions(ctx, op.ID)
	if err != nil {
		return OperatorDetail{}, err
	}
	for _, r := range revs {
		users, err := revisionUsers(ctx, o.store.Tables, r)
		if err != nil {
			return OperatorDetail{}, err
		}
		approver, err := o.approverName(ctx, r.ApprovedBy)
		if err != nil {
			return OperatorDetail{}, err
		}
		d.Revisions = append(d.Revisions, OperatorRevisionView{
			ID: r.ID, Number: r.Number, Version: r.Version, Digest: r.ImageDigest, Source: r.Source,
			ApprovedBy: r.ApprovedBy, ApprovedByName: approver, CreatedAt: r.CreatedAt,
			Current: op.CurrentRevisionID != nil && *op.CurrentRevisionID == r.ID, Uses: len(users),
		})
		for _, p := range users {
			d.Users = append(d.Users, OperatorUser{Path: p, Revision: r.Number})
		}
		if revision != 0 && r.Number == revision {
			shown, err := revisionContent(r)
			if err != nil {
				return OperatorDetail{}, errs.Conflictf("Revision %d can no longer be read.", r.Number)
			}
			d.Shown = &shown
		}
	}
	if revision != 0 && d.Shown == nil {
		return OperatorDetail{}, errs.ErrNotFound
	}
	if op.CurrentRevisionID != nil {
		for _, r := range revs {
			if r.ID == *op.CurrentRevisionID {
				if c, err := revisionContent(r); err == nil {
					d.Current = &c
				}
			}
		}
	}
	return d, nil
}

// ShareOperator sets who may use the operator: every org when all is set, else
// exactly the orgs named. Each name is an org's slug or its id. An empty list
// stops sharing it.
func (o *Orchestrator) ShareOperator(ctx context.Context, by *Principal, name string, all bool, orgs []string) (OperatorView, error) {
	var ids []string
	for _, ref := range orgs {
		og, err := o.store.Orgs.Get(ctx, ref)
		if errors.Is(err, errs.ErrNotFound) {
			og, err = o.store.Orgs.GetBySlug(ctx, ref)
		}
		if errors.Is(err, errs.ErrNotFound) {
			return OperatorView{}, errs.Invalidf("org_ids", "No organization %q", ref)
		}
		if err != nil {
			return OperatorView{}, err
		}
		ids = append(ids, og.ID)
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	if all {
		ids = nil
	}
	var op store.Operator
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		var err error
		op, err = tx.Operators.GetByName(ctx, name)
		if err != nil {
			return err
		}
		l := operator.New(tx.Operators, tx.OperatorRevisions, tx.OperatorOrgs)
		if err := l.SetShared(ctx, op.ID, all, ids); err != nil {
			return err
		}
		detail := "orgs=" + strings.Join(ids, ",")
		if all {
			detail = "all orgs"
		}
		return o.auditOperator(ctx, tx, by, auditOperatorShare, op, detail)
	})
	if err != nil {
		return OperatorView{}, err
	}
	if err := o.refreshOutside(context.WithoutCancel(ctx)); err != nil {
		return OperatorView{}, err
	}
	op, err = o.operators.GetByName(ctx, name)
	if err != nil {
		return OperatorView{}, err
	}
	return o.operatorView(ctx, op)
}

// RemoveOperator deletes the operator and its revisions. It is refused while an
// instance runs one of them; the error lists those instances.
func (o *Orchestrator) RemoveOperator(ctx context.Context, by *Principal, name string) error {
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		op, err := tx.Operators.GetByName(ctx, name)
		if err != nil {
			return err
		}
		l := operator.New(tx.Operators, tx.OperatorRevisions, tx.OperatorOrgs)
		revs, err := l.Revisions(ctx, op.ID)
		if err != nil {
			return err
		}
		var who []string
		for _, r := range revs {
			us, err := revisionUsers(ctx, tx.Tables, r)
			if err != nil {
				return err
			}
			who = append(who, us...)
		}
		if len(who) > 0 {
			return errs.Conflictf("%s is still run by %s. Remove those first.", name, strings.Join(who, ", "))
		}
		if err := l.Delete(ctx, op.ID, 0); err != nil {
			return err
		}
		return o.auditOperator(ctx, tx, by, auditOperatorRemove, op, "removed")
	})
	if err != nil {
		return err
	}
	return o.refreshOutside(context.WithoutCancel(ctx))
}

// operatorText is the file's text and where it came from: the source as given
// for text, the link without its login and query for a link.
func operatorText(ctx context.Context, in OperatorInput) (text, source string, err error) {
	switch {
	case in.YAML != "" && in.Link != "":
		return "", "", errs.Invalidf("", "Give the file or the link, not both.")
	case in.Link != "":
		u, ok := linkURL(in.Link)
		if !ok {
			return "", "", errs.Invalidf("link", "Give an http or https link to the file.")
		}
		text, err := fetchOperatorLink(ctx, in.Link)
		return text, redactLink(u), err
	case in.YAML != "":
		if !textSource(in.Source) {
			return "", "", errs.Invalidf("source", "Say where the file came from: paste, upload or cli.")
		}
		return in.YAML, in.Source, nil
	}
	return "", "", errs.Invalidf("yaml", "Give the operator file or a link to it.")
}

// reviewOf is what a review shows of a checked file, with its image pinned to
// digest.
func reviewOf(f *opfile.File, digest, source string) OperatorReview {
	rv := OperatorReview{
		Name: f.Name, Label: f.Label, Description: f.Description, Version: f.Version,
		Image: f.Image, Pinned: pinRef(f.Image, digest), Digest: digest,
		Port: f.Port, Volumes: slices.Clone(f.Volumes), Restart: f.Restart,
		Slices:   OperatorSlices{Noun: f.Slices.Noun, Note: f.Slices.Note},
		Warnings: []string{}, Source: source, Hash: f.Hash, YAML: f.Raw,
	}
	for _, k := range slices.Sorted(maps.Keys(f.Env)) {
		rv.Env = append(rv.Env, OperatorEnv{Name: k, Value: f.Env[k]})
	}
	if f.Start != nil {
		r := operatorRun("start", *f.Start, "")
		rv.Start = &r
	}
	for _, n := range slices.Sorted(maps.Keys(f.Actions)) {
		a := f.Actions[n]
		pw := ""
		switch {
		case n != "grant_ensure":
		case a.SecretsOnStdin:
			pw = "stdin"
		default:
			pw = "env"
		}
		rv.Actions = append(rv.Actions, operatorRun(n, a, pw))
	}
	for _, n := range slices.Sorted(maps.Keys(f.Outputs)) {
		t := f.Outputs[n]
		rv.Outputs = append(rv.Outputs, OperatorOutput{Name: n, Template: t, Secret: strings.Contains(t, "{password}")})
	}
	if first, last, ok := f.Slots(); ok {
		rv.Slices.Numbered, rv.Slices.First, rv.Slices.Last = true, first, last
	}
	for _, n := range f.ArgvSecrets() {
		rv.Warnings = append(rv.Warnings, fmt.Sprintf("The action %s puts the password on a command line, where other programs on the machine can read it.", n))
	}
	return rv
}

// revisionContent is a stored revision's file in the review's shape, with the
// digest and source it was stored with. No registry call.
func revisionContent(r store.OperatorRevision) (OperatorReview, error) {
	f, err := opfile.Parse([]byte(r.YAML), operatorBuiltin)
	if err != nil {
		return OperatorReview{}, err
	}
	return reviewOf(f, r.ImageDigest, r.Source), nil
}

func operatorRun(name string, a opfile.Action, password string) OperatorRun {
	return OperatorRun{
		Name: name, Script: a.Script, Command: slices.Clone(a.Command),
		TimeoutSeconds: int(a.Timeout / time.Second), Password: password,
	}
}

// operatorView is an operator's list row: its label, the version it runs and
// the orgs it is shared with, by id and by slug.
func (o *Orchestrator) operatorView(ctx context.Context, op store.Operator) (OperatorView, error) {
	v := OperatorView{Name: op.Name, Label: op.Label, AllOrgs: op.AllOrgs, OrgIDs: []string{}, OrgSlugs: []string{}}
	if op.CurrentRevisionID != nil {
		r, err := o.operators.Revision(ctx, *op.CurrentRevisionID)
		if err != nil {
			return v, err
		}
		v.Version, v.Revision = r.Version, r.Number
	}
	ids, err := o.store.OperatorOrgs.ListByOperator(ctx, op.ID)
	if err != nil {
		return v, err
	}
	for _, id := range ids {
		og, err := o.store.Orgs.Get(ctx, id)
		if err != nil {
			return v, err
		}
		v.OrgIDs = append(v.OrgIDs, id)
		v.OrgSlugs = append(v.OrgSlugs, og.Slug)
	}
	return v, nil
}

// approverName is the display name of the user who approved a revision, "" when
// the user has none or is gone.
func (o *Orchestrator) approverName(ctx context.Context, userID string) (string, error) {
	if userID == "" {
		return "", nil
	}
	u, err := o.store.Users.Get(ctx, userID)
	if errors.Is(err, errs.ErrNotFound) {
		return "", nil
	}
	return u.Name, err
}

// revisionUsers are the instances that run revision r, as org:stack:env:tile,
// read through t: inside a transaction, t must be the transaction's tables.
func revisionUsers(ctx context.Context, t store.Tables, r store.OperatorRevision) ([]string, error) {
	ms, err := t.OperatedInstances.ListByRevision(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		p, err := tilePath(ctx, t, m.TileID)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// tilePath is a tile's org:stack:env:tile, read through t.
func tilePath(ctx context.Context, t store.Tables, tileID string) (string, error) {
	tl, err := t.Tiles.Get(ctx, tileID)
	if err != nil {
		return "", err
	}
	e, err := t.Environments.Get(ctx, tl.EnvironmentID)
	if err != nil {
		return "", err
	}
	st, err := t.Stacks.Get(ctx, tl.StackID)
	if err != nil {
		return "", err
	}
	og, err := t.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{og.Slug, st.Slug, e.Slug, tl.Slug}, ":"), nil
}

// auditOperator records a change to an operator in the same transaction as the
// change. A write without a person (by nil) is not recorded.
func (o *Orchestrator) auditOperator(ctx context.Context, tx store.Tx, by *Principal, action string, op store.Operator, detail string) error {
	if by == nil {
		return nil
	}
	return audit(tx).Append(ctx, securitylog.Event{
		Action: action, ActorID: by.User.ID, KeyID: by.KeyID,
		TargetKind: "operator", TargetID: op.ID, Detail: op.Name + " " + detail,
	})
}

// actorID is the user behind a write, "" for none.
func actorID(by *Principal) string {
	if by == nil {
		return ""
	}
	return by.User.ID
}
