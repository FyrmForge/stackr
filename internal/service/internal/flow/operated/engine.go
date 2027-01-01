// Package operated holds the operated-tile rules once, engine-blind: the
// OperatedTile interface and its registry, one provision per slice tile, one
// cred per consumer of it at read or write, what happens to both when a
// consumer, a slice tile or the instance goes. The instance
// container is a plain tile that flow/deploy runs; this package never starts
// a container. Engines run their work through Tools (DECIDE 7 a): postgres
// execs argv inside its container, s3 speaks the S3 API.
package operated

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Exec runs argv inside the instance's container (leaf/tile.Exec).
type Exec func(ctx context.Context, cmd []string) (string, error)

// S3Admin is the bucket and user half of the s3 wrapper (s3.Admin).
type S3Admin interface {
	Ping(ctx context.Context) error
	CreateBucket(ctx context.Context, name string) error
	DropBucket(ctx context.Context, name string) error
	SetPublic(ctx context.Context, name string, public bool) error
	AddUser(ctx context.Context, key, secret string) error
	GrantUser(ctx context.Context, user, bucket string, write bool) error
	RemoveUser(ctx context.Context, user string) error
	Protect(ctx context.Context, name string, p s3.Protect) error
	Restore(ctx context.Context, name, prefix string, exact bool, at time.Time, progress func(s3.RestoreResult), note func(string)) (s3.RestoreResult, error)
	Sizes(ctx context.Context, name string) (current, old int64, err error)
}

// Tools is how an engine reaches its instance; the flow fills it per call.
type Tools struct {
	Exec Exec
	// ExecIn is Exec with stdin: what must not ride an argv (a role's
	// password) goes here.
	ExecIn func(ctx context.Context, cmd []string, stdin string) (string, error)
	S3     S3Admin
	// Act runs one action of an imported engine; vars are its STACKR_ env and
	// password is the login's, grant_ensure only.
	Act func(ctx context.Context, action string, vars []string, password string) error
}

// OperatedTile is one engine.
// ponytail: no Scale() yet; add it when an engine can actually scale.
type OperatedTile interface {
	Definition() Definition
	// Ready asks the instance itself, never "the container is running".
	Ready(ctx context.Context, i Instance, x Tools) error
	// Provision is idempotent: re-provisioning a slice re-syncs it.
	Provision(ctx context.Context, i Instance, s Slice, x Tools) error
	Drop(ctx context.Context, i Instance, s Slice, x Tools) error
	// Bind mints g on s (prev "") or moves it from access prev to g.Access;
	// others are the slice's other creds.
	Bind(
		ctx context.Context,
		i Instance,
		s Slice,
		g Grant,
		prev string,
		others []Grant,
		x Tools,
	) error
	// Unbind drops g; what it made in s passes to the slice's owner.
	Unbind(ctx context.Context, i Instance, s Slice, g Grant, x Tools) error
	// Bindings are the outputs for s as its User reaches it.
	Bindings(i Instance, s Slice) []Binding
	// Backup is argv whose stdout is the dump; nil = the method is not offered.
	Backup(method string, i Instance) []string
	// Restore is argv that reads the dump on stdin and replaces target.
	Restore(method, target string, i Instance) []string
}

// Features are the extras an engine offers beyond the basic contract.
// Screens, stack file checks and shared validation read them; the code
// behind each is still postgres or bucket code and keeps its own guard.
type Features struct {
	Replicas   bool // standbys, failover, sync
	Pooler     bool // pooled url
	Settings   bool // editable engine settings
	Extensions bool // extensions and startup modules
	Monitoring bool // query stats in the drawer
	Buckets    bool // slices are buckets: versions, quota, CORS, public
}

// Info is what screens and CLIs may know about an engine.
type Info struct {
	Label      string // an imported engine's, as people read it; "" = the name
	Name, Noun string
	Note       string // an imported engine's line about its slices
	Features
	// Versioned, PITR, Seed (loads a dump) and Branch (dumps one slice) are
	// read off the engine itself, so they cannot drift from the code.
	Versioned, PITR, Seed, Branch bool
}

// Default is the engine a create dialog starts on.
const Default = "postgres"

// Names are the registered engines, sorted.
func Names() []string { return slices.Sorted(maps.Keys(Engines)) }

// Describe is the named engine's Info, false for one that is not registered.
func Describe(name string) (Info, bool) {
	e, ok := named(name)
	if !ok {
		return Info{}, false
	}
	return describe(name, e), true
}

// DescribeInstance is Describe for an existing instance.
func DescribeInstance(m store.OperatedInstance) (Info, bool) {
	e, err := EngineOf(m)
	if err != nil {
		return Info{}, false
	}
	return describe(m.Engine, e), true
}

func describe(name string, e OperatedTile) Info {
	d := e.Definition()
	_, seed := e.(seeder)
	_, branch := e.(sliceDumper)
	i := Info{
		Name:      name,
		Noun:      d.SliceNoun,
		Features:  d.Features,
		Versioned: d.Versioned,
		PITR:      d.ArchiveDir != "",
		Seed:      seed,
		Branch:    branch,
	}
	if o, ok := e.(outside); ok {
		i.Label, i.Note = o.r.File.Label, o.r.File.Slices.Note
	}
	return i
}

// features are the named engine's, none for one that is not registered.
func features(name string) Features {
	i, _ := Describe(name)
	return i.Features
}

// Definition is what flow/deploy needs to run the instance as a tile.
type Definition struct {
	Image   string
	Command []string // nil = the image's entrypoint
	// Entrypoint replaces the image's ENTRYPOINT; nil keeps it.
	Entrypoint []string
	Start      func(i Instance) []string // the command when the engine builds it per instance; wins over Command
	// Versioned: the data layout follows the image's major, which the instance
	// row records (Instance.Major) and an image may not change. Today it means
	// postgres majors (PGPick); a second versioned engine needs its own pick.
	Versioned bool
	Config    func(i Instance) []string // first-boot env, credentials included
	Port      int
	// Restart is the container's restart policy; "" = the tile row's. Postgres
	// is "no": a member comes back only when the panel starts it.
	Restart string
	// Volumes are the data paths that must survive a recreate, by the
	// image's major version (postgres moved its data path in 18).
	Volumes func(major int) []string
	// ArchiveDir is where the archive volume mounts when point-in-time
	// recovery is on (Start archives into it); "" = the engine has no PITR.
	ArchiveDir string

	Features  Features
	SliceNoun string   // what the UI calls a slice
	Backups   []string // methods this engine offers
	AdminDB   string   // the engine's own namespace
	// SliceName normalises a base name; SliceSep joins a slice name's parts,
	// a binding user's and its uniquifier. A slug never holds it.
	SliceName func(string) string
	SliceSep  string
	// RootCreds: the slice's own cred (Provision) is the instance's admin
	// one; consumers still get a user each (s3, see s3.go).
	RootCreds bool
}

// Instance is the running engine, as facts.
type Instance struct {
	ID            string
	Slug          string
	Engine        string
	AdminUser     string
	AdminPassword string
	AdminDB       string
	Host          string // its alias on the instance network, what consumers dial
	Port          int
	PublicBase    string // scheme+host of its public domain, "" if none
	PITRDays      int    // the point-in-time recovery window; 0 = off
	ArchiveEpoch  int    // which archive: see ArchiveDirOf
	// Major is the postgres major the image tag names, 0 = unknown. Settings
	// are the user's overrides; MemMB the tile's memory limit (0 = none) and
	// NodeMemMB the node's memory (0 = unknown), which the computed defaults
	// follow.
	Major, MemMB, NodeMemMB int
	Settings                map[string]string
	// Preload is a postgres instance's startup modules after
	// pg_stat_statements; Extensions is what its slices may list.
	Preload, Extensions []string
	// PoolerPassword is the password of the instance's pooler role.
	PoolerPassword string
	// ReplPassword is the replication role's password. SlotKeepMB is
	// max_slot_wal_keep_size, 0 = none. A standby's Slot names its
	// replication slot and PrimaryHost the primary's alias; both empty on a
	// primary.
	ReplPassword string
	SlotKeepMB   int
	// DiskFreeMB and DiskTotalMB are the primary's node's disk, 0 = unknown.
	DiskFreeMB, DiskTotalMB int
	Slot, PrimaryHost       string
}

// Slice is one slice tile's unit, a logical db or a bucket, with its owner
// cred.
type Slice struct {
	// ID and Slot are an imported engine's: the slot row, which a kept slice
	// added again gets back. HasSlot is false for one without slot numbers.
	ID       string
	Slot     int
	HasSlot  bool
	Name     string
	User     string
	Password string
	Public   bool
	// postgres: url, host and port point at the pooler, not the instance.
	Pooled bool
	// s3 buckets: days old versions are kept (0 = versioning off), the hard
	// size cap in bytes (0 = none) and the origins CORS allows.
	VersionDays int
	QuotaBytes  int64
	CORS        []string
	// Extensions are the postgres extensions the slice's database lists.
	Extensions []string
}

// Grant is one consumer's own cred on a slice.
type Grant struct {
	ID       string // an imported engine's: the binding row
	User     string
	Password string
	Access   string // read | write
}

// Binding is one published connection detail.
type Binding struct {
	Name            string
	Value           string
	Secret          bool
	RequiresNetwork bool
}

// OutputNames are the output names an engine publishes on a slice, sorted: what
// ${{ tile.<slice>.<name> }} may read, for plan-time ref checks.
func OutputNames(engine string) []string {
	e, ok := named(engine)
	if !ok {
		return nil
	}
	var out []string
	for _, b := range sample(e) {
		out = append(out, b.Name)
	}
	return out
}

// OutputsOf are the outputs a slice of instance m publishes, sorted by name,
// without real values.
func OutputsOf(m store.OperatedInstance) []Binding {
	e, err := EngineOf(m)
	if err != nil {
		return nil
	}
	return sample(e)
}

func sample(e OperatedTile) []Binding {
	out := e.Bindings(Instance{PublicBase: "x"}, Slice{Public: true})
	slices.SortFunc(out, func(a, b Binding) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Engines is the registry: one line per engine.
var Engines = map[string]OperatedTile{
	"postgres": pg{},
	"s3":       s3e{},
}

func engine(name string) (OperatedTile, error) {
	e, ok := Engines[name]
	if !ok {
		return nil, fmt.Errorf("operated engine %q is not supported", name)
	}
	return e, nil
}

// maxName leaves a uniquifier room under the 63 bytes postgres (which cuts
// longer identifiers silently) and S3 (which refuses longer bucket names)
// allow.
const maxName = 56

// capName cuts id to maxName; a cut name ends in sep and 8 hex of the hash
// of the whole, so two long names that share a prefix stay apart. A name
// under the limit is untouched.
func capName(id, sep string) string {
	if len(id) <= maxName {
		return id
	}
	h := sha256.Sum256([]byte(id))
	return id[:maxName-9] + sep + hex.EncodeToString(h[:4])
}

// sqlIdent: lowercase, digits and underscores, never leading with a digit or
// pg_ (postgres reserves role names starting with it), at most maxName long.
func sqlIdent(slug string) string {
	id := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			return r
		case r == '-':
			return '_'
		}
		return -1
	}, strings.ToLower(slug))
	if id == "" || (id[0] >= '0' && id[0] <= '9') || strings.HasPrefix(id, "pg_") {
		id = "db_" + id
	}
	return capName(id, "_")
}

// uniqueSliceName suffixes base until no existing slice answers to it.
func uniqueSliceName(base string, existing []string, sep string) string {
	taken := map[string]bool{}
	for _, n := range existing {
		taken[n] = true
	}
	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s%s%d", base, sep, i)
	}
	return name
}
