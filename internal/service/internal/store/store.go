// Package store is CRUD plus type mapping, one file and one small interface
// per table. No defaults, no ORDER BY policy, no status logic: those belong
// to the leaf that owns the table. Encrypted columns are sealed on write and
// opened on read here, so no caller ever sees ciphertext.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/jmoiron/sqlx"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
)

// querier is what *sqlx.DB and *sqlx.Tx share, so every table works inside
// and outside a transaction.
type querier interface {
	sqlx.ExtContext
	GetContext(ctx context.Context, dest any, query string, args ...any) error
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
	NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error)
}

// Tables is every table, bound to one querier. Store and Tx both embed it.
type Tables struct {
	Users                     UserStore
	Sessions                  SessionStore
	APIKeys                   APIKeyStore
	Nodes                     NodeStore
	Orgs                      OrgStore
	OrgPlans                  OrgPlanStore
	ServerPlans               ServerPlanStore
	OrgMembers                OrgMemberStore
	Invites                   InviteStore
	Stacks                    StackStore
	Environments              EnvironmentStore
	Tiers                     TierStore
	Tiles                     TileStore
	Images                    ImageStore
	Params                    ParamStore
	Settings                  SettingStore
	Volumes                   VolumeStore
	Domains                   DomainStore
	DomainResources           DomainResourceStore
	Routes                    RouteStore
	Shares                    ShareStore
	HostGrants                HostGrantStore
	Credentials               CredentialStore
	Connectors                ConnectorStore
	DNSDomains                DNSDomainStore
	DNSRecords                DNSRecordStore
	OperatedInstances         OperatedInstanceStore
	PGRecipes                 PGRecipeStore
	OperatedMembers           OperatedMemberStore
	Provisions                ProvisionStore
	Bindings                  BindingStore
	KeptSlices                KeptSliceStore
	Releases                  ReleaseStore
	ReleaseTiles              ReleaseTileStore
	Jobs                      JobStore
	JobPauses                 JobPauseStore
	BackupDests               BackupDestStore
	BackupSchedules           BackupScheduleStore
	BackupRuns                BackupRunStore
	BackupGroups              BackupGroupStore
	Runs                      RunStore
	Positions                 PositionStore
	Annotations               AnnotationStore
	SecurityEvents            SecurityEventStore
	NodeCerts                 NodeCertStore
	ClusterCA                 ClusterCAStore
	ExitLadders               ExitLadderStore
	RegistryTokens            RegistryTokenStore
	IdempotencyKeys           IdempotencyKeyStore
	Moves                     MoveStore
	JoinTokens                JoinTokenStore
	PasswordResets            PasswordResetStore
	Placements                PlacementStore
	PlacementOrgs             PlacementOrgStore
	PlacementMoves            PlacementMoveStore
	ForgottenNodes            ForgottenNodeStore
	IngressPicks              IngressPickStore
	TileVIPs                  TileVIPStore
	TileOutbound              TileOutboundStore
	RegistryImages            RegistryImageStore
	NodeDisks                 NodeDiskStore
	DiskFolders               DiskFolderStore
	ConnectorInstalls         ConnectorInstallStore
	ConnectorLifecycleRuns    ConnectorLifecycleRunStore
	ConnectorUpgradeSnapshots ConnectorUpgradeSnapshotStore
	ConnectorGrants           ConnectorGrantStore
	ConnectorKV               ConnectorKVStore
	IngressCutovers           IngressCutoverStore
	CatalogLists              CatalogListStore
	Operators                 OperatorStore
	OperatorRevisions         OperatorRevisionStore
	OperatorOrgs              OperatorOrgStore
	OperatedSlots             OperatedSlotStore
}

func bind(q querier, box *secrets.Box) Tables {
	return Tables{
		Users:                     users{crud[User]{q, box, usersT}},
		Sessions:                  sessions{q},
		APIKeys:                   apiKeys{crud[APIKey]{q, box, apiKeysT}},
		Nodes:                     nodes{crud[Node]{q, box, nodesT}},
		Orgs:                      orgs{crud[Org]{q, box, orgsT}},
		OrgPlans:                  orgPlans{crud[OrgPlan]{q, box, orgPlansT}},
		ServerPlans:               serverPlans{crud[ServerPlan]{q, box, serverPlansT}},
		OrgMembers:                orgMembers{crud[OrgMember]{q, box, orgMembersT}},
		Invites:                   invites{crud[Invite]{q, box, invitesT}},
		Stacks:                    stacks{crud[Stack]{q, box, stacksT}},
		Environments:              environments{crud[Environment]{q, box, environmentsT}},
		Tiers:                     tiers{crud[Tier]{q, box, tiersT}},
		Tiles:                     tiles{crud[Tile]{q, box, tilesT}},
		Images:                    images{crud[Image]{q, box, imagesT}},
		Params:                    params{crud[Param]{q, box, paramsT}},
		Settings:                  settings{q, box},
		Volumes:                   volumes{crud[Volume]{q, box, volumesT}},
		Domains:                   domains{crud[Domain]{q, box, domainsT}},
		DomainResources:           domainResources{crud[DomainResource]{q, box, domainResourcesT}},
		Routes:                    routes{crud[Route]{q, box, routesT}},
		Shares:                    shares{crud[Share]{q, box, sharesT}},
		HostGrants:                hostGrants{crud[HostGrant]{q, box, hostGrantsT}},
		Credentials:               credentials{crud[Credential]{q, box, credentialsT}},
		Connectors:                connectors{crud[Connector]{q, box, connectorsT}},
		DNSDomains:                dnsDomains{crud[DNSDomain]{q, box, dnsDomainsT}},
		DNSRecords:                dnsRecords{crud[DNSRecord]{q, box, dnsRecordsT}},
		OperatedInstances:         operatedInstances{crud[OperatedInstance]{q, box, operatedInstancesT}},
		PGRecipes:                 pgRecipes{crud[PGRecipe]{q, box, pgRecipesT}},
		OperatedMembers:           operatedMembers{crud[OperatedMember]{q, box, operatedMembersT}},
		Provisions:                provisions{crud[Provision]{q, box, provisionsT}},
		Bindings:                  bindings{crud[Binding]{q, box, bindingsT}},
		KeptSlices:                keptSlices{crud[KeptSlice]{q, box, keptSlicesT}},
		Releases:                  releases{crud[Release]{q, box, releasesT}},
		ReleaseTiles:              releaseTiles{crud[ReleaseTile]{q, box, releaseTilesT}},
		Jobs:                      jobs{crud[Job]{q, box, jobsT}},
		JobPauses:                 jobPauses{q},
		BackupDests:               backupDests{crud[BackupDest]{q, box, backupDestsT}},
		BackupSchedules:           backupSchedules{crud[BackupSchedule]{q, box, backupSchedulesT}},
		BackupRuns:                backupRuns{crud[BackupRun]{q, box, backupRunsT}},
		BackupGroups:              backupGroups{crud[BackupGroup]{q, box, backupGroupsT}},
		Runs:                      runs{crud[Run]{q, box, runsT}},
		Positions:                 positions{q},
		Annotations:               annotations{crud[Annotation]{q, box, annotationsT}},
		SecurityEvents:            securityEvents{crud[SecurityEvent]{q, box, securityEventsT}},
		NodeCerts:                 nodeCerts{q},
		ClusterCA:                 clusterCAs{q},
		ExitLadders:               exitLadders{q},
		RegistryTokens:            registryTokens{crud[RegistryToken]{q, box, registryTokensT}},
		IdempotencyKeys:           idempotencyKeys{crud[IdempotencyKey]{q, box, idempotencyKeysT}},
		Moves:                     moves{crud[EnvMove]{q, box, movesT}},
		JoinTokens:                joinTokens{crud[JoinToken]{q, box, joinTokensT}},
		PasswordResets:            passwordResets{crud[PasswordReset]{q, box, passwordResetsT}},
		Placements:                placements{crud[Placement]{q, box, placementsT}},
		PlacementOrgs:             placementOrgs{q},
		PlacementMoves:            placementMoves{crud[PlacementMove]{q, box, placementMovesT}},
		ForgottenNodes:            forgottenNodes{q},
		IngressPicks:              ingressPicks{q},
		TileVIPs:                  tileVIPs{q},
		TileOutbound:              tileOutbound{q},
		RegistryImages:            registryImages{crud[RegistryImage]{q, box, registryImagesT}},
		NodeDisks:                 nodeDisks{crud[NodeDisk]{q, box, nodeDisksT}},
		DiskFolders:               diskFolders{crud[DiskFolder]{q, box, diskFoldersT}},
		ConnectorInstalls:         connectorInstalls{crud[ConnectorInstall]{q, box, connectorInstallsT}},
		ConnectorLifecycleRuns:    connectorLifecycleRuns{crud[ConnectorLifecycleRun]{q, box, connectorLifecycleRunsT}},
		ConnectorUpgradeSnapshots: connectorUpgradeSnapshots{q, box},
		ConnectorGrants:           connectorGrants{q},
		ConnectorKV:               connectorKV{q, box},
		IngressCutovers:           ingressCutovers{q},
		CatalogLists:              catalogLists{crud[CatalogList]{q, box, catalogListsT}},
		Operators:                 operators{crud[Operator]{q, box, operatorsT}},
		OperatorRevisions:         operatorRevisions{crud[OperatorRevision]{q, box, operatorRevisionsT}},
		OperatorOrgs:              operatorOrgs{q},
		OperatedSlots:             operatedSlots{crud[OperatedSlot]{q, box, operatedSlotsT}},
	}
}

// Store is the database outside a transaction.
type Store struct {
	Tables
	db  *sqlx.DB
	box *secrets.Box
}

// New binds every table to db. box seals the encrypted columns.
func New(db *sqlx.DB, box *secrets.Box) *Store {
	return &Store{Tables: bind(db, box), db: db, box: box}
}

// Ping checks the connection.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// DB is the handle for a flow's own query file (joins, with a one-line reason).
func (s *Store) DB() *sqlx.DB {
	return s.db
}

// Tx is every table inside one transaction.
type Tx struct{ Tables }

// Tx runs fn in one transaction: commit on nil, roll back on error or panic.
func (s *Store) Tx(ctx context.Context, fn func(Tx) error) (err error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(Tx{bind(tx, s.box)}); err != nil {
		return err
	}
	return tx.Commit()
}

// table is one table's SQL, derived once from T's db tags.
type table[T any] struct {
	name, cols, insert, update string
	// secret returns pointers to T's encrypted fields.
	secret func(*T) []*string
	// idx is the index of T's id field, which labels its sealed values.
	idx int
}

// label binds a sealed column to its table, row and place in secret(). The
// place is part of every stored value: never reorder or insert into a
// table's secret() list, only append.
func (t table[T]) label(row *T, j int) string {
	return fmt.Sprintf("%s/%s/%d", t.name, reflect.ValueOf(row).Elem().Field(t.idx).String(), j)
}

// plainOK lists the tables whose encrypted columns were plaintext before they
// were sealed: an unsealed value there is read as it is and sealed by the
// next write.
var plainOK = map[string]bool{"orgs": true, "stacks": true, "environments": true, "backup_destinations": true}

// sweepers moves one table's enc1 values to enc2, added by newTable like
// resealers.
var sweepers []func(ctx context.Context, q querier, box *secrets.Box) error

// resealers has one entry per table with encrypted columns, added by newTable,
// so a table cannot be left out of a key rotation.
var resealers []func(ctx context.Context, q querier, old, next *secrets.Box) error

func newTable[T any](name string, secret func(*T) []*string) table[T] {
	var cols, named, sets []string
	rt := reflect.TypeFor[T]()
	idx := -1
	for i := range rt.NumField() {
		c := rt.Field(i).Tag.Get("db")
		if c == "" || c == "-" {
			continue
		}
		if c == "id" {
			idx = i
		}
		cols = append(cols, c)
		named = append(named, ":"+c)
		if c != "id" && rt.Field(i).Tag.Get("upd") != "no" { // upd:"no": only a method of its own writes it
			sets = append(sets, c+" = :"+c)
		}
	}
	t := table[T]{
		name: name,
		cols: strings.Join(cols, ", "),
		insert: fmt.Sprintf(
			"INSERT INTO %s (%s) VALUES (%s)",
			name,
			strings.Join(cols, ", "),
			strings.Join(named, ", "),
		),
		update: fmt.Sprintf("UPDATE %s SET %s WHERE id = :id", name, strings.Join(sets, ", ")),
		secret: secret,
		idx:    idx,
	}
	if secret != nil {
		if idx < 0 || rt.Field(idx).Type.Kind() != reflect.String {
			panic("store: table " + name + " has secrets but no string id")
		}
		resealers = append(resealers, t.reseal)
		sweepers = append(sweepers, t.sweep)
	}
	return t
}

// reseal rewrites every row's encrypted columns from old to next.
func (t table[T]) reseal(ctx context.Context, q querier, old, next *secrets.Box) error {
	var rows []T
	if err := q.SelectContext(ctx, &rows, "SELECT "+t.cols+" FROM "+t.name); err != nil {
		return mapErr(err)
	}
	for i := range rows {
		for j, p := range t.secret(&rows[i]) {
			label := t.label(&rows[i], j)
			if plainOK[t.name] && !secrets.Sealed(*p) {
				enc, err := next.Encrypt(*p, label)
				if err != nil {
					return err
				}
				*p = enc
				continue
			}
			v, err := old.Decrypt(*p, label)
			if err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
			if *p, err = next.Encrypt(v, label); err != nil {
				return err
			}
		}
		if _, err := q.NamedExecContext(ctx, t.update, rows[i]); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

// sweep rewrites the enc1 values of every row as enc2, leaving rows without
// any untouched.
func (t table[T]) sweep(ctx context.Context, q querier, box *secrets.Box) error {
	var rows []T
	if err := q.SelectContext(ctx, &rows, "SELECT "+t.cols+" FROM "+t.name); err != nil {
		return mapErr(err)
	}
	for i := range rows {
		changed := false
		for j, p := range t.secret(&rows[i]) {
			v := *p
			switch {
			case secrets.Legacy(v):
				var err error
				if v, err = box.DecryptLegacy(v); err != nil {
					return fmt.Errorf("%s: %w", t.name, err)
				}
			case plainOK[t.name] && v != "" && !secrets.Sealed(v):
				// plaintext an older Update wrote; seal it now
			default:
				continue
			}
			var err error
			if *p, err = box.Encrypt(v, t.label(&rows[i], j)); err != nil {
				return err
			}
			changed = true
		}
		if changed {
			if _, err := q.NamedExecContext(ctx, t.update, rows[i]); err != nil {
				return mapErr(err)
			}
		}
	}
	return nil
}

// sweptKey marks a database whose sealed values all carry their label, so
// later boots skip the full read. A restored older archive has none.
const sweptKey = "secrets_labelled"

// Sweep moves every enc1 value (columns and settings) to enc2, and seals
// plaintext an older write left in a plainOK table, in one transaction. Run
// it at open, before anything reads a secret; after the first it is one read.
func (s *Store) Sweep(ctx context.Context) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, done, err := (settings{tx, s.box}).Get(ctx, sweptKey); err != nil || done {
		return err
	}
	for _, sw := range sweepers {
		if err := sw(ctx, tx, s.box); err != nil {
			return err
		}
	}
	if err := sweepSettings(ctx, tx, s.box); err != nil {
		return err
	}
	if err := (settings{tx, s.box}).Set(ctx, sweptKey, "1"); err != nil {
		return err
	}
	return tx.Commit()
}

// Optimize refreshes the query planner's stats where they went stale.
func (s *Store) Optimize(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "PRAGMA optimize")
	return err
}

// Reseal moves every encrypted column and sealed setting from old's key to
// next's in one transaction: all of it or none.
func (s *Store) Reseal(ctx context.Context, old, next *secrets.Box) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range resealers {
		if err := r(ctx, tx, old, next); err != nil {
			return err
		}
	}
	if err := resealConnectorKV(ctx, tx, old, next); err != nil {
		return err
	}
	if err := resealConnectorUpgradeSnapshots(ctx, tx, old, next); err != nil {
		return err
	}
	if err := resealSettings(ctx, tx, old, next); err != nil {
		return err
	}
	return tx.Commit()
}

// crud is the shared create/get/update/delete; each table adds its own
// lookups through one and many.
type crud[T any] struct {
	q   querier
	box *secrets.Box
	t   table[T]
}

func (c crud[T]) seal(row *T) error {
	if c.t.secret == nil {
		return nil
	}
	for j, p := range c.t.secret(row) {
		v, err := c.box.Encrypt(*p, c.t.label(row, j))
		if err != nil {
			return err
		}
		*p = v
	}
	return nil
}

func (c crud[T]) open(row *T) error {
	if c.t.secret == nil {
		return nil
	}
	for j, p := range c.t.secret(row) {
		if plainOK[c.t.name] && !secrets.Sealed(*p) {
			continue
		}
		v, err := c.box.Decrypt(*p, c.t.label(row, j))
		if err != nil {
			return fmt.Errorf("%s: %w", c.t.name, err)
		}
		*p = v
	}
	return nil
}

func (c crud[T]) Create(ctx context.Context, row T) error {
	if err := c.seal(&row); err != nil {
		return err
	}
	_, err := c.q.NamedExecContext(ctx, c.t.insert, row)
	return mapErr(err)
}

func (c crud[T]) Get(ctx context.Context, id string) (T, error) {
	return c.one(ctx, "id = ?", id)
}

// Update writes every column of row, matched by id.
func (c crud[T]) Update(ctx context.Context, row T) error {
	if err := c.seal(&row); err != nil {
		return err
	}
	res, err := c.q.NamedExecContext(ctx, c.t.update, row)
	return affected(res, err)
}

func (c crud[T]) Delete(ctx context.Context, id string) error {
	res, err := c.q.ExecContext(ctx, "DELETE FROM "+c.t.name+" WHERE id = ?", id)
	return affected(res, err)
}

func (c crud[T]) one(ctx context.Context, where string, args ...any) (T, error) {
	var row T
	err := c.q.GetContext(ctx, &row, "SELECT "+c.t.cols+" FROM "+c.t.name+" WHERE "+where, args...)
	if err != nil {
		var none T // the driver fills pointer fields before it finds no row
		return none, mapErr(err)
	}
	return row, c.open(&row)
}

func (c crud[T]) many(ctx context.Context, where string, args ...any) ([]T, error) {
	var rows []T
	err := c.q.SelectContext(ctx, &rows, "SELECT "+c.t.cols+" FROM "+c.t.name+" WHERE "+where, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	for i := range rows {
		if err := c.open(&rows[i]); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return mapErr(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errs.ErrNotFound
	}
	return nil
}

// mapErr turns the driver's answers into the service vocabulary: a missing
// row is ErrNotFound, a unique clash is a Conflict.
func mapErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errs.ErrNotFound
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return fmt.Errorf("%w: %v", errs.Conflictf("already exists"), err)
		}
	}
	return err
}

// inTx runs fn in a transaction when q is the pool, and straight on q when it
// already is one.
func inTx(ctx context.Context, q querier, fn func(querier) error) error {
	db, ok := q.(*sqlx.DB)
	if !ok {
		return fn(q)
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return mapErr(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return mapErr(tx.Commit())
}
