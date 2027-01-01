package store

import (
	"context"
	"strings"
	"time"
)

// OperatedInstance is a row of operated_instances. Its container is its tile.
// Allow holds org:stack:env:tile patterns (empty = the tile's own env);
// EnvPairs maps a consumer's env name to one of this stack's envs.
type OperatedInstance struct {
	ID            string     `db:"id" json:"id"`
	TileID        string     `db:"tile_id" json:"tile_id"`
	Engine        string     `db:"engine" json:"engine"`
	Allow         StringList `db:"allow" json:"allow"`
	EnvPairs      StringMap  `db:"env_pairs" json:"env_pairs"`
	AdminUser     string     `db:"admin_user" json:"admin_user"`
	AdminPassword string     `db:"admin_password" json:"-"`
	Endpoint      string     `db:"endpoint" json:"endpoint"`
	// PITRDays is the point-in-time recovery window in days; 0 = off.
	PITRDays int `db:"pitr_days" json:"pitr_days"`
	// Settings are a postgres instance's own overrides of the computed
	// defaults, name to value.
	Settings StringMap `db:"settings" json:"settings"`
	// ArchiveEpoch numbers the point-in-time archive: 0 is the first, and a
	// major change or its rollback starts the next, with its own local
	// archive directory and object prefix.
	ArchiveEpoch int `db:"archive_epoch" json:"-"`
	// Major is the postgres major the instance was made with; 0 = not postgres.
	Major int `db:"major" json:"major"`
	// PoolerPassword is the stackr_pooler role's password, minted when the
	// instance's pooler is first made.
	PoolerPassword string `db:"pooler_password" json:"-"`
	// ReplPassword is the stackr_repl role's password, minted with the
	// first standby.
	ReplPassword string `db:"repl_password" json:"-"`
	// PreferSync turns synchronous replication on; SyncLimitMS is the round
	// trip an auto standby may have and still be waited for; SyncRequired
	// makes writes wait even when no standby answers.
	PreferSync   bool `db:"prefer_sync" json:"prefer_sync"`
	SyncLimitMS  int  `db:"sync_limit_ms" json:"sync_limit_ms"`
	SyncRequired bool `db:"sync_required" json:"sync_required"`
	// Preload is a postgres instance's startup modules after
	// pg_stat_statements (shared_preload_libraries); Extensions is what its
	// slices may list. Both are written by their own column write (SetExt),
	// never by a whole-row update from an earlier read.
	Preload    NameList `db:"preload" json:"preload"`
	Extensions NameList `db:"extensions" json:"extensions"`
	// ExtBuild is the recipe build record, JSON ("{}" = not recipe-built);
	// flow/operated.ExtBuild parses it. Written with the lists in one column
	// write (SetExt), never from a stale whole row.
	ExtBuild string `db:"ext_build" json:"ext_build"`
	// OperatorRevisionID is the revision the instance runs, nil for an engine
	// built into stackr. Written by Update, never by UpdateCore.
	OperatorRevisionID *string `db:"operator_revision_id" json:"operator_revision_id"`
	// ReplayedStart is the container id and start time the logins were last
	// replayed for; ActionExec is the outstanding action exec. Each has its
	// own column write (SetReplayed, SetActionExec), so Update skips them.
	ReplayedStart string `db:"replayed_start" upd:"no" json:"-"`
	ActionExec    string `db:"action_exec" upd:"no" json:"-"`
	// RestoreOwed: the data was restored and the restored action has not run
	// yet (RestoreNone, RestoreOwed or RestoreOwedStart). Written by
	// SetRestoreOwed only.
	RestoreOwed int       `db:"restore_owed" upd:"no" json:"-"`
	CreatedAt   time.Time `db:"created_at" json:"created_at"`
}

type OperatedInstanceStore interface {
	Create(ctx context.Context, m OperatedInstance) error
	Get(ctx context.Context, id string) (OperatedInstance, error)
	GetByTile(ctx context.Context, tileID string) (OperatedInstance, error)
	// ListPITR lists the instances with point-in-time recovery on.
	ListPITR(ctx context.Context) ([]OperatedInstance, error)
	ListEngine(ctx context.Context, engine string) ([]OperatedInstance, error)
	// ListByRevision lists the instances that run the operator revision.
	ListByRevision(ctx context.Context, revisionID string) ([]OperatedInstance, error)
	Update(ctx context.Context, m OperatedInstance) error
	// UpdateCore is Update without preload, extensions and ext_build: a writer
	// of another column cannot revert an extensions change from a stale row.
	UpdateCore(ctx context.Context, m OperatedInstance) error
	// SetExt writes preload and extensions and no other column.
	SetExt(ctx context.Context, id string, preload, extensions []string) error
	// SetBuild writes preload, extensions and ext_build in one statement and
	// no other column (a recipe apply and its put-back).
	SetBuild(ctx context.Context, id string, preload, extensions []string, extBuild string) error
	// SetReplayed and SetActionExec write their own column and no other.
	SetReplayed(ctx context.Context, id, replayedStart string) error
	SetActionExec(ctx context.Context, id, actionExec string) error
	// SetRestoreOwed also forgets replayed_start when owed: the logins are
	// owed with it.
	SetRestoreOwed(ctx context.Context, id string, owed int) error
	Delete(ctx context.Context, id string) error
}

// What a restore still owes an instance. RestoreOwedStart: it was running, so
// a panel that dies before starting it again starts it at boot.
const (
	RestoreNone = iota
	RestoreOwed
	RestoreOwedStart
	// BackupOwedStart: a backup stopped it. Boot starts it; no restored runs.
	BackupOwedStart
)

var operatedInstancesT = newTable("operated_instances", func(m *OperatedInstance) []*string {
	return []*string{&m.AdminPassword, &m.PoolerPassword, &m.ReplPassword}
})

type operatedInstances struct{ crud[OperatedInstance] }

// operatedCoreSQL is the table's update without the extensions columns and
// the operator revision: a stale row must not revert them.
var operatedCoreSQL = strings.NewReplacer(", preload = :preload", "", ", extensions = :extensions", "", ", ext_build = :ext_build", "",
	", operator_revision_id = :operator_revision_id", "").
	Replace(operatedInstancesT.update)

func (s operatedInstances) UpdateCore(ctx context.Context, row OperatedInstance) error {
	if err := s.seal(&row); err != nil {
		return err
	}
	res, err := s.q.NamedExecContext(ctx, operatedCoreSQL, row)
	return affected(res, err)
}

func (s operatedInstances) GetByTile(ctx context.Context, tileID string) (OperatedInstance, error) {
	return s.one(ctx, "tile_id = ?", tileID)
}

func (s operatedInstances) SetExt(ctx context.Context, id string, preload, extensions []string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE operated_instances SET preload = ?, extensions = ? WHERE id = ?",
		NameList(preload), NameList(extensions), id)
	return affected(res, err)
}

func (s operatedInstances) SetBuild(ctx context.Context, id string, preload, extensions []string, extBuild string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE operated_instances SET preload = ?, extensions = ?, ext_build = ? WHERE id = ?",
		NameList(preload), NameList(extensions), extBuild, id)
	return affected(res, err)
}

func (s operatedInstances) SetReplayed(ctx context.Context, id, replayedStart string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE operated_instances SET replayed_start = ? WHERE id = ?", replayedStart, id)
	return affected(res, err)
}

func (s operatedInstances) SetActionExec(ctx context.Context, id, actionExec string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE operated_instances SET action_exec = ? WHERE id = ?", actionExec, id)
	return affected(res, err)
}

func (s operatedInstances) SetRestoreOwed(ctx context.Context, id string, owed int) error {
	res, err := s.q.ExecContext(ctx, "UPDATE operated_instances SET restore_owed = ?, "+
		"replayed_start = CASE WHEN ? > 0 THEN '' ELSE replayed_start END WHERE id = ?", owed, owed, id)
	return affected(res, err)
}

func (s operatedInstances) ListEngine(ctx context.Context, engine string) ([]OperatedInstance, error) {
	return s.many(ctx, "engine = ?", engine)
}

func (s operatedInstances) ListByRevision(ctx context.Context, revisionID string) ([]OperatedInstance, error) {
	return s.many(ctx, "operator_revision_id = ?", revisionID)
}

func (s operatedInstances) ListPITR(ctx context.Context) ([]OperatedInstance, error) {
	return s.many(ctx, "pitr_days > 0")
}

// Provision is a row of provisions: a slice tile's database or bucket on an
// instance, held by its owner cred. One per slice tile.
type Provision struct {
	ID         string `db:"id" json:"id"`
	TileID     string `db:"tile_id" json:"tile_id"`
	InstanceID string `db:"instance_id" json:"instance_id"`
	DBName     string `db:"db_name" json:"db_name"`
	DBUser     string `db:"db_user" json:"db_user"`
	DBPassword string `db:"db_password" json:"-"`
	Public     bool   `db:"public" json:"public"`
	// State is '' (settled), 'pending' or 'deleting'; StateReason says why.
	// Written by SetState only, so Update never reverts them.
	State       string    `db:"state" upd:"no" json:"state"`
	StateReason string    `db:"state_reason" upd:"no" json:"state_reason"`
	CreatedAt   time.Time `db:"created_at" json:"created_at"`
}

type ProvisionStore interface {
	Create(ctx context.Context, p Provision) error
	Get(ctx context.Context, id string) (Provision, error)
	GetByTile(ctx context.Context, sliceTileID string) (Provision, error)
	ListByInstance(ctx context.Context, instanceID string) ([]Provision, error)
	Update(ctx context.Context, p Provision) error
	// SetState writes the provision's state and reason and no other column.
	SetState(ctx context.Context, id, state, reason string) error
	Delete(ctx context.Context, id string) error
}

var provisionsT = newTable("provisions", func(p *Provision) []*string {
	return []*string{&p.DBPassword}
})

type provisions struct{ crud[Provision] }

func (s provisions) GetByTile(ctx context.Context, sliceTileID string) (Provision, error) {
	return s.one(ctx, "tile_id = ?", sliceTileID)
}

func (s provisions) SetState(ctx context.Context, id, state, reason string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE provisions SET state = ?, state_reason = ? WHERE id = ?", state, reason, id)
	return affected(res, err)
}

func (s provisions) ListByInstance(ctx context.Context, instanceID string) ([]Provision, error) {
	return s.many(ctx, "instance_id = ?", instanceID)
}

// Binding is a row of bindings: one consumer's own cred on a slice, at read
// or write. Outputs is the JSON of the values minted for that cred.
type Binding struct {
	ID             string `db:"id" json:"id"`
	ProvisionID    string `db:"provision_id" json:"provision_id"`
	ConsumerTileID string `db:"consumer_tile_id" json:"consumer_tile_id"`
	Access         string `db:"access" json:"access"`
	DBUser         string `db:"db_user" json:"db_user"`
	DBPassword     string `db:"db_password" json:"-"`
	Outputs        string `db:"outputs" json:"-"` // holds the password too
	// State and StateReason as on Provision; WantAccess is the access the
	// consumer asks for while State is pending. Written by SetState only.
	State       string    `db:"state" upd:"no" json:"state"`
	StateReason string    `db:"state_reason" upd:"no" json:"state_reason"`
	WantAccess  string    `db:"want_access" upd:"no" json:"want_access"`
	CreatedAt   time.Time `db:"created_at" json:"created_at"`
}

type BindingStore interface {
	Create(ctx context.Context, b Binding) error
	Get(ctx context.Context, id string) (Binding, error)
	ListByProvision(ctx context.Context, provisionID string) ([]Binding, error)
	ListByConsumer(ctx context.Context, consumerTileID string) ([]Binding, error)
	Update(ctx context.Context, b Binding) error
	// SetState writes the binding's state, reason and wanted access only.
	SetState(ctx context.Context, id, state, reason, wantAccess string) error
	Delete(ctx context.Context, id string) error
}

var bindingsT = newTable("bindings", func(b *Binding) []*string {
	return []*string{&b.DBPassword, &b.Outputs}
})

type bindings struct{ crud[Binding] }

func (s bindings) ListByProvision(ctx context.Context, provisionID string) ([]Binding, error) {
	return s.many(ctx, "provision_id = ?", provisionID)
}

func (s bindings) SetState(ctx context.Context, id, state, reason, wantAccess string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE bindings SET state = ?, state_reason = ?, want_access = ? WHERE id = ?",
		state, reason, wantAccess, id)
	return affected(res, err)
}

func (s bindings) ListByConsumer(ctx context.Context, consumerTileID string) ([]Binding, error) {
	return s.many(ctx, "consumer_tile_id = ?", consumerTileID)
}
