package store

import (
	"context"
	"encoding/json"
	"time"
)

// BackupDest is a row of backup_destinations. OrgID nil = admin-global.
type BackupDest struct {
	ID         string    `db:"id" json:"id"`
	OrgID      *string   `db:"org_id" json:"org_id"`
	Kind       string    `db:"kind" json:"kind"`
	Name       string    `db:"name" json:"name"`
	Endpoint   string    `db:"endpoint" json:"endpoint"`
	Region     string    `db:"region" json:"region"`
	Bucket     string    `db:"bucket" json:"bucket"`
	AccessKey  string    `db:"access_key" json:"-"`
	SecretKey  string    `db:"secret_key" json:"-"`
	ArchiveKey string    `db:"archive_key" json:"-"`
	Shared     bool      `db:"shared" json:"shared"`
	CreatedAt  time.Time `db:"created_at" json:"created_at"`
	// ApprovedEndpoint is the host:port a server admin approved for an org's
	// destination on a private address; an Endpoint that differs is pending.
	ApprovedEndpoint string `db:"approved_endpoint" json:"approved_endpoint"`
	ApprovedBy       string `db:"approved_by" json:"approved_by"`
	// FormerOrg is the slug of the org that owned the destination before it
	// was deleted; "" otherwise. Such a destination is server scope, unshared.
	FormerOrg string `db:"former_org" json:"former_org"`
	// FormerOrgID is that org's id: the only prefix its purge and aging touch.
	FormerOrgID string `db:"former_org_id" json:"former_org_id"`
}

type BackupDestStore interface {
	Create(ctx context.Context, d BackupDest) error
	Get(ctx context.Context, id string) (BackupDest, error)
	// ListByOrg lists an org's own destinations; nil lists the global ones.
	ListByOrg(ctx context.Context, orgID *string) ([]BackupDest, error)
	Update(ctx context.Context, d BackupDest) error
	Delete(ctx context.Context, id string) error
}

var backupDestsT = newTable("backup_destinations", func(d *BackupDest) []*string {
	return []*string{&d.AccessKey, &d.SecretKey, &d.ArchiveKey}
})

type backupDests struct{ crud[BackupDest] }

func (s backupDests) ListByOrg(ctx context.Context, orgID *string) ([]BackupDest, error) {
	if orgID == nil {
		return s.many(ctx, "org_id IS NULL")
	}
	return s.many(ctx, "org_id = ?", *orgID)
}

// BackupSchedule is a row of backup_schedules. DestID nil = local default.
type BackupSchedule struct {
	ID        string    `db:"id" json:"id"`
	VolumeID  string    `db:"volume_id" json:"volume_id"`
	Method    string    `db:"method" json:"method"`
	DestID    *string   `db:"dest_id" json:"dest_id"`
	Cron      string    `db:"cron" json:"cron"`
	Timezone  string    `db:"timezone" json:"timezone"`
	Keep      int       `db:"keep" json:"keep"`
	Mode      string    `db:"mode" json:"mode"`
	CreatedAt time.Time `db:"created_at" json:"created_at"`
}

type BackupScheduleStore interface {
	Create(ctx context.Context, b BackupSchedule) error
	Get(ctx context.Context, id string) (BackupSchedule, error)
	ListByVolume(ctx context.Context, volumeID string) ([]BackupSchedule, error)
	List(ctx context.Context) ([]BackupSchedule, error)
	Update(ctx context.Context, b BackupSchedule) error
	Delete(ctx context.Context, id string) error
}

var backupSchedulesT = newTable[BackupSchedule]("backup_schedules", nil)

type backupSchedules struct{ crud[BackupSchedule] }

func (s backupSchedules) ListByVolume(ctx context.Context, volumeID string) ([]BackupSchedule, error) {
	return s.many(ctx, "volume_id = ?", volumeID)
}

func (s backupSchedules) List(ctx context.Context) ([]BackupSchedule, error) {
	return s.many(ctx, "1 = 1")
}

// BackupRun is a row of backup_runs. VolumeID nil on a panel run or once the
// volume is gone.
type BackupRun struct {
	ID         string     `db:"id" json:"id"`
	Kind       string     `db:"kind" json:"kind"`
	VolumeID   *string    `db:"volume_id" json:"volume_id"`
	ScheduleID *string    `db:"schedule_id" json:"schedule_id"`
	DestID     string     `db:"dest_id" json:"dest_id"`
	Trigger    string     `db:"trigger" json:"trigger"`
	Status     string     `db:"status" json:"status"`
	ObjectKey  string     `db:"object_key" json:"object_key"`
	SizeBytes  int64      `db:"size_bytes" json:"size_bytes"`
	Error      string     `db:"error" json:"error"`
	CreatedAt  time.Time  `db:"created_at" json:"created_at"`
	FinishedAt *time.Time `db:"finished_at" json:"finished_at"`
	GroupID    *string    `db:"group_id" json:"group_id"`
	// RecoveryGen is the recovery key generation a panel run is encrypted
	// to; 0 on a volume run.
	RecoveryGen int `db:"recovery_gen" json:"recovery_gen"`
	// MasterGen is the master key generation a panel run carries; 0 on a
	// volume run.
	MasterGen int `db:"master_gen" json:"master_gen"`
	// WalStart is the WAL segment current when a base backup started; nil
	// on any other run.
	WalStart *string `db:"wal_start" json:"wal_start"`
	// WalStop is the WAL segment current when a base backup finished; the
	// base restores only once shipped WAL reaches it. nil on any other run.
	WalStop *string `db:"wal_stop" json:"wal_stop"`
	// ImageKey is the object key of the saved instance image a base backup
	// needs ("" = none: any other run, or a base of an instance that is not
	// recipe-built).
	ImageKey           string     `db:"image_key" json:"image_key"`
	MoveReleasedAt     *time.Time `db:"move_released_at" json:"move_released_at,omitempty"`
	MoveExpiryEnv      string     `db:"move_expiry_env" json:"-"`
	MoveExpiryScope    string     `db:"move_expiry_scope" json:"-"`
	MoveExpiryPrefix   string     `db:"move_expiry_prefix" json:"-"`
	MoveExpiryLocation string     `db:"move_expiry_location" json:"-"`
	MoveDeleteAfter    *time.Time `db:"move_delete_after" json:"-"`
	MoveDeletedAt      *time.Time `db:"move_deleted_at" json:"-"`
	// SlotMap is set on a run of an imported engine: JSON of its operator,
	// revision and which slice held each slot when the run was taken.
	SlotMap string `db:"slot_map" json:"-"`
	// Dest is the destination's name ("local" for the install's disk),
	// filled by the leaf's run lists, never stored.
	Dest string `db:"-" json:"dest"`
}

type BackupRunStore interface {
	Create(ctx context.Context, b BackupRun) error
	Get(ctx context.Context, id string) (BackupRun, error)
	ListByVolume(ctx context.Context, volumeID string) ([]BackupRun, error)
	ListByKind(ctx context.Context, kind string) ([]BackupRun, error)
	ListByGroup(ctx context.Context, groupID string) ([]BackupRun, error)
	ListByDest(ctx context.Context, destID string) ([]BackupRun, error)
	ListByTriggers(ctx context.Context, triggers []string) ([]BackupRun, error)
	// ListByPrefix lists the runs whose object key sits under prefix.
	ListByPrefix(ctx context.Context, prefix string) ([]BackupRun, error)
	Update(ctx context.Context, b BackupRun) error
	ScheduleMoveExpiry(ctx context.Context, id, envID, scope, prefix, location string, at time.Time) error
	ListPendingMoveExpiry(ctx context.Context) ([]BackupRun, error)
	SetMoveArchiveExpiring(ctx context.Context, id string) error
	SetMoveArchiveDeleted(ctx context.Context, id string, at time.Time) error
	Delete(ctx context.Context, id string) error
}

var backupRunsT = newTable[BackupRun]("backup_runs", nil)

type backupRuns struct{ crud[BackupRun] }

func (s backupRuns) ScheduleMoveExpiry(ctx context.Context, id, envID, scope, prefix, location string, at time.Time) error {
	return affected(s.q.ExecContext(ctx, `UPDATE backup_runs
		SET move_expiry_env = ?, move_expiry_scope = ?, move_expiry_prefix = ?, move_expiry_location = ?, move_delete_after = ?
		WHERE id = ? AND move_delete_after IS NULL`, envID, scope, prefix, location, at, id))
}

func (s backupRuns) ListPendingMoveExpiry(ctx context.Context) ([]BackupRun, error) {
	return s.many(ctx, "move_delete_after IS NOT NULL AND move_deleted_at IS NULL")
}

func (s backupRuns) SetMoveArchiveExpiring(ctx context.Context, id string) error {
	return affected(s.q.ExecContext(ctx, `UPDATE backup_runs SET status = 'expiring'
		WHERE id = ? AND move_delete_after IS NOT NULL AND move_deleted_at IS NULL AND status = 'done'`, id))
}

func (s backupRuns) SetMoveArchiveDeleted(ctx context.Context, id string, at time.Time) error {
	return affected(s.q.ExecContext(ctx, `UPDATE backup_runs SET move_deleted_at = ?, status = 'expired', object_key = ''
		WHERE id = ? AND move_delete_after IS NOT NULL AND move_deleted_at IS NULL AND status = 'expiring'`, at, id))
}

func (s backupRuns) ListByVolume(ctx context.Context, volumeID string) ([]BackupRun, error) {
	return s.many(ctx, "volume_id = ?", volumeID)
}

func (s backupRuns) ListByKind(ctx context.Context, kind string) ([]BackupRun, error) {
	return s.many(ctx, "kind = ?", kind)
}

func (s backupRuns) ListByPrefix(ctx context.Context, prefix string) ([]BackupRun, error) {
	return s.many(ctx, "substr(object_key, 1, ?) = ?", len(prefix), prefix)
}

func (s backupRuns) ListByDest(ctx context.Context, destID string) ([]BackupRun, error) {
	return s.many(ctx, "dest_id = ?", destID)
}

func (s backupRuns) ListByTriggers(ctx context.Context, triggers []string) ([]BackupRun, error) {
	values, err := json.Marshal(triggers)
	if err != nil {
		return nil, err
	}
	return s.many(ctx, "trigger IN (SELECT value FROM json_each(?))", string(values))
}

func (s backupRuns) ListByGroup(ctx context.Context, groupID string) ([]BackupRun, error) {
	return s.many(ctx, "group_id = ?", groupID)
}
