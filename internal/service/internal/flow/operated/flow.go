package operated

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Flow sequences leaf/operated (rows), leaf/tile (exec), leaf/volume (the
// instance's data) and the engines.
type Flow struct {
	Tiles     *tile.Leaf
	Instances *operated.Leaf
	Volumes   *volume.Leaf
	Envs      *environment.Leaf
	Stacks    *stack.Leaf
	// Members refuses starting a fenced primary; nil = no fence.
	Members *opmember.Leaf
	// Adopt makes a primary that was failed over to another node the tile's
	// own again when the env now runs there, or refuses (the instance tile
	// has no container of its own while its primary lives elsewhere); nil =
	// refuse.
	Adopt func(ctx context.Context, t store.Tile) error
	// S3 is the bucket client for an instance's API (s3.Admin in
	// production); nil = no s3 engine. endpoint is the row's own, "" = reach
	// the instance tile t.
	S3 func(t store.Tile, endpoint, access, secret string) S3Admin
	// PublicBase is the instance tile's public scheme+host, "" when it has
	// none (the orchestrator's, through leaf/domainres AutoHost); nil = none.
	PublicBase func(ctx context.Context, t store.Tile) string
	// NodeMemMB is the memory, in MB, of the node the instance runs on; 0 or
	// nil = unknown.
	NodeMemMB func(ctx context.Context, t store.Tile) int
	// NodeDiskMB is the free disk, in MB, of the node the instance runs on
	// (max_slot_wal_keep_size follows it); 0 or nil = unknown.
	NodeDiskMB func(ctx context.Context, t store.Tile) int
	// NodeDiskTotalMB is the node's whole disk, in MB: the WAL headroom is a
	// tenth of it; 0 or nil = unknown.
	NodeDiskTotalMB func(ctx context.Context, t store.Tile) int
	// Pull makes an image available on the instance's node (anonymous): the
	// pooler's. nil = no pooler can be made.
	Pull func(ctx context.Context, ref string) error
	// Stale says a container the flow would reuse of tile t has to be made
	// again (its address range does not match t's internet state now);
	// nil = never.
	Stale func(ctx context.Context, t store.Tile, c docker.Container) bool
	// poolerMu is one lock per instance, see poolerLock.
	poolerMu sync.Map
	// ReadyWait bounds the readiness poll; 0 = 60s. ReadyPoll is its tick; 0 = 2s.
	ReadyWait, ReadyPoll time.Duration
	// RetryWaits are the pauses between tries of an action that asks to be
	// retried; nil = about 30s in all.
	RetryWaits []time.Duration
}

// Container is the instance tile's container as flow/deploy runs it.
type Container struct {
	Image    string
	Cmd      []string
	Env      []string
	Binds    []string           // resolved "volume:/path"
	Networks []docker.NetAttach // the instance network, with its alias there
	Restart  string             // docker's word; "" = the tile row's policy
	// Entrypoint replaces the image's; nil keeps it.
	Entrypoint []string
	// Reviewed: an imported engine, which runs Image and nothing else.
	Reviewed bool
}

// Image is the instance tile's image: its own pin, else the engine's. Unlike
// Container it touches nothing (no volume, no network): the registry front
// asks it for a node's pull scope, with no node to make them on.
func (f *Flow) Image(ctx context.Context, t store.Tile) (string, error) {
	_, e, err := f.instance(ctx, t.ID)
	if err != nil {
		return "", err
	}
	if _, imported := e.(outside); !imported && t.ImageRef != "" {
		return t.ImageRef, nil
	}
	return e.Definition().Image, nil
}

// Container gives flow/deploy the instance's container: the engine's
// definition, its credentials as first-boot env, its volumes (env-scoped,
// DECIDE 194) and the instance network every consumer of its slices joins.
func (f *Flow) Container(ctx context.Context, t store.Tile) (Container, error) {
	m, e, err := f.instance(ctx, t.ID)
	if err != nil {
		return Container{}, err
	}
	def := e.Definition()
	if err := checkMajor(def, m, t); err != nil {
		return Container{}, err
	}
	_, imported := e.(outside)
	restart := ""
	if imported {
		if err := RefuseOverrides(t); err != nil {
			return Container{}, err
		}
		restart = def.Restart
	}
	if f.Members != nil {
		ms, err := f.Members.List(ctx, m.ID)
		if err != nil {
			return Container{}, err
		}
		if p, ok := opmember.PrimaryOf(ms); ok && p.Fenced {
			return Container{}, errs.Conflictf("%s is fenced: it does not start until it rejoins", t.Slug)
		}
		if p, ok := opmember.PrimaryOf(ms); ok && p.NodeID != "" {
			if f.Adopt == nil {
				return Container{}, errs.Conflictf("%s runs on another node after a failover; deploy is refused until it is back", t.Slug)
			}
			if err := f.Adopt(ctx, t); err != nil {
				return Container{}, err
			}
		}
		if opmember.HasReplica(ms) { // the panel starts it; alone it keeps the tile's policy
			restart = def.Restart
		}
	}
	inst := f.withNodeMem(ctx, t, f.facts(ctx, t, m, def))
	c := Container{
		Image:   def.Image,
		Cmd:     def.Command,
		Env:     def.Config(inst),
		Restart: restart,

		Entrypoint: def.Entrypoint,
		Reviewed:   imported,
	}
	if def.Start != nil {
		c.Cmd = def.Start(inst)
	}
	if t.ImageRef != "" {
		c.Image = t.ImageRef // the instance's own pin
	}
	type vol struct{ slug, path string }
	var vols []vol
	for i, path := range def.Volumes(inst.Major) {
		sl := t.Slug + "-data"
		if i > 0 {
			sl += "-" + strconv.Itoa(i+1)
		}
		vols = append(vols, vol{sl, path})
	}
	if m.PITRDays > 0 && def.ArchiveDir != "" {
		vols = append(vols, vol{ArchiveSlug(t.Slug), def.ArchiveDir})
	}
	var declared []store.Volume
	for _, vl := range vols {
		sl, path := vl.slug, vl.path
		v, _, err := f.Volumes.Declare(ctx, volume.Scope{Kind: "env", ID: t.EnvironmentID}, sl, &m.ID)
		if err != nil {
			return c, err
		}
		name, err := f.Volumes.Ensure(ctx, v)
		if err != nil {
			return c, err
		}
		c.Binds = append(c.Binds, name+":"+path)
		declared = append(declared, v)
	}
	// looked at first: the lock can be held for as long as an action runs
	if imported && slices.ContainsFunc(declared, func(v store.Volume) bool { return v.KeptSlots != "" }) {
		if err := f.takeKept(ctx, m, declared); err != nil {
			return c, err
		}
	}
	net := operated.Network(m.ID)
	if err := f.Envs.Shared(ctx, net); err != nil {
		return c, err
	}
	aliases := []string{alias(t, m)}
	if features(m.Engine).Replicas {
		// a consumer on the primary's node reading through the read alias
		// reaches the primary (a standby is never on its node)
		aliases = append(aliases, ReadAlias(alias(t, m)))
	}
	c.Networks = []docker.NetAttach{{Name: net, Aliases: aliases}}
	return c, nil
}

// takeKept gives m the slots and kept data its volumes carry from a removed
// instance, and only then clears them, so a crash is repeated.
func (f *Flow) takeKept(ctx context.Context, m store.OperatedInstance, vols []store.Volume) error {
	mu := f.poolerLock(m.ID)
	mu.Lock()
	defer mu.Unlock()
	return f.takeKeptLocked(ctx, m, vols)
}

func (f *Flow) takeKeptLocked(ctx context.Context, m store.OperatedInstance, vols []store.Volume) error {
	var taken []store.Volume
	for _, v := range vols {
		v, err := f.Volumes.Get(ctx, v.ID) // again: another deploy may have cleared it
		if err != nil {
			return err
		}
		if v.KeptSlots == "" {
			continue
		}
		if err := f.Instances.TakeKeptData(ctx, m, v.KeptSlots); err != nil {
			return err
		}
		taken = append(taken, v)
	}
	for _, v := range taken {
		if err := f.Volumes.SetKeptSlots(ctx, v, ""); err != nil {
			return err
		}
	}
	return nil
}

// checkMajor refuses an image of another major than the instance's data, and
// one that names none: the data path and the flags follow the stored major.
func checkMajor(def Definition, m store.OperatedInstance, t store.Tile) error {
	if !def.Versioned {
		return nil
	}
	img := t.ImageRef
	if img == "" {
		img = def.Image
	}
	switch got := ImageMajor(img); {
	case m.Major == 0:
		return errs.Conflictf("%s has no recorded major version; recreate it", t.Slug)
	case got != m.Major:
		return errs.Invalidf("image_ref", "%s runs postgres %d; %s is not that major. Change the major with `stkr operated upgrade --to <major>` or the instance drawer.", t.Slug, m.Major, img)
	}
	return nil
}

// ArchiveSlug is the slug of an instance's archive volume (WAL waiting to be
// shipped), next to its <slug>-data.
func ArchiveSlug(tileSlug string) string { return tileSlug + "-wal" }

// IsArchiveVolume says whether v is an instance's archive volume: it holds no
// data of its own, so it gets no default backup and no panel of its own.
func IsArchiveVolume(v store.Volume) bool {
	return v.InstanceID != nil && strings.HasSuffix(v.Slug, "-wal")
}

// alias is the instance's name on its network (operated.Alias).
func alias(t store.Tile, m store.OperatedInstance) string { return operated.Alias(t.Slug, m.ID) }

// Ready polls the engine's own probe until it answers or the wait runs out.
// It does not pre-check for a container: a fresh instance has none running
// for its first seconds.
func (f *Flow) Ready(ctx context.Context, t store.Tile) error {
	m, e, err := f.instance(ctx, t.ID)
	if err != nil {
		return err
	}
	o, imported := e.(outside)
	wait := f.ReadyWait
	if wait == 0 {
		wait = time.Minute
	}
	poll := f.ReadyPoll
	if poll == 0 {
		poll = 2 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		if imported {
			err = f.outsideReady(ctx, t, m, o)
		} else {
			err = e.Ready(ctx, f.facts(ctx, t, m, e.Definition()), f.tools(ctx, t, m))
		}
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// Provision is slice tile s's deploy: its database or bucket on instance
// tile it, made once with an owner cred. Data kept for the slice's address
// (org, stack, env, slug) is taken up again under the name it has; else the
// name is that address, <stack>__<env>__<slice> for postgres and with "--"
// for a bucket. With the row present it re-syncs through the engine's
// idempotent Provision (a database dropped behind stackr's back comes back,
// empty).
func (f *Flow) Provision(ctx context.Context, it store.Tile, s store.Tile) (store.Provision, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return store.Provision{}, err
	}
	// The caller's copy of the slice tile may be older than a settings edit.
	if cur, err := f.Tiles.Get(ctx, s.ID); err == nil {
		s = cur
	}
	if tile.URLOf(s) != tile.Direct && !features(m.Engine).Pooler {
		return store.Provision{}, errs.Invalidf("url", "slice %s: url %s applies to postgres slices only", s.Slug, tile.URLOf(s))
	}
	// A row-only check, no server read: extensions are a postgres slice's, and
	// a slice may only list what its instance lists (messages 31 and 3).
	if len(s.Extensions) > 0 {
		if !features(m.Engine).Extensions {
			return store.Provision{}, errs.Invalidf("extensions", "slice %s: extensions apply to postgres slices only", s.Slug)
		}
		if miss := ExtMissing(m.Extensions, s.Extensions); len(miss) > 0 {
			return store.Provision{}, errs.Conflictf(
				"slice %s: %s is not enabled on %s. Add it to the instance's extensions first.",
				s.Slug, strings.Join(miss, ", "), it.Slug)
		}
	}
	def := e.Definition()
	if o, imported := e.(outside); imported {
		return f.outsideProvision(ctx, it, m, o, s)
	}
	inst := f.facts(ctx, it, m, def)
	p, ok, err := f.Instances.ProvisionOf(ctx, s.ID)
	if err != nil {
		return p, err
	}
	elsewhere := func(p store.Provision) error {
		if p.InstanceID == m.ID {
			return nil
		}
		return errs.Conflictf(
			"slice %s lives on another instance than %s; moving a slice is not supported, "+
				"remove it in one release and add it back in the next",
			s.Slug,
			it.Slug,
		)
	}
	if ok {
		if err := elsewhere(p); err != nil {
			return p, err
		}
		if err := e.Provision(ctx, inst, withTile(slice(p), s), f.tools(ctx, it, m)); err != nil {
			return p, err
		}
		if err := f.forgetLeftover(ctx, p); err != nil {
			return p, err
		}
		return p, f.SyncPooler(ctx, it) // a failed first try is made good here
	}
	// the name check, the budget check and the new row are one step per
	// instance, so two slices added together cannot both take one name or
	// both fit the last connection
	mu := f.poolerLock(m.ID)
	mu.Lock()
	p, err = func() (store.Provision, error) {
		defer mu.Unlock()
		// another consumer of this slice may have made it while we waited
		have, ok, err := f.Instances.ProvisionOf(ctx, s.ID)
		if err != nil {
			return have, err
		}
		if ok {
			return have, elsewhere(have)
		}
		a, err := f.address(ctx, s)
		if err != nil {
			return p, err
		}
		name, kept, err := f.Instances.Kept(ctx, m.ID, a)
		if err != nil {
			return p, err
		}
		names := f.Instances.Names
		if kept {
			names = f.Instances.LiveNames // its own kept record must not refuse it
		} else {
			name = sliceName(def, a)
		}
		taken, err := names(ctx, m.ID)
		if err != nil {
			return p, err
		}
		if slices.Contains(taken, name) {
			return p, errs.Conflictf(
				"slice %s: %s on %s is held by another slice, binding or kept data; rename the slice tile",
				s.Slug,
				name,
				it.Slug,
			)
		}
		if err := f.CheckPoolBudget(ctx, it, nil, 1); err != nil {
			return p, err
		}
		sl := Slice{
			Name:     name,
			User:     name,
			Password: operated.Password(),
		}
		sl = withTile(sl, s)
		if def.RootCreds {
			sl.User = m.AdminUser
			sl.Password = m.AdminPassword
		}
		if err := e.Provision(ctx, inst, sl, f.tools(ctx, it, m)); err != nil {
			return p, fmt.Errorf("provision %s on %s: %w", sl.Name, it.Slug, err)
		}
		made, err := f.Instances.CreateProvision(ctx, m, s.ID, operated.Slice{
			DBName:     sl.Name,
			DBUser:     sl.User,
			DBPassword: sl.Password,
		})
		if err != nil || !kept {
			return made, err
		}
		return made, f.Instances.Forget(ctx, m.ID, name)
	}()
	if err != nil {
		return p, err
	}
	// the pooler lists the new database, and is made if it is missing
	return p, f.SyncPooler(ctx, it)
}

// forgetLeftover drops a kept record beside live slice p: a crash right after
// the row was made leaves one.
func (f *Flow) forgetLeftover(ctx context.Context, p store.Provision) error {
	mu := f.poolerLock(p.InstanceID)
	mu.Lock()
	defer mu.Unlock()
	// dropped while we worked: the record is the drop's, not a leftover
	if _, live, err := f.Instances.ProvisionOf(ctx, p.TileID); err != nil || !live {
		return err
	}
	return f.Instances.Forget(ctx, p.InstanceID, p.DBName)
}

// refreshPoolerAfter tells a pooler that runs about a slice that went. A
// failure is not the slice's: the next deploy of the instance writes the
// config again.
func (f *Flow) refreshPoolerAfter(ctx context.Context, it store.Tile) {
	if err := f.refreshPooler(ctx, it); err != nil {
		slog.Warn("sync pooler", "tile", it.ID, "err", err)
	}
}

// address is where slice tile s sits.
func (f *Flow) address(ctx context.Context, s store.Tile) (operated.Address, error) {
	e, err := f.Envs.Get(ctx, s.EnvironmentID)
	if err != nil {
		return operated.Address{}, err
	}
	st, err := f.Stacks.Get(ctx, s.StackID)
	if err != nil {
		return operated.Address{}, err
	}
	return operated.Address{OrgID: st.OrgID, Stack: st.Slug, Env: e.Slug, Slice: s.Slug}, nil
}

// sliceName is a new slice's name: its stack, env and slug joined by the
// engine's separator, which no slug holds, spelled as the engine spells names.
// ponytail: two orgs' equal slugs, or sqlIdent's db_ prefix (stacks pg and
// db-pg), can still meet; Provision refuses the clash. A name past maxName is
// cut and carries a hash of the whole.
func sliceName(def Definition, a operated.Address) string {
	return def.SliceName(a.Stack + def.SliceSep + a.Env + def.SliceSep + a.Slice)
}

// Bind gives consumer c its own cred on slice p at access (read | write)
// and stores the outputs minted for it. A consumer holding one at another
// access is re-granted in place (user and password stay); at the same
// access nothing happens.
func (f *Flow) Bind(ctx context.Context, p store.Provision, c store.Tile, access string) (store.Binding, error) {
	// picking a free login and storing it are one step per instance, so two
	// consumers bound together cannot both take one
	mu := f.poolerLock(p.InstanceID)
	mu.Lock()
	defer mu.Unlock()
	// the slice may have been dropped while we waited
	p, err := f.Instances.GetProvision(ctx, p.ID)
	if err != nil {
		return store.Binding{}, err
	}
	bound, err := f.Instances.Bindings(ctx, p.ID)
	if err != nil {
		return store.Binding{}, err
	}
	i := slices.IndexFunc(bound, func(b store.Binding) bool {
		return b.ConsumerTileID == c.ID
	})
	m, it, e, err := f.of(ctx, p)
	if err != nil {
		return store.Binding{}, err
	}
	def := e.Definition()
	if o, imported := e.(outside); imported {
		return f.outsideBind(ctx, it, m, o, p.ID, c, access)
	}
	inst := f.facts(ctx, it, m, def)
	if i >= 0 && bound[i].Access == access {
		// same cred; its outputs follow the slice's url setting
		b := bound[i]
		want, err := f.mint(ctx, e, inst, p, b)
		if err != nil {
			return b, err
		}
		if have, err := operated.Outputs(b); err != nil || maps.Equal(have, want) {
			return b, err
		}
		return f.Instances.SetOutputs(ctx, b, want)
	}
	var others []Grant
	for j, b := range bound {
		if j != i {
			others = append(others, grant(b))
		}
	}
	if i >= 0 {
		b := bound[i]
		g := grant(b)
		g.Access = access
		if err := e.Bind(ctx, inst, slice(p), g, b.Access, others, f.tools(ctx, it, m)); err != nil {
			return b, fmt.Errorf("re-grant %s on %s: %w", b.DBUser, p.DBName, err)
		}
		return f.Instances.SetAccess(ctx, b, access)
	}
	taken, err := f.Instances.Names(ctx, m.ID)
	if err != nil {
		return store.Binding{}, err
	}
	g := Grant{
		User:     uniqueSliceName(def.SliceName(p.DBName+def.SliceSep+c.Slug), taken, def.SliceSep),
		Password: operated.Password(),
		Access:   access,
	}
	if err := e.Bind(ctx, inst, slice(p), g, "", others, f.tools(ctx, it, m)); err != nil {
		return store.Binding{}, fmt.Errorf("bind %s on %s: %w", g.User, p.DBName, err)
	}
	out, err := f.mint(ctx, e, inst, p, store.Binding{DBUser: g.User, DBPassword: g.Password})
	if err != nil {
		return store.Binding{}, err
	}
	return f.Instances.Bind(ctx, p, c.ID, operated.Cred{
		Access:   access,
		User:     g.User,
		Password: g.Password,
		Outputs:  out,
	})
}

// mint is the outputs of cred b (its user and password) on slice p, read
// through the slice tile's current url setting.
func (f *Flow) mint(ctx context.Context, e OperatedTile, inst Instance, p store.Provision, b store.Binding) (map[string]string, error) {
	st, err := f.Tiles.Get(ctx, p.TileID)
	if err != nil {
		return nil, err
	}
	as := withTile(slice(p), st)
	if _, imported := e.(outside); imported {
		if as, err = f.outsideSlice(ctx, p); err != nil {
			return nil, err
		}
	}
	as.User, as.Password = b.DBUser, b.DBPassword
	return outputs(e.Bindings(inst, as)), nil
}

// Replay re-applies every slice and binding row of instance tile it to its
// engine: Provision and Bind are check-then-create, so what the engine still
// has is re-synced to the row's current cred and what it lost (a volume
// swapped for an older copy) comes back empty. It is the step after a
// restored volume replaces the instance's data.
func (f *Flow) Replay(ctx context.Context, it store.Tile, log io.Writer) error {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return err
	}
	if o, imported := e.(outside); imported {
		return f.outsideReplay(ctx, it, m, o)
	}
	inst := f.facts(ctx, it, m, e.Definition())
	x := f.tools(ctx, it, m)
	ps, err := f.Instances.ByInstance(ctx, m.ID)
	if err != nil {
		return err
	}
	for _, p := range ps {
		st, err := f.Tiles.Get(ctx, p.TileID)
		if err != nil {
			return err
		}
		if err := e.Provision(ctx, inst, withTile(slice(p), st), x); err != nil {
			return fmt.Errorf("provision %s on %s: %w", p.DBName, it.Slug, err)
		}
		bs, err := f.Instances.Bindings(ctx, p.ID)
		if err != nil {
			return err
		}
		for i, b := range bs {
			var others []Grant
			for j, o := range bs {
				if j != i {
					others = append(others, grant(o))
				}
			}
			if err := e.Bind(ctx, inst, slice(p), grant(b), "", others, x); err != nil {
				return fmt.Errorf("bind %s on %s: %w", b.DBUser, p.DBName, err)
			}
		}
		logf(log, "re-applied %s and its %d binding(s)\n", p.DBName, len(bs))
	}
	if pe, ok := e.(pg); ok && inst.PoolerPassword != "" {
		// a restore brings the source's roles back, the pooler's included
		return pe.ensurePoolerAuth(ctx, inst, x)
	}
	return nil
}

// Republish recomputes the outputs stored on every binding of instance tile
// it (its public URL moved) and returns the consumers whose values changed.
func (f *Flow) Republish(ctx context.Context, it store.Tile) ([]string, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return nil, err
	}
	inst := f.facts(ctx, it, m, e.Definition())
	ps, err := f.Instances.ByInstance(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	var moved []string
	for _, p := range ps {
		bs, err := f.Instances.Bindings(ctx, p.ID)
		if err != nil {
			return moved, err
		}
		for _, b := range bs {
			have, err := operated.Outputs(b)
			if err != nil {
				return moved, err
			}
			want, err := f.mint(ctx, e, inst, p, b)
			if err != nil {
				return moved, err
			}
			if maps.Equal(have, want) {
				continue
			}
			if _, err := f.Instances.SetOutputs(ctx, b, want); err != nil {
				return moved, err
			}
			moved = append(moved, b.ConsumerTileID)
		}
	}
	return moved, nil
}

// Unbind drops the consumer's cred on its slice and the binding row; what
// the cred made in the database passes to the slice's owner.
func (f *Flow) Unbind(ctx context.Context, b store.Binding) error {
	p, err := f.Instances.GetProvision(ctx, b.ProvisionID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil // dropped, its bindings with it
	}
	if err != nil {
		return err
	}
	mu := f.poolerLock(p.InstanceID)
	mu.Lock()
	defer mu.Unlock()
	m, it, _, err := f.of(ctx, p)
	if err != nil {
		return err
	}
	if o, imported, err := outsideOf(m); imported {
		if err != nil {
			return err
		}
		return f.outsideUnbind(ctx, it, m, o, p.ID, b.ID)
	}
	return f.unbind(ctx, p, b.ID)
}

// unbind is Unbind for a caller holding p's instance lock.
func (f *Flow) unbind(ctx context.Context, p store.Provision, bindingID string) error {
	bs, err := f.Instances.Bindings(ctx, p.ID)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(bs, func(b store.Binding) bool { return b.ID == bindingID })
	if i < 0 {
		return nil // already gone
	}
	b := bs[i]
	m, it, e, err := f.of(ctx, p)
	if err != nil {
		return err
	}
	inst := f.facts(ctx, it, m, e.Definition())
	if err := e.Unbind(ctx, inst, slice(p), grant(b), f.tools(ctx, it, m)); err != nil {
		return fmt.Errorf("unbind %s from %s: %w", b.DBUser, p.DBName, err)
	}
	return f.Instances.Unbind(ctx, b.ID)
}

// Drop is slice p's tile going: every binding goes, then the data when drop
// (the caller's: the tile's on_remove, or an ephemeral env, which nothing
// else would ever reclaim), then the row. keep leaves the database or
// bucket on the instance and records it under the slice's address; the same
// slice added back there takes it up again.
func (f *Flow) Drop(ctx context.Context, p store.Provision, drop bool, log io.Writer) error {
	m, err := f.Instances.Get(ctx, p.InstanceID)
	if err != nil {
		return err
	}
	if o, imported, err := outsideOf(m); imported {
		if err != nil {
			return err
		}
		return f.outsideDrop(ctx, m, o, p, drop, log)
	}
	if err := f.drop(ctx, p, drop, log); err != nil {
		return err
	}
	// after drop's lock is released: the pooler sync takes it too
	if _, it, _, err := f.of(ctx, p); err == nil {
		f.refreshPoolerAfter(ctx, it)
	}
	return nil
}

// drop is Drop under the instance lock, so no consumer binds halfway through.
func (f *Flow) drop(ctx context.Context, p store.Provision, drop bool, log io.Writer) error {
	mu := f.poolerLock(p.InstanceID)
	mu.Lock()
	defer mu.Unlock()
	addr := func() (operated.Address, error) {
		t, err := f.Tiles.Get(ctx, p.TileID)
		if err != nil {
			return operated.Address{}, err
		}
		return f.address(ctx, t)
	}
	// before anything goes: data kept without its address is never found again
	if !drop {
		if _, err := addr(); err != nil {
			return err
		}
	}
	bs, err := f.Instances.Bindings(ctx, p.ID)
	if err != nil {
		return err
	}
	for _, b := range bs {
		if err := f.unbind(ctx, p, b.ID); err != nil {
			return err
		}
	}
	if drop {
		m, it, e, err := f.of(ctx, p)
		if err != nil {
			return err
		}
		if err := e.Drop(ctx, f.facts(ctx, it, m, e.Definition()), slice(p), f.tools(ctx, it, m)); err != nil {
			return fmt.Errorf("drop %s: %w", p.DBName, err)
		}
		if err := f.Instances.Forget(ctx, p.InstanceID, p.DBName); err != nil {
			return err
		}
		logf(log, "dropped %s\n", p.DBName)
	} else {
		a, err := addr() // again: a rename while the bindings went moved it
		if err != nil {
			return err
		}
		if err := f.Instances.Keep(ctx, p.InstanceID, a, p.DBName); err != nil {
			return err
		}
		logf(log, "kept %s on the instance (on_remove: keep)\n", p.DBName)
	}
	return f.Instances.DeleteProvision(ctx, p.ID)
}

// Teardown removes the instance's row: refused while slices live on it
// unless force, which drops them all. It runs before the container goes,
// so the engine can still reach it and a refusal leaves the instance
// running; the caller removes the container, then the instance network
// (Docker refuses that while anything sits on it). A failed drop is logged,
// not fatal: the rows go either way.
func (f *Flow) Teardown(ctx context.Context, it store.Tile, force bool, log io.Writer) error {
	m, _, err := f.instance(ctx, it.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if f.Members != nil {
		// their volumes and networks are on other nodes: removed first, by
		// the verb that made them
		if ms, err := f.Members.List(ctx, m.ID); err != nil {
			return err
		} else if opmember.HasReplica(ms) {
			return errs.Conflictf("%s has standbys: remove them first", it.Slug)
		}
	}
	held, err := f.Instances.Teardown(ctx, m, force)
	if err != nil {
		return err
	}
	for _, p := range held {
		// forced: the data goes with its instance
		if err := f.Drop(ctx, p, true, log); err != nil {
			// an imported engine's data and logins would be left behind unseen
			if m.OperatorRevisionID != nil {
				return fmt.Errorf("drop %s: %w", p.DBName, err)
			}
			logf(log, "drop %s: %v (the row goes anyway)\n", p.DBName, err)
		}
	}
	if m.OperatorRevisionID != nil {
		mu := f.poolerLock(m.ID)
		mu.Lock()
		defer mu.Unlock()
		// before the rows go: the volume stays, and the engine's data in it
		// is owned by these slot ids
		if err := f.saveKept(ctx, it, m); err != nil {
			return err
		}
	}
	return f.Instances.Delete(ctx, m.ID)
}

// saveKept writes m's kept data records and their slots onto its volumes. A
// record m cannot take stays as it is.
func (f *Flow) saveKept(ctx context.Context, it store.Tile, m store.OperatedInstance) error {
	all, err := f.Volumes.List(ctx, volume.Scope{Kind: "env", ID: it.EnvironmentID})
	if err != nil {
		return err
	}
	vs := slices.DeleteFunc(all, func(v store.Volume) bool {
		return v.InstanceID == nil || *v.InstanceID != m.ID || operated.ForeignKeptData(m, v.KeptSlots)
	})
	// a deploy that stopped halfway through taking a record left fewer rows
	// than it holds: finish that first, or they are written over it
	if err := f.takeKeptLocked(ctx, m, vs); err != nil {
		return err
	}
	data, err := f.Instances.KeptData(ctx, m)
	if err != nil {
		return err
	}
	for _, v := range vs {
		// nothing kept: only an earlier try's own record goes
		if data != "" || operated.WroteKeptData(m, v.KeptSlots) {
			if err := f.Volumes.SetKeptSlots(ctx, v, data); err != nil {
				return err
			}
		}
	}
	return nil
}

// SliceWord is a slice tile's status word: its instance's (leaf/tile State)
// once provisioned, "none" before.
func (f *Flow) SliceWord(ctx context.Context, s store.Tile) (string, error) {
	p, ok, err := f.Instances.ProvisionOf(ctx, s.ID)
	if err != nil || !ok {
		return "none", err
	}
	m, err := f.Instances.Get(ctx, p.InstanceID)
	if err != nil {
		return "", err
	}
	it, err := f.Tiles.Get(ctx, m.TileID)
	if err != nil {
		return "", err
	}
	st, err := f.Tiles.State(ctx, it)
	if err != nil {
		return "", err
	}
	word, err := f.Word(ctx, it, st)
	if word == "running" && p.State == "pending" {
		word = "starting"
	}
	if word == "running" && p.State == "deleting" {
		word = "removing"
	}
	return word, err
}

// Backup and Restore expose the engine's argv for flow/backup.
func (f *Flow) Backup(ctx context.Context, it store.Tile, method string) ([]string, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return nil, err
	}
	return e.Backup(method, f.facts(ctx, it, m, e.Definition())), nil
}

func (f *Flow) Restore(ctx context.Context, it store.Tile, method, target string) ([]string, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return nil, err
	}
	def := e.Definition()
	if target == "" {
		target = def.AdminDB
	}
	return e.Restore(method, target, f.facts(ctx, it, m, def)), nil
}

// DumpMarker is the first line an engine's whole-instance dump starts with,
// "" when its dumps are not whole-instance ones.
func (f *Flow) DumpMarker(ctx context.Context, it store.Tile) (string, error) {
	_, e, err := f.instance(ctx, it.ID)
	if m, ok := e.(interface{ DumpMarker() string }); ok {
		return m.DumpMarker(), err
	}
	return "", err
}

// Methods are the backup methods the tile's engine offers.
// "base" is offered only while point-in-time recovery is on.
func (f *Flow) Methods(ctx context.Context, it store.Tile) ([]string, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(e.Definition().Backups), func(b string) bool {
		return b == "base" && m.PITRDays <= 0
	}), nil
}

// WalStart is the argv that prints the WAL segment being written, nil when
// the engine has none.
func (f *Flow) WalStart(ctx context.Context, it store.Tile) ([]string, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return nil, err
	}
	if w, ok := e.(interface{ WalStartArgv(Instance) []string }); ok {
		return w.WalStartArgv(f.facts(ctx, it, m, e.Definition())), nil
	}
	return nil, nil
}

// WalStop is the argv that prints the WAL segment a finished base backup
// ended in, nil when the engine has none.
func (f *Flow) WalStop(ctx context.Context, it store.Tile) ([]string, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return nil, err
	}
	if w, ok := e.(interface{ WalStopArgv(Instance) []string }); ok {
		return w.WalStopArgv(f.facts(ctx, it, m, e.Definition())), nil
	}
	return nil, nil
}

// recoverer is an engine that restores to a point in time.
type recoverer interface {
	RecoveryConf(i Instance, at time.Time) string
	InRecoveryArgv(Instance) []string
	SettleArgv(Instance) []string
}

// RecoveryConf is the postgresql.auto.conf text that replays the restored
// WAL up to at (zero = all of it), the dir, under the data directory, the
// WAL files are laid in, and where the data directory sits in the data
// volume ("" or 18/docker, see PGDataPrefix).
func (f *Flow) RecoveryConf(ctx context.Context, it store.Tile, at time.Time) (conf, walDir, prefix string, err error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return "", "", "", err
	}
	r, ok := e.(recoverer)
	if !ok {
		return "", "", "", errs.Invalidf("engine", "%s has no point-in-time recovery", it.Slug)
	}
	i := f.facts(ctx, it, m, e.Definition())
	return r.RecoveryConf(i, at), PGRestoreWalDir, PGDataPrefix(i.Major), nil
}

// WalDir is the instance's own WAL directory in its container, where a
// promoted restore's timeline history file lives.
func (f *Flow) WalDir(ctx context.Context, it store.Tile) (string, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return "", err
	}
	return PGWalDir(f.facts(ctx, it, m, e.Definition()).Major), nil
}

// Recovering says whether the instance is still replaying WAL. An error is
// "not answering yet", not a verdict.
func (f *Flow) Recovering(ctx context.Context, it store.Tile) (bool, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return false, err
	}
	r, ok := e.(recoverer)
	if !ok {
		return false, nil
	}
	out, err := f.tools(ctx, it, m).Exec(ctx, r.InRecoveryArgv(f.facts(ctx, it, m, e.Definition())))
	if err != nil {
		return true, err
	}
	return strings.TrimSpace(out) != "f", nil
}

// Settle clears what a finished recovery left behind.
func (f *Flow) Settle(ctx context.Context, it store.Tile) error {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return err
	}
	r, ok := e.(recoverer)
	if !ok {
		return nil
	}
	_, err = f.tools(ctx, it, m).Exec(ctx, r.SettleArgv(f.facts(ctx, it, m, e.Definition())))
	return err
}

// ArchiverFailed is how many times archive_command has failed so far.
func (f *Flow) ArchiverFailed(ctx context.Context, it store.Tile) (int64, error) {
	m, e, err := f.instance(ctx, it.ID)
	if err != nil {
		return 0, err
	}
	a, ok := e.(interface{ ArchiverArgv(Instance) []string })
	if !ok {
		return 0, nil
	}
	out, err := f.tools(ctx, it, m).Exec(ctx, a.ArchiverArgv(f.facts(ctx, it, m, e.Definition())))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// of is the instance a provision lives on: its row, its tile and engine.
func (f *Flow) of(ctx context.Context, p store.Provision) (store.OperatedInstance, store.Tile, OperatedTile, error) {
	m, err := f.Instances.Get(ctx, p.InstanceID)
	if err != nil {
		return m, store.Tile{}, nil, err
	}
	it, err := f.Tiles.Get(ctx, m.TileID)
	if err != nil {
		return m, it, nil, err
	}
	e, err := EngineOf(m)
	return m, it, e, err
}

func (f *Flow) instance(ctx context.Context, tileID string) (store.OperatedInstance, OperatedTile, error) {
	m, err := f.Instances.GetByTile(ctx, tileID)
	if err != nil {
		return m, nil, err
	}
	e, err := EngineOf(m)
	return m, e, err
}

// facts is the instance as an engine sees it. Consumers dial its alias on
// the instance network; its port is the engine's.
func (f *Flow) facts(ctx context.Context, t store.Tile, m store.OperatedInstance, def Definition) Instance {
	i := Instance{
		ID:            m.ID,
		Slug:          t.Slug,
		Engine:        m.Engine,
		AdminUser:     m.AdminUser,
		AdminPassword: m.AdminPassword,
		AdminDB:       def.AdminDB,
		Host:          alias(t, m),
		Port:          def.Port,
		PITRDays:      m.PITRDays,
		ArchiveEpoch:  m.ArchiveEpoch,
		Major:         m.Major,
		MemMB:         t.MemLimitMB,
		Settings:      m.Settings,
		Preload:       m.Preload,
		Extensions:    m.Extensions,

		PoolerPassword: m.PoolerPassword,
		ReplPassword:   m.ReplPassword,
	}
	if f.PublicBase != nil {
		i.PublicBase = f.PublicBase(ctx, t)
	}
	return i
}

// withNodeMem adds the node's memory and its free disk to i. Apart from
// facts: asking the node is not free, and only the computed settings and the
// slot cap read them.
func (f *Flow) withNodeMem(ctx context.Context, t store.Tile, i Instance) Instance {
	if f.NodeMemMB != nil {
		i.NodeMemMB = f.NodeMemMB(ctx, t)
	}
	if f.NodeDiskMB != nil {
		i.DiskFreeMB = f.NodeDiskMB(ctx, t)
	}
	if f.NodeDiskTotalMB != nil {
		i.DiskTotalMB = f.NodeDiskTotalMB(ctx, t)
	}
	if features(i.Engine).Replicas {
		i.SlotKeepMB = slotKeepMB(i.DiskFreeMB, i.DiskTotalMB)
	}
	return i
}

// tools reach the instance: exec in its first running replica, and the S3
// API at its endpoint (the row's, else the tile itself, see S3).
func (f *Flow) tools(ctx context.Context, t store.Tile, m store.OperatedInstance) Tools {
	x := Tools{
		Exec: func(ctx context.Context, cmd []string) (string, error) {
			cs, err := f.Tiles.Replicas(ctx, t)
			if err != nil {
				return "", err
			}
			for _, c := range cs {
				if c.State == "running" {
					return f.Tiles.Exec(ctx, t.ID, c.ID, cmd)
				}
			}
			return "", errs.Conflictf("%s is not running", t.Slug)
		},
		ExecIn: func(ctx context.Context, cmd []string, stdin string) (string, error) {
			out, wait, err := f.Tiles.Stream(ctx, t, cmd, strings.NewReader(stdin))
			if err != nil {
				return "", err
			}
			b, _ := io.ReadAll(out)
			err = wait()
			if x, ok := docker.IsExit(err); ok {
				return string(b), errors.New(stderrTail(x))
			}
			return string(b), err
		},
	}
	if f.S3 != nil {
		x.S3 = f.S3(t, m.Endpoint, m.AdminUser, m.AdminPassword)
	}
	return x
}

func slice(p store.Provision) Slice {
	return Slice{
		Name:     p.DBName,
		User:     p.DBUser,
		Password: p.DBPassword,
		Public:   p.Public,
	}
}

// withTile lays slice tile t's protection and url settings over s, so every
// Provision (deploy, replay, a settings edit) writes the same ones.
func withTile(s Slice, t store.Tile) Slice {
	s.VersionDays = s3.DefaultVersionDays
	if t.VersionDays != nil {
		s.VersionDays = *t.VersionDays
	}
	if t.QuotaGB != nil {
		s.QuotaBytes = int64(*t.QuotaGB) << 30
	}
	s.CORS = t.CORSOrigins
	s.Extensions = t.Extensions
	s.Pooled = tile.URLOf(t) == tile.Pooled
	return s
}

// Resync writes slice tile s's settings to its bucket now, without a
// deploy; a slice not yet provisioned has nothing to write.
func (f *Flow) Resync(ctx context.Context, s store.Tile) error {
	if cur, err := f.Tiles.Get(ctx, s.ID); err == nil {
		s = cur // the latest row, whatever the caller read
	}
	p, ok, err := f.Instances.ProvisionOf(ctx, s.ID)
	if err != nil || !ok {
		return err
	}
	m, it, e, err := f.of(ctx, p)
	if err != nil {
		return err
	}
	if _, imported := e.(outside); imported {
		return nil // no slice setting reaches an imported engine
	}
	return e.Provision(ctx, f.facts(ctx, it, m, e.Definition()), withTile(slice(p), s), f.tools(ctx, it, m))
}

var errNotBucket = errors.New("this slice is not a bucket")

// bucket is provision p's S3 client and bucket name.
func (f *Flow) bucket(ctx context.Context, p store.Provision) (S3Admin, error) {
	m, it, _, err := f.of(ctx, p)
	if err != nil {
		return nil, err
	}
	if x := f.tools(ctx, it, m); features(m.Engine).Buckets && x.S3 != nil {
		return x.S3, nil
	}
	return nil, errNotBucket
}

// Sizes is the bucket's current bytes and its old versions' bytes.
func (f *Flow) Sizes(ctx context.Context, p store.Provision) (current, old int64, err error) {
	c, err := f.bucket(ctx, p)
	if err != nil {
		return 0, 0, err
	}
	return c.Sizes(ctx, p.DBName)
}

// RestoreBucket copies, for every key under prefix (or the one key, exact), the
// version that was current at at back on top as a new version. It never
// deletes, and it is per file, not atomic: a failed file is counted and
// the rest go on. The job log gets a line per hundred files, the outage notes
// and, in every case (done, stopped, cancelled), the total.
func (f *Flow) RestoreBucket(ctx context.Context, p store.Provision, prefix string, exact bool, at time.Time, log io.Writer) error {
	c, err := f.bucket(ctx, p)
	if err != nil {
		return err
	}
	done := 0
	r, err := c.Restore(ctx, p.DBName, prefix, exact, at, func(r s3.RestoreResult) {
		if done++; done%100 == 0 {
			logf(log, "%d files done, %d restored\n", done, r.Restored)
		}
	}, func(line string) { logf(log, "%s\n", line) })
	if err != nil && r == (s3.RestoreResult{}) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err // nothing was done: the listing failed
	}
	var left []string
	for _, c := range []struct {
		n    int
		what string
	}{{r.Failed, "failed"}, {r.NotTried, "not tried"}, {r.Changed, "changed during the restore, left alone"}} {
		if c.n > 0 {
			left = append(left, fmt.Sprintf("%d %s", c.n, c.what))
		}
	}
	logf(log, "restored %d, left %d alone (not there then, or already that version)%s\n", r.Restored, r.Skipped, prefixed(", ", left))
	if err != nil {
		return err
	}
	if r.Failed > 0 || r.NotTried > 0 {
		var parts []string
		if r.Failed > 0 {
			parts = append(parts, fmt.Sprintf("%d files failed", r.Failed))
		}
		if r.NotTried > 0 {
			parts = append(parts, fmt.Sprintf("%d not tried", r.NotTried))
		}
		return fmt.Errorf("%s, the first: %w", strings.Join(parts, ", "), r.Err)
	}
	return nil
}

// prefixed is sep and the parts joined with ", ", "" for none.
func prefixed(sep string, parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	return sep + strings.Join(parts, ", ")
}

func grant(b store.Binding) Grant {
	return Grant{
		User:     b.DBUser,
		Password: b.DBPassword,
		Access:   b.Access,
	}
}

func outputs(bs []Binding) map[string]string {
	out := make(map[string]string, len(bs))
	for _, b := range bs {
		out[b.Name] = b.Value
	}
	return out
}

// logf writes a line to the job log; a log write failing never fails the work.
func logf(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

// CheckImage refuses t's image when it is another major than the instance's
// data (or names none): what a deploy would refuse, said at the edit.
func (f *Flow) CheckImage(ctx context.Context, t store.Tile) error {
	m, e, err := f.instance(ctx, t.ID)
	if err != nil {
		return err
	}
	return checkMajor(e.Definition(), m, t)
}
