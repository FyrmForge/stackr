// Package operated owns operated instances (engine, admin credentials,
// endpoint, allow list, env pairs), their provisions (one per slice tile:
// the database or bucket and its owner cred) and the bindings on them (one
// per consumer: its own cred at read or write, and the outputs minted for
// it), plus the record of data kept after its slice went. The instance
// container is a plain tile (leaf/tile); engines and their commands live in
// flow/operated.
package operated

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/address"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Leaf struct {
	instances  store.OperatedInstanceStore
	provisions store.ProvisionStore
	bindings   store.BindingStore
	kept       store.KeptSliceStore
	slots      store.OperatedSlotStore
}

func New(
	instances store.OperatedInstanceStore,
	provisions store.ProvisionStore,
	bindings store.BindingStore,
	kept store.KeptSliceStore,
	slots store.OperatedSlotStore,
) *Leaf {
	return &Leaf{
		instances:  instances,
		provisions: provisions,
		bindings:   bindings,
		kept:       kept,
		slots:      slots,
	}
}

func secret() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Network is the instance's own Docker network: the instance container
// sits on it and every consumer of one of its slices joins it, whatever env
// or stack the consumer is in.
func Network(instanceID string) string {
	return "stackr-operated-" + instanceID
}

// Alias is the instance's name for consumers: on its network on the same
// node, an ExtraHosts line to its VIP from another node. Not the bare slug: a
// consumer's own env may hold a tile of that slug.
func Alias(slug, instanceID string) string {
	return slug + "-" + instanceID[:min(8, len(instanceID))]
}

// Create makes the instance row for an operated tile, with a fresh admin
// password and no allow list (the tile's own env only). endpoint is where
// the S3 API is reached, "" = the tile's alias.
func (l *Leaf) Create(
	ctx context.Context,
	tileID, engine, adminUser, endpoint string,
) (store.OperatedInstance, error) {
	return l.create(ctx, tileID, engine, adminUser, endpoint, "")
}

// CreateFromRevision is Create for an instance that runs an operator
// revision.
func (l *Leaf) CreateFromRevision(
	ctx context.Context,
	tileID, engine, adminUser, endpoint, revisionID string,
) (store.OperatedInstance, error) {
	return l.create(ctx, tileID, engine, adminUser, endpoint, revisionID)
}

func (l *Leaf) create(
	ctx context.Context,
	tileID, engine, adminUser, endpoint, revisionID string,
) (store.OperatedInstance, error) {
	if engine == "" || adminUser == "" {
		return store.OperatedInstance{}, errs.Invalidf("engine", "an instance needs an engine and an admin user")
	}
	m := store.OperatedInstance{
		ID:            uuid.NewString(),
		TileID:        tileID,
		Engine:        engine,
		AdminUser:     adminUser,
		AdminPassword: secret(),
		Endpoint:      endpoint,
		SyncLimitMS:   10,
		CreatedAt:     time.Now().UTC(),
	}
	if revisionID != "" {
		m.OperatorRevisionID = &revisionID
	}
	return m, l.instances.Create(ctx, m)
}

func (l *Leaf) Get(ctx context.Context, id string) (store.OperatedInstance, error) {
	return l.instances.Get(ctx, id)
}

func (l *Leaf) GetByTile(ctx context.Context, tileID string) (store.OperatedInstance, error) {
	return l.instances.GetByTile(ctx, tileID)
}

func (l *Leaf) SetEndpoint(
	ctx context.Context,
	m store.OperatedInstance,
	endpoint string,
) (store.OperatedInstance, error) {
	m.Endpoint = endpoint
	return m, l.instances.UpdateCore(ctx, m)
}

// WithPITR are the instances that archive for point-in-time recovery.
func (l *Leaf) WithPITR(ctx context.Context) ([]store.OperatedInstance, error) {
	return l.instances.ListPITR(ctx)
}

// WithEngine are the instances of one engine.
func (l *Leaf) WithEngine(ctx context.Context, engine string) ([]store.OperatedInstance, error) {
	return l.instances.ListEngine(ctx, engine)
}

// SetPITR stores the instance's point-in-time recovery window; the caller
// redeploys the instance for archiving to follow.
func (l *Leaf) SetPITR(ctx context.Context, m store.OperatedInstance, days int) (store.OperatedInstance, error) {
	if days < 0 || days > 365 {
		return m, errs.Invalidf("days", "the window is off or 1 to 365 days")
	}
	m.PITRDays = days
	return m, l.instances.UpdateCore(ctx, m)
}

// SetSync stores the instance's synchronous replication choice; the watch
// tick makes it live.
func (l *Leaf) SetSync(ctx context.Context, m store.OperatedInstance, prefer bool, limitMS int, required bool) (store.OperatedInstance, error) {
	if limitMS < 1 || limitMS > 10000 {
		return m, errs.Invalidf("limit", "The limit is 1 to 10000 ms")
	}
	m.PreferSync, m.SyncLimitMS, m.SyncRequired = prefer, limitMS, required
	return m, l.instances.UpdateCore(ctx, m)
}

// SetMajor records the postgres major the instance is made with.
func (l *Leaf) SetMajor(ctx context.Context, m store.OperatedInstance, major int) (store.OperatedInstance, error) {
	m.Major = major
	return m, l.instances.UpdateCore(ctx, m)
}

// SetPoolerPassword stores the pooler role's password.
func (l *Leaf) SetPoolerPassword(ctx context.Context, m store.OperatedInstance, password string) (store.OperatedInstance, error) {
	m.PoolerPassword = password
	return m, l.instances.UpdateCore(ctx, m)
}

// SetReplPassword stores the replication role's password.
func (l *Leaf) SetReplPassword(ctx context.Context, m store.OperatedInstance, password string) (store.OperatedInstance, error) {
	m.ReplPassword = password
	return m, l.instances.UpdateCore(ctx, m)
}

// SetSettings replaces the instance's own settings (the engine's checks are
// the caller's). The caller applies them to the running instance.
func (l *Leaf) SetSettings(ctx context.Context, m store.OperatedInstance, settings map[string]string) (store.OperatedInstance, error) {
	m.Settings = settings
	return m, l.instances.UpdateCore(ctx, m)
}

// SetAllow replaces the instance's allow list. Every entry is checked
// against the instance's own org first; a bad one leaves the row as it was.
// Nothing is torn down: a slice the list no longer admits fails its
// consumers' next deploy with the reason.
// ponytail: no eager revoke; a running consumer keeps its cred until then.
func (l *Leaf) SetAllow(
	ctx context.Context,
	m store.OperatedInstance,
	orgSlug string,
	list []string,
) (store.OperatedInstance, error) {
	if _, err := address.ParseAllow(orgSlug, list); err != nil {
		return m, err
	}
	m.Allow = list
	return m, l.instances.UpdateCore(ctx, m)
}

// SetEnvPairs replaces the instance's consumer env name → own env name map.
func (l *Leaf) SetEnvPairs(
	ctx context.Context,
	m store.OperatedInstance,
	pairs map[string]string,
) (store.OperatedInstance, error) {
	for k, v := range pairs {
		for _, name := range []string{k, v} {
			if !slug.Valid(name) {
				return m, errs.Invalidf("env_pairs", "%s is not an environment name. Use lower-case letters, digits and single hyphens.", name)
			}
		}
	}
	m.EnvPairs = pairs
	return m, l.instances.UpdateCore(ctx, m)
}

// Teardown is step one of removing an instance: refused while slices are
// held unless force (the caller's, never a constant), else the slices the
// flow must drop before the container goes.
func (l *Leaf) Teardown(ctx context.Context, m store.OperatedInstance, force bool) ([]store.Provision, error) {
	held, err := l.provisions.ListByInstance(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	if !force {
		if err := slicesLive(len(held)); err != nil {
			return nil, err
		}
	}
	return held, nil
}

// Deletable refuses removing m while slices live on it: the ones cut from
// it, plus aimed, the slice tiles not cut yet whose target resolves to it
// (the caller resolves them). Deleting it would leave them pointing at
// nothing.
func (l *Leaf) Deletable(ctx context.Context, m store.OperatedInstance, aimed int) error {
	held, err := l.provisions.ListByInstance(ctx, m.ID)
	if err != nil {
		return err
	}
	return slicesLive(len(held) + aimed)
}

func slicesLive(n int) error {
	switch n {
	case 0:
		return nil
	case 1:
		return errs.Conflictf("A slice still lives on this database. Delete its slice tile first.")
	}
	return errs.Conflictf("%d slices still live on this database. Delete their slice tiles first.", n)
}

// Delete removes the instance row; every provision still pointing at it
// goes with it (cascade), dropped by the engine or not, so none outlives it.
func (l *Leaf) Delete(ctx context.Context, id string) error {
	return l.instances.Delete(ctx, id)
}

// Slice is a new provision as the flow built it (name uniquified against
// Names, the owner cred from Password).
type Slice struct {
	DBName     string
	DBUser     string
	DBPassword string
	Public     bool
}

// Password is a fresh cred password.
func Password() string {
	return secret()
}

// Address is where a slice sits, which outlives its rows. OrgID because stack
// slugs are unique per org only, and an instance can serve several.
type Address struct {
	OrgID, Stack, Env, Slice string
}

// Keep records that dbName stays on the instance with no slice holding it.
func (l *Leaf) Keep(ctx context.Context, instanceID string, a Address, dbName string) error {
	return l.kept.Put(ctx, store.KeptSlice{
		ID:         uuid.NewString(),
		InstanceID: instanceID,
		OrgID:      a.OrgID,
		StackSlug:  a.Stack,
		EnvSlug:    a.Env,
		SliceSlug:  a.Slice,
		DBName:     dbName,
		CreatedAt:  time.Now().UTC(),
	})
}

// Kept is the name of the data kept for address a, the newest when there are
// several; false when there is none.
func (l *Leaf) Kept(ctx context.Context, instanceID string, a Address) (string, bool, error) {
	ks, err := l.kept.ListByInstance(ctx, instanceID)
	if err != nil {
		return "", false, err
	}
	var newest store.KeptSlice
	for _, k := range ks {
		if (Address{k.OrgID, k.StackSlug, k.EnvSlug, k.SliceSlug}) == a && k.CreatedAt.After(newest.CreatedAt) {
			newest = k
		}
	}
	return newest.DBName, newest.DBName != "", nil
}

// Move follows a renamed stack or env on every instance: from.Env "" = the
// stack was renamed. Slice is not used.
func (l *Leaf) Move(ctx context.Context, from, to Address) error {
	return l.kept.Move(ctx, from.OrgID, from.Stack, from.Env, to.Stack, to.Env)
}

// Forget drops the kept record of dbName: a slice holds it again, or it is
// gone.
func (l *Leaf) Forget(ctx context.Context, instanceID, dbName string) error {
	return l.kept.DeleteByName(ctx, instanceID, dbName)
}

// Names are every name taken on the instance, for picking a new one: the live
// ones and the kept data's (a kept database still has its owner role).
func (l *Leaf) Names(ctx context.Context, instanceID string) ([]string, error) {
	names, err := l.LiveNames(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	kept, err := l.KeptNames(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	return append(names, kept...), nil
}

// KeptNames are the names whose data is kept.
func (l *Leaf) KeptNames(ctx context.Context, instanceID string) ([]string, error) {
	ks, err := l.kept.ListByInstance(ctx, instanceID)
	var names []string
	for _, k := range ks {
		names = append(names, k.DBName)
	}
	return names, err
}

// LiveNames are the database, bucket and user names the slices and bindings
// hold.
func (l *Leaf) LiveNames(ctx context.Context, instanceID string) ([]string, error) {
	ps, err := l.provisions.ListByInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range ps {
		names = append(names, p.DBName, p.DBUser)
		bs, err := l.bindings.ListByProvision(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range bs {
			names = append(names, b.DBUser)
		}
	}
	return names, nil
}

// CreateProvision records slice tile sliceTileID's database or bucket on m
// after the engine made it. One per slice tile.
func (l *Leaf) CreateProvision(
	ctx context.Context,
	m store.OperatedInstance,
	sliceTileID string,
	s Slice,
) (store.Provision, error) {
	return l.createProvision(ctx, m, sliceTileID, s, "")
}

// CreatePendingProvision is CreateProvision in state pending: the engine has
// not finished with the slice yet.
func (l *Leaf) CreatePendingProvision(
	ctx context.Context,
	m store.OperatedInstance,
	sliceTileID string,
	s Slice,
) (store.Provision, error) {
	return l.createProvision(ctx, m, sliceTileID, s, "pending")
}

func (l *Leaf) createProvision(
	ctx context.Context,
	m store.OperatedInstance,
	sliceTileID string,
	s Slice,
	state string,
) (store.Provision, error) {
	if s.DBName == "" || s.DBUser == "" {
		return store.Provision{}, errs.Invalidf("slice", "a slice needs a name and a user")
	}
	if p, ok, err := l.ProvisionOf(ctx, sliceTileID); err != nil || ok {
		if ok {
			err = errs.Conflictf("this slice tile already has %s", p.DBName)
		}
		return store.Provision{}, err
	}
	p := store.Provision{
		ID:         uuid.NewString(),
		TileID:     sliceTileID,
		InstanceID: m.ID,
		DBName:     s.DBName,
		DBUser:     s.DBUser,
		DBPassword: s.DBPassword,
		Public:     s.Public,
		State:      state,
		CreatedAt:  time.Now().UTC(),
	}
	return p, l.provisions.Create(ctx, p)
}

// stateOK are the states a provision or binding may hold: empty is settled.
func stateOK(state string) error {
	switch state {
	case "", "pending", "deleting":
		return nil
	}
	return errs.Invalidf("state", "must be settled, pending or deleting")
}

// SetProvisionState records the provision's state and why it is in it.
func (l *Leaf) SetProvisionState(ctx context.Context, p store.Provision, state, reason string) (store.Provision, error) {
	if err := stateOK(state); err != nil {
		return p, err
	}
	p.State, p.StateReason = state, reason
	return p, l.provisions.SetState(ctx, p.ID, state, reason)
}

// ProvisionOf is the slice tile's provision; false when it has none yet.
func (l *Leaf) ProvisionOf(ctx context.Context, sliceTileID string) (store.Provision, bool, error) {
	p, err := l.provisions.GetByTile(ctx, sliceTileID)
	if errors.Is(err, errs.ErrNotFound) {
		return p, false, nil
	}
	return p, err == nil, err
}

func (l *Leaf) GetProvision(ctx context.Context, id string) (store.Provision, error) {
	return l.provisions.Get(ctx, id)
}

func (l *Leaf) ByInstance(ctx context.Context, instanceID string) ([]store.Provision, error) {
	return l.provisions.ListByInstance(ctx, instanceID)
}

// SetPublic flips public read. A public slice needs the instance to have a
// public base URL (fact), or browsers could not reach it anyway.
func (l *Leaf) SetPublic(
	ctx context.Context,
	p store.Provision,
	public bool,
	publicBase string,
) (store.Provision, error) {
	if public && publicBase == "" {
		return p, errs.Refusedf("give the instance a public domain before making a slice public")
	}
	p.Public = public
	return p, l.provisions.Update(ctx, p)
}

// DeleteProvision removes a slice's row once the engine dropped or kept it;
// its bindings go with it (cascade).
func (l *Leaf) DeleteProvision(ctx context.Context, id string) error {
	return l.provisions.Delete(ctx, id)
}

// ForConsumer are the provisions the consumer holds a binding on.
func (l *Leaf) ForConsumer(ctx context.Context, consumerTileID string) ([]store.Provision, error) {
	bs, err := l.bindings.ListByConsumer(ctx, consumerTileID)
	if err != nil {
		return nil, err
	}
	var out []store.Provision
	for _, b := range bs {
		p, err := l.provisions.Get(ctx, b.ProvisionID)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// Bound are the consumer's bindings, by slice tile id.
func (l *Leaf) Bound(ctx context.Context, consumerTileID string) (map[string]store.Binding, error) {
	bs, err := l.bindings.ListByConsumer(ctx, consumerTileID)
	if err != nil {
		return nil, err
	}
	out := map[string]store.Binding{}
	for _, b := range bs {
		p, err := l.provisions.Get(ctx, b.ProvisionID)
		if err != nil {
			return nil, err
		}
		out[p.TileID] = b
	}
	return out, nil
}

// Bindings are every consumer's binding on one slice.
func (l *Leaf) Bindings(ctx context.Context, provisionID string) ([]store.Binding, error) {
	return l.bindings.ListByProvision(ctx, provisionID)
}

// Outputs are the values minted for one binding's cred (url and
// the rest), what the consumer's refs to its slice resolve to.
func Outputs(b store.Binding) (map[string]string, error) {
	out := map[string]string{}
	if b.Outputs == "" {
		return out, nil
	}
	return out, json.Unmarshal([]byte(b.Outputs), &out)
}

// Direct rewrites a slice's outputs for a consumer that cannot reach the
// pooler: every _pooled value and every name that has a _direct form
// (url, host, port, the _read ones) becomes the direct value.
// keepReadPooled leaves the _read_pooled ones: the consumer reads through a
// standby's pooler on its own node.
// ponytail: the pooler has no cross-node VIP yet, so a consumer on another
// node than the instance gets direct values (phase 2: a pooler VIP).
func Direct(out map[string]string, keepReadPooled bool) {
	for k := range out {
		if keepReadPooled && strings.HasSuffix(k, "_read_pooled") {
			continue
		}
		if d, ok := out[strings.TrimSuffix(k, "_pooled")+"_direct"]; ok && !strings.HasSuffix(k, "_direct") {
			out[k] = d
		}
	}
}

// Cred is a consumer's cred on a slice as the engine minted it.
type Cred struct {
	Access   string // read | write
	User     string
	Password string
	Outputs  map[string]string
}

// Bind records consumer consumerTileID's cred on p after the engine minted
// it. One per consumer per slice.
func (l *Leaf) Bind(
	ctx context.Context,
	p store.Provision,
	consumerTileID string,
	c Cred,
) (store.Binding, error) {
	return l.bind(ctx, p, consumerTileID, c, "")
}

// BindPending is Bind in state pending: the engine has not finished the cred.
func (l *Leaf) BindPending(
	ctx context.Context,
	p store.Provision,
	consumerTileID string,
	c Cred,
) (store.Binding, error) {
	return l.bind(ctx, p, consumerTileID, c, "pending")
}

func (l *Leaf) bind(
	ctx context.Context,
	p store.Provision,
	consumerTileID string,
	c Cred,
	state string,
) (store.Binding, error) {
	if c.Access != "read" && c.Access != "write" {
		return store.Binding{}, errs.Invalidf("access", "must be read or write")
	}
	out, err := json.Marshal(c.Outputs)
	if err != nil {
		return store.Binding{}, err
	}
	b := store.Binding{
		ID:             uuid.NewString(),
		ProvisionID:    p.ID,
		ConsumerTileID: consumerTileID,
		Access:         c.Access,
		DBUser:         c.User,
		DBPassword:     c.Password,
		Outputs:        string(out),
		State:          state,
		CreatedAt:      time.Now().UTC(),
	}
	return b, l.bindings.Create(ctx, b)
}

// SetBindingState records the binding's state, why it is in it and the
// access the consumer asks for while it is pending. The cred stays.
func (l *Leaf) SetBindingState(ctx context.Context, b store.Binding, state, reason, wantAccess string) (store.Binding, error) {
	if err := stateOK(state); err != nil {
		return b, err
	}
	if wantAccess != "" && wantAccess != "read" && wantAccess != "write" {
		return b, errs.Invalidf("access", "must be read, write or empty")
	}
	b.State, b.StateReason, b.WantAccess = state, reason, wantAccess
	return b, l.bindings.SetState(ctx, b.ID, state, reason, wantAccess)
}

// SetAccess moves a binding to read or write once the engine re-granted it;
// the user and password stay.
func (l *Leaf) SetAccess(ctx context.Context, b store.Binding, access string) (store.Binding, error) {
	if access != "read" && access != "write" {
		return b, errs.Invalidf("access", "must be read or write")
	}
	b.Access = access
	return b, l.bindings.Update(ctx, b)
}

// SetOutputs replaces the values minted for a binding's cred (the cred stays).
func (l *Leaf) SetOutputs(ctx context.Context, b store.Binding, outputs map[string]string) (store.Binding, error) {
	out, err := json.Marshal(outputs)
	if err != nil {
		return b, err
	}
	b.Outputs = string(out)
	return b, l.bindings.Update(ctx, b)
}

// Unbind removes a binding's row once the engine dropped its cred.
func (l *Leaf) Unbind(ctx context.Context, id string) error {
	return l.bindings.Delete(ctx, id)
}

// SetExtensions stores a postgres instance's startup modules and the
// extensions its slices may list, in one write of those two columns only. The
// caller holds its own lock and owes the instance a restart when the modules
// moved.
func (l *Leaf) SetExtensions(ctx context.Context, m store.OperatedInstance, preload, exts []string) (store.OperatedInstance, error) {
	m.Preload, m.Extensions = preload, exts
	return m, l.instances.SetExt(ctx, m.ID, preload, exts)
}

// SetReplayed records the container start the logins were replayed for.
func (l *Leaf) SetReplayed(ctx context.Context, instanceID, start string) error {
	return l.instances.SetReplayed(ctx, instanceID, start)
}

// SetActionExec records the exec of an action whose outcome is not known yet,
// "" once it is.
func (l *Leaf) SetActionExec(ctx context.Context, instanceID, execID string) error {
	return l.instances.SetActionExec(ctx, instanceID, execID)
}

// SetRestoreOwed records that the restored action is still to run.
func (l *Leaf) SetRestoreOwed(ctx context.Context, instanceID string, owed int) error {
	return l.instances.SetRestoreOwed(ctx, instanceID, owed)
}

// AllocateSlot gives db name dbName a slot of the instance: the lowest free
// one of first .. first+max-1. A name that holds a slot already gets that
// row back. A full range is a Conflict.
// ponytail: the range is checked and written in two steps; two allocations
// at once on one instance can meet on a slot, and the loser gets an error.
func (l *Leaf) AllocateSlot(ctx context.Context, instanceID, dbName string, first, max int) (store.OperatedSlot, error) {
	if max < 1 {
		return store.OperatedSlot{}, errs.Invalidf("slots", "an instance needs at least one slot")
	}
	held, err := l.slots.ListByInstance(ctx, instanceID)
	if err != nil {
		return store.OperatedSlot{}, err
	}
	taken := map[int]bool{}
	for _, h := range held {
		if h.DBName == dbName {
			return h, nil
		}
		taken[h.Slot] = true
	}
	for n := first; n < first+max; n++ {
		if taken[n] {
			continue
		}
		row := store.OperatedSlot{
			ID:         uuid.NewString(),
			InstanceID: instanceID,
			Slot:       n,
			DBName:     dbName,
			CreatedAt:  time.Now().UTC(),
		}
		return row, l.slots.Create(ctx, row)
	}
	return store.OperatedSlot{}, errs.Conflictf("all %d slots are taken", max)
}

// Slots are the instance's slots, as they are stored.
func (l *Leaf) Slots(ctx context.Context, instanceID string) ([]store.OperatedSlot, error) {
	return l.slots.ListByInstance(ctx, instanceID)
}

// ReleaseSlot frees the slot holding dbName; the only way a slot goes.
func (l *Leaf) ReleaseSlot(ctx context.Context, instanceID, dbName string) error {
	return l.slots.DeleteByName(ctx, instanceID, dbName)
}

// keptData is what a volume carries of an instance that went.
type keptData struct {
	Instance string // who wrote it
	Operator string
	Kept     []store.KeptSlice
	Slots    []store.OperatedSlot
}

// KeptData is m's kept data records and the slots they hold, for its volumes;
// "" when nothing is kept.
func (l *Leaf) KeptData(ctx context.Context, m store.OperatedInstance) (string, error) {
	kept, err := l.kept.ListByInstance(ctx, m.ID)
	if err != nil || len(kept) == 0 {
		return "", err
	}
	slots, err := l.slots.ListByInstance(ctx, m.ID)
	if err != nil {
		return "", err
	}
	slots = slices.DeleteFunc(slots, func(s store.OperatedSlot) bool {
		return !slices.ContainsFunc(kept, func(k store.KeptSlice) bool { return k.DBName == s.DBName })
	})
	b, err := json.Marshal(keptData{Instance: m.ID, Operator: m.Engine, Kept: kept, Slots: slots})
	return string(b), err
}

// WroteKeptData says data is m's own record.
func WroteKeptData(m store.OperatedInstance, data string) bool {
	var d keptData
	return json.Unmarshal([]byte(data), &d) == nil && d.Instance == m.ID
}

// ForeignKeptData says data is a record m cannot take: another operator's, or
// unreadable.
func ForeignKeptData(m store.OperatedInstance, data string) bool {
	var d keptData
	return data != "" && (json.Unmarshal([]byte(data), &d) != nil || d.Operator != m.Engine)
}

// TakeKeptData puts data, as KeptData wrote it, on m: the same slot ids and
// numbers, which the engine holds as the owners. What is there stays, so a run
// that stopped halfway can be repeated.
func (l *Leaf) TakeKeptData(ctx context.Context, m store.OperatedInstance, data string) error {
	var d keptData
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return fmt.Errorf("the kept data record could not be read: %w", err)
	}
	if d.Instance == m.ID {
		return nil // its delete never ran: the rows it has are newer
	}
	if d.Operator != m.Engine {
		return errs.Conflictf("The volume holds kept data of %s.", d.Operator)
	}
	slots, err := l.slots.ListByInstance(ctx, m.ID)
	if err != nil {
		return err
	}
	for _, s := range d.Slots {
		if slices.ContainsFunc(slots, func(h store.OperatedSlot) bool { return h.DBName == s.DBName }) {
			continue
		}
		s.InstanceID = m.ID
		if err := l.slots.Create(ctx, s); err != nil {
			return err
		}
	}
	names, err := l.KeptNames(ctx, m.ID)
	if err != nil {
		return err
	}
	for _, k := range d.Kept {
		if slices.Contains(names, k.DBName) {
			continue
		}
		k.InstanceID = m.ID
		if err := l.kept.Put(ctx, k); err != nil {
			return err
		}
	}
	return nil
}
