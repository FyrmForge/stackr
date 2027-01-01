package operated

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Outside is one revision of an imported operator. Image is the pinned
// repo@sha256 the review resolved.
type Outside struct {
	Operator, RevisionID string
	Number               int
	Image                string
	File                 *opfile.File
	Current              bool
}

type outsideSet struct {
	byName, byRev map[string]Outside
}

// outsideRevs is replaced whole, so readers never lock and never see half.
var outsideRevs atomic.Pointer[outsideSet]

// SetOutside replaces every imported engine with revs.
func SetOutside(revs []Outside) {
	s := &outsideSet{byName: map[string]Outside{}, byRev: map[string]Outside{}}
	for _, r := range revs {
		s.byRev[r.RevisionID] = r
		if r.Current {
			s.byName[r.File.Name] = r
		}
	}
	outsideRevs.Store(s)
}

func outsideNow() outsideSet {
	if s := outsideRevs.Load(); s != nil {
		return *s
	}
	return outsideSet{}
}

// OutsideNames are the imported engines a new instance may be made of, sorted.
func OutsideNames() []string { return slices.Sorted(maps.Keys(outsideNow().byName)) }

// everyName are the engine names of every revision, sorted: what instances
// may be running.
func (s outsideSet) everyName() []string {
	names := map[string]bool{}
	for _, r := range s.byRev {
		names[r.File.Name] = true
	}
	return slices.Sorted(maps.Keys(names))
}

// named is the engine a new instance of name would run.
func named(name string) (OperatedTile, bool) {
	if e, ok := Engines[name]; ok {
		return e, true
	}
	r, ok := outsideNow().byName[name]
	return outside{r}, ok
}

// RevisionOf is the current revision of an imported engine, "" for a built-in.
func RevisionOf(name string) string { return outsideNow().byName[name].RevisionID }

// EngineOf is the engine an existing instance runs: its own revision, never
// the newest one.
func EngineOf(m store.OperatedInstance) (OperatedTile, error) {
	if m.OperatorRevisionID == nil {
		return engine(m.Engine)
	}
	r, ok := outsideNow().byRev[*m.OperatorRevisionID]
	if !ok {
		return nil, errs.Conflictf("The operator revision of this %s instance is missing.", m.Engine)
	}
	return outside{r}, nil
}

// outsideOf is EngineOf for an instance of an imported engine; ok false for a
// built-in one.
func outsideOf(m store.OperatedInstance) (outside, bool, error) {
	if m.OperatorRevisionID == nil {
		return outside{}, false, nil
	}
	e, err := EngineOf(m)
	if err != nil {
		return outside{}, true, err
	}
	return e.(outside), true, nil
}

// RefuseOverrides refuses what an instance of an imported engine may not set:
// it would run something nobody reviewed.
func RefuseOverrides(t store.Tile) error {
	for _, c := range []struct {
		field, value string
	}{
		{"image_ref", t.ImageRef},
		{"command", t.Command},
		{"entrypoint", t.Entrypoint},
		{"env", t.EnvJSON},
		{"files", t.Files},
		{"volumes", t.Volumes},
		// an operated tile carries none of these at all (tile.Carries); said
		// again here so that list cannot open one up for an imported engine
		{"health.exec", t.HealthExecCmd},
		{"user", t.User},
		{"devices", t.Devices},
		{"privileged", set(t.Privileged)},
		{"host_network", set(t.HostNetwork)},
	} {
		if v := strings.TrimSpace(c.value); v != "" && v != "{}" && v != "null" {
			return errs.Invalidf(c.field, "%s runs an imported operator, so it takes no own %s.", t.Slug, c.field)
		}
	}
	return nil
}

func set(on bool) string {
	if on {
		return "true"
	}
	return ""
}

// Abandon is Drop for a slice whose instance is being removed with it: one try
// at each action and a failure is logged, not returned. No data is dropped on
// an engine that is not ready or not done restoring. The rows go anyway:
// the logins die with the container and the data stays on the orphaned volume.
func (f *Flow) Abandon(ctx context.Context, p store.Provision, drop bool, log io.Writer) error {
	m, err := f.Instances.Get(ctx, p.InstanceID)
	if err != nil {
		return err
	}
	o, imported, missing := outsideOf(m)
	if !imported {
		return f.Drop(ctx, p, drop, log)
	}
	it, err := f.Tiles.Get(ctx, m.TileID)
	if err != nil {
		return err
	}
	// On remove can be set to keep during the wait: the instance goes all the
	// same, the data stays on its volume
	wanted := false
	if drop {
		if wanted, err = f.dropWanted(ctx, p); err != nil {
			return err
		}
	}
	mu := f.poolerLock(m.ID)
	mu.Lock()
	defer mu.Unlock()
	p, err = f.Instances.GetProvision(ctx, p.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	nctx, err := f.Tiles.OnNode(ctx, it)
	reach := cmp.Or(missing, err)
	headErr := reach
	if reach == nil {
		_, _, headErr = f.outsideHead(nctx, it, m, o, true)
	}
	cur, err := f.Instances.GetProvision(ctx, p.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	p = cur
	if wanted {
		if drop, err = f.dropWanted(ctx, p); err != nil {
			return err
		}
	}
	if !drop {
		never, err := f.neverMade(ctx, p)
		if err != nil {
			return err
		}
		if never && headErr == nil {
			drop = f.askNeverMade(nctx, it, m, o, p)
			wanted = false // the engine's answer, not On remove
		}
	}
	err = headErr
	kept := false
	if drop && err == nil {
		kept, err = f.dropSlice(nctx, it, m, o, p, true, wanted)
	} else if reach == nil {
		// the logins go even when ready fails, not while a restore is owed
		if held := f.loginsHeld(ctx, m.ID, headErr); held == nil {
			var bs []store.Binding
			bs, err = f.Instances.Bindings(ctx, p.ID)
			for _, b := range bs {
				err = errors.Join(err, f.dropGrant(nctx, it, m, o, p, b, true))
			}
			err = errors.Join(headErr, err)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(log, "warning: %s: %v\n", p.DBName, err)
	} else if kept {
		logDropped(log, p.DBName, true)
		return nil // dropSlice recorded it
	} else if drop {
		logDropped(log, p.DBName, false)
		return nil
	}
	// the data is still there: recorded, should the instance stay after all
	if err := f.keepRecord(ctx, m.ID, p); err != nil {
		return err
	}
	return f.Instances.DeleteProvision(ctx, p.ID) // its bindings go with it
}

// Forsake is Unbind for a login on an instance that is being removed: one try,
// and the row goes whether or not the engine answered.
func (f *Flow) Forsake(ctx context.Context, b store.Binding, log io.Writer) error {
	p, err := f.Instances.GetProvision(ctx, b.ProvisionID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	mu := f.poolerLock(p.InstanceID)
	mu.Lock()
	defer mu.Unlock()
	m, err := f.Instances.Get(ctx, p.InstanceID)
	if err != nil {
		return err
	}
	it, err := f.Tiles.Get(ctx, m.TileID)
	if err != nil {
		return err
	}
	o, _, missing := outsideOf(m)
	nctx, err := f.Tiles.OnNode(ctx, it)
	if err = cmp.Or(missing, err); err == nil {
		_, _, headErr := f.outsideHead(nctx, it, m, o, true)
		if p, err = f.Instances.GetProvision(ctx, b.ProvisionID); errors.Is(err, errs.ErrNotFound) {
			return nil // the head recorded its finished drop
		}
		if err == nil {
			err = f.loginsHeld(ctx, m.ID, headErr)
		}
		if err == nil {
			err = f.dropGrant(nctx, it, m, o, p, b, true)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(log, "warning: unbind %s: %v\n", b.DBUser, err)
		return f.Instances.Unbind(ctx, b.ID)
	}
	return nil
}

// OwedRead says login b on slice p can still write while its consumer asks for
// read. The consumer's tile is saved before the engine is asked, so it is the
// one record a change has while it waits for the instance, and it outlives the
// request and the panel.
func (f *Flow) OwedRead(ctx context.Context, p store.Provision, b store.Binding) (bool, error) {
	if b.State == "deleting" || cmp.Or(b.WantAccess, b.Access) != tile.Write {
		return false, nil
	}
	s, err := f.Tiles.Get(ctx, p.TileID)
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	c, err := f.Tiles.Get(ctx, b.ConsumerTileID)
	if err != nil {
		return false, err
	}
	// deploy's own rule: the consumer's entry, else the slice's default
	if i := slices.IndexFunc(c.SliceAccess, func(a store.SliceAccess) bool { return a.From == s.Slug }); i >= 0 {
		return c.SliceAccess[i].Access == tile.Read, nil
	}
	return s.DefaultAccess != nil && *s.DefaultAccess == tile.Read, nil
}

// outside is an imported engine. Its actions run through Tools.Act; the order
// around them (rows first, then the action) is outsideflow.go.
type outside struct{ r Outside }

func (o outside) Definition() Definition {
	f := o.r.File
	var env []string
	for _, k := range slices.Sorted(maps.Keys(f.Env)) {
		env = append(env, k+"="+f.Env[k])
	}
	d := Definition{
		Image:     o.r.Image,
		Port:      f.Port,
		Restart:   f.Restart,
		Volumes:   func(int) []string { return f.Volumes },
		Config:    func(Instance) []string { return env },
		SliceNoun: f.Slices.Noun,
		SliceName: func(s string) string { return capName(s, "--") },
		SliceSep:  "--",
	}
	if f.Start != nil {
		d.Entrypoint = f.Start.Argv()
	}
	return d
}

func sliceVars(s Slice) []string {
	v := []string{"STACKR_SLICE_ID=" + s.ID, "STACKR_SLICE=" + s.Name}
	if s.HasSlot {
		v = append(v, "STACKR_SLOT="+strconv.Itoa(s.Slot))
	}
	return v
}

func grantVars(s Slice, g Grant) []string {
	return append(sliceVars(s), "STACKR_GRANT_ID="+g.ID, "STACKR_USER="+g.User, "STACKR_ACCESS="+g.Access)
}

func (o outside) Ready(ctx context.Context, _ Instance, x Tools) error {
	return x.Act(ctx, "ready", nil, "")
}

func (o outside) Provision(ctx context.Context, _ Instance, s Slice, x Tools) error {
	return x.Act(ctx, "slice_ensure", sliceVars(s), "")
}

func (o outside) Drop(ctx context.Context, _ Instance, s Slice, x Tools) error {
	return x.Act(ctx, "slice_drop", sliceVars(s), "")
}

func (o outside) Bind(ctx context.Context, _ Instance, s Slice, g Grant, prev string, _ []Grant, x Tools) error {
	v := grantVars(s, g)
	if prev != "" {
		v = append(v, "STACKR_PREVIOUS_ACCESS="+prev)
	}
	return x.Act(ctx, "grant_ensure", v, g.Password)
}

func (o outside) Unbind(ctx context.Context, _ Instance, s Slice, g Grant, x Tools) error {
	return x.Act(ctx, "grant_drop", grantVars(s, g), "")
}

func (o outside) Bindings(i Instance, s Slice) []Binding {
	var out []Binding
	for _, v := range o.r.File.Render(opfile.Values{
		User:     s.User,
		Password: s.Password,
		Host:     i.Host,
		Port:     cmp.Or(i.Port, o.r.File.Port),
		Slot:     s.Slot,
		Slice:    s.Name,
	}) {
		out = append(out, Binding{Name: v.Name, Value: v.Value, Secret: v.Secret, RequiresNetwork: true})
	}
	return out
}

// ponytail: no dump of an imported engine yet; a stopped volume backup is
// what comes next.
func (o outside) Backup(string, Instance) []string { return nil }

func (o outside) Restore(string, string, Instance) []string { return nil }

// SlotLimit is how many slices instance m holds at most; false = no limit. m
// may be one not made yet, its engine and revision set.
func SlotLimit(m store.OperatedInstance) (int, bool, error) {
	o, imported, err := outsideOf(m)
	if !imported || err != nil {
		return 0, false, err
	}
	return o.r.File.Slices.Max, o.r.File.Slices.Max > 0, nil
}
